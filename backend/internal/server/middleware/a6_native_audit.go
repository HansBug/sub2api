package middleware

import (
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type a6AuditRecord struct {
	Protocol          string    `json:"protocol"`
	Source            string    `json:"source"`
	TS                time.Time `json:"ts"`
	RequestID         string    `json:"request_id"`
	ClientID          string    `json:"native_client_request_id"`
	Model             string    `json:"model"`
	Version           string    `json:"plan_version"`
	Route             string    `json:"route_kind"`
	GroupID           int64     `json:"group_id"`
	PolicyChannelID   int64     `json:"policy_channel_id"`
	SupplierID        int64     `json:"supplier_id"`
	ChannelID         int64     `json:"channel_id"`
	ListingID         int64     `json:"listing_id"`
	AccountID         int64     `json:"account_id"`
	Stream            bool      `json:"stream"`
	HTTP              *int      `json:"http_status"`
	Outcome           string    `json:"outcome"`
	Terminal          *string   `json:"terminal"`
	First             *float64  `json:"ttft_ms"`
	Duration          float64   `json:"duration_ms"`
	UpstreamAttempted bool      `json:"upstream_attempted"`
	a6AuditUsage
}

// A6NativeAudit observes the supported native HTTP routes. The scheduler
// supplies the identity immediately before forwarding. Reads never touch the
// inbound body, and no external collector or service participates in inference.
func A6NativeAudit() gin.HandlerFunc {
	dir := os.Getenv("A6_NATIVE_AUDIT_DIR")
	if dir == "" {
		return func(c *gin.Context) { c.Next() }
	}
	sink := a6AuditSink{dir: dir, segmentSize: 16 << 20, retain: 64}
	return func(c *gin.Context) {
		path := c.FullPath()
		if c.Request.Method != http.MethodPost || path != "/v1/responses" && path != "/v1/chat/completions" && path != "/v1/messages" {
			c.Next()
			return
		}
		w := &a6AuditWriter{ResponseWriter: c.Writer, c: c, start: time.Now()}
		c.Request = c.Request.WithContext(service.WithA6NativeAuditTransport(c.Request.Context(), &w.native))
		c.Writer = w
		defer func() { c.Writer = w.ResponseWriter }()
		c.Next()
		if c.GetInt64("a6_native_account_id") == 0 {
			return
		}
		end := time.Now()
		row := w.finish(end)
		if err := sink.append(end.UTC(), row); err != nil {
			sink.report(err)
		}
	}
}

type a6AuditWriter struct {
	gin.ResponseWriter
	c                                         *gin.Context
	start, observed                           time.Time
	native                                    service.A6NativeAuditState
	mu                                        sync.Mutex
	media                                     byte
	writeFailed, chatFinished, messageStarted bool
	json                                      a6WireJSON
	sse                                       a6WireSSE
	row                                       a6AuditRecord
}

func (w *a6AuditWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *a6AuditWriter) prepare(n int, err error) bool {
	if err != nil {
		w.writeFailed = true
	}
	if n == 0 {
		return false
	}
	if w.media == 0 {
		if w.c.GetInt64("a6_native_account_id") == 0 {
			return false
		}
		w.media = '-'
		status := w.Status()
		if status < 200 || status >= 300 {
			return false
		}
		media, _, _ := strings.Cut(w.Header().Get("Content-Type"), ";")
		switch strings.ToLower(strings.TrimSpace(media)) {
		case "text/event-stream":
			w.media = 's'
		case "application/json":
			w.media = 'j'
		}
	}
	w.observed = time.Now()
	return w.media == 's' || w.media == 'j'
}

func (w *a6AuditWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.ResponseWriter.Write(b)
	if w.prepare(n, err) {
		for _, ch := range b[:n] {
			w.feed(ch)
		}
	}
	return n, err
}

func (w *a6AuditWriter) WriteString(s string) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.ResponseWriter.WriteString(s)
	if w.prepare(n, err) {
		for i := 0; i < n; i++ {
			w.feed(s[i])
		}
	}
	return n, err
}

func (w *a6AuditWriter) feed(ch byte) {
	if w.media == 's' {
		w.sse.feed(ch, w.event)
	} else {
		w.json.feed(ch)
	}
}

func (w *a6AuditWriter) Flush() { _ = w.FlushError() }
func (w *a6AuditWriter) FlushError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if f, ok := w.ResponseWriter.(interface{ FlushError() error }); ok {
		err := f.FlushError()
		if err != nil {
			w.writeFailed = true
		}
		return err
	}
	w.ResponseWriter.Flush()
	return nil
}

func a6Millis(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func (w *a6AuditWriter) meters(u a6AuditUsage) {
	if u.Input != nil {
		w.row.Input = u.Input
	}
	if u.Output != nil {
		w.row.Output = u.Output
	}
	if u.Cached != nil {
		w.row.Cached = u.Cached
	}
	if u.Created != nil {
		w.row.Created = u.Created
	}
}

func (w *a6AuditWriter) terminal(label, outcome string) {
	// A visible failure always wins over a conflicting completion.
	if w.row.Outcome == "response_failed" || (w.row.Outcome == "incomplete" && outcome == "success") {
		return
	}
	w.row.Terminal, w.row.Outcome = &label, outcome
}

func (w *a6AuditWriter) firstContent(present bool) {
	if present && w.row.First == nil && w.row.Terminal == nil {
		ms := a6Millis(w.observed.Sub(w.start))
		w.row.First = &ms
	}
}

func (w *a6AuditWriter) event(wire string, d *a6WireFields) {
	if d == nil {
		if wire == "[DONE]" && w.chatFinished && w.c.GetString("a6_native_protocol") == service.A6ProtocolChatCompletions {
			w.terminal("[DONE]", "success")
		}
		return
	}
	kind := d.event
	if kind == "" {
		kind = wire
	}
	if wire != "" && wire != "message" && wire != kind {
		return
	}
	w.meters(d.a6AuditUsage)
	switch w.c.GetString("a6_native_protocol") {
	case service.A6ProtocolChatCompletions:
		if d.failure || kind == "error" {
			w.terminal("error", "response_failed")
			return
		}
		if d.object == "" || d.object == "chat.completion.chunk" {
			w.firstContent(d.contentDelta)
			w.chatFinished = w.chatFinished || d.chatFinish
		}
		return
	case service.A6ProtocolMessages:
		switch kind {
		case "error":
			w.terminal("error", "response_failed")
		case "message_start":
			w.messageStarted = w.messageStarted || d.messageID
		case "content_block_delta":
			w.firstContent(d.contentDelta)
		case "message_stop":
			if w.messageStarted {
				w.terminal("message_stop", "success")
			}
		}
		return
	}
	switch kind {
	case "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		w.firstContent(d.delta)
	case "error", "response.error", "response.failed":
		w.terminal(kind, "response_failed")
	case "response.incomplete", "response.cancelled", "response.canceled":
		w.terminal(kind, "incomplete")
	case "response.completed", "response.done":
		if !d.response {
			return
		}
		switch {
		case d.failure || d.responseFailure || d.responseStatus == "failed":
			w.terminal("response.failed", "response_failed")
		case d.responseStatus == "incomplete" || d.responseStatus == "canceled" || d.responseStatus == "cancelled":
			w.terminal("response."+d.responseStatus, "incomplete")
		case d.responseStatus == "completed" || (d.responseStatus == "" && d.responseID):
			w.terminal(kind, "success")
		}
	}
}

func (w *a6AuditWriter) finish(end time.Time) a6AuditRecord {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.c
	status := w.Status()
	row := &w.row
	row.Source, row.TS = "sub2_native", w.start.UTC()
	row.Protocol = c.GetString("a6_native_protocol")
	if row.Protocol == "" {
		row.Protocol = service.A6ProtocolResponses
	}
	// Use precisely the same native, server-issued context ID as
	// resolveUsageBillingRequestID, which stores "client:"+this value.
	id, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string)
	row.RequestID, row.ClientID = id, id
	row.UpstreamAttempted = w.native.Attempted.Load()
	row.SupplierID, row.ChannelID = c.GetInt64("a6_native_supplier_id"), c.GetInt64("a6_native_channel_id")
	row.ListingID, row.AccountID = c.GetInt64("a6_native_listing_id"), c.GetInt64("a6_native_account_id")
	row.GroupID, row.PolicyChannelID = c.GetInt64("a6_native_group_id"), c.GetInt64("a6_native_policy_channel_id")
	row.Model, row.Version = c.GetString("a6_native_model"), c.GetString("a6_native_policy_revision")
	row.Route, row.Stream = c.GetString("a6_native_route_kind"), c.GetBool("ops_stream")
	row.HTTP, row.Duration = &status, a6Millis(end.Sub(w.start))
	if w.media == 'j' && w.json.valid() {
		d := &w.json.a6WireFields
		w.meters(d.a6AuditUsage)
		switch {
		case d.failure:
			w.terminal("error", "response_failed")
		case row.Protocol == service.A6ProtocolMessages && d.event == "message" && d.id && d.messageStop && !row.Stream:
			w.terminal("message", "success")
		case row.Protocol == service.A6ProtocolChatCompletions && d.object == "chat.completion" && d.chatFinish && !row.Stream:
			w.terminal("chat.completion", "success")
		case row.Protocol == service.A6ProtocolResponses && (d.object == "response" || d.object == "" && d.id):
			switch d.status {
			case "failed":
				w.terminal(d.status, "response_failed")
			case "incomplete", "cancelled", "canceled":
				w.terminal(d.status, "incomplete")
			case "completed":
				if !row.Stream {
					w.terminal(d.status, "success")
				}
			}
		}
	}
	// Empty counters in the native result do not establish that zero was
	// reported. Preserve explicit zeroes and fill positive native measurements.
	usage := w.native.Usage
	a6FillMeasured(&row.Input, usage.InputTokens)
	a6FillMeasured(&row.Output, usage.OutputTokens)
	a6FillMeasured(&row.Cached, usage.CacheReadInputTokens)
	a6FillMeasured(&row.Created, usage.CacheCreationInputTokens)
	switch {
	case w.writeFailed || w.native.Disconnected || (row.Terminal == nil && c.Request.Context().Err() != nil):
		row.Outcome = "client_abort"
		if !w.Written() {
			row.HTTP = nil
		}
	case status < 200 || status >= 300:
		row.Outcome = "upstream_error"
	case row.Outcome == "":
		if row.Stream || w.media == 's' {
			row.Outcome = "upstream_abort"
		} else {
			row.Outcome = "incomplete"
		}
	}
	return *row
}

func a6FillMeasured(field **int64, native int) {
	if *field == nil && native > 0 {
		n := int64(native)
		*field = &n
	}
}

var _ gin.ResponseWriter = (*a6AuditWriter)(nil)
