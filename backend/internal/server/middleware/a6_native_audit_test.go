package middleware

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Exercise the outbound Gin writer with the same keys set by the native scheduler.
func a6AuditRouter(t *testing.T, dir string, managed, stream bool, handler gin.HandlerFunc) *gin.Engine {
	t.Helper()
	t.Setenv("A6_NATIVE_AUDIT_DIR", dir)
	r := gin.New()
	r.Use(A6NativeAudit(), ClientRequestID())
	r.POST("/v1/responses", func(c *gin.Context) {
		if managed {
			c.Set("a6_native_group_id", int64(2))
			c.Set("a6_native_policy_channel_id", int64(1))
			c.Set("a6_native_supplier_id", int64(17))
			c.Set("a6_native_channel_id", int64(31))
			c.Set("a6_native_listing_id", int64(63))
			c.Set("a6_native_account_id", int64(21))
			c.Set("a6_native_model", "fixture-model")
			c.Set("a6_native_policy_revision", "plan-56")
			c.Set("a6_native_route_kind", "affinity")
			c.Set("ops_stream", stream)
		}
		handler(c)
	})
	return r
}

func a6AuditCall(t *testing.T, r *gin.Engine) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"fixture-model","input":"private-fixture-prompt"}`))
	req.Header.Set("Authorization", "Bearer private-fixture-token")
	req.Header.Set("X-Client-Request-ID", "private-fixture-client-field")
	r.ServeHTTP(w, req)
	return w
}

func a6AuditRead(t *testing.T, dir string) map[string]any {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	require.NoError(t, err)
	require.Len(t, paths, 1, "native-owned audit segment")
	data, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	require.NotContains(t, string(data), "private-fixture")
	var row map[string]any
	require.NoError(t, json.Unmarshal(data, &row))
	ts, ok := row["ts"].(string)
	require.True(t, ok, "audit timestamp must be a string")
	begin, err := time.Parse(time.RFC3339Nano, ts)
	require.NoError(t, err)
	require.Equal(t, time.UTC, begin.Location())
	end := begin.Add(time.Duration(a6AuditMilliseconds(t, row, "duration_ms") * float64(time.Millisecond)))
	require.Equal(t, end.UTC().Format("2006-01-02")+".jsonl", filepath.Base(paths[0]))
	info, err := os.Stat(paths[0])
	require.NoError(t, err)
	require.Zero(t, info.Mode().Perm()&0o137)
	return row
}

func a6AuditMilliseconds(t *testing.T, row map[string]any, key string) float64 {
	t.Helper()
	value, ok := row[key].(float64)
	require.Truef(t, ok, "audit field %s must be a number", key)
	return value
}

func TestA6NativeAuditStream(t *testing.T) {
	const setup = ": keepalive\r\n\r\nevent: response.created\r\ndata: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\r\n\r\n" +
		"data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"private-fixture-reasoning\"}\n\n" +
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"\"}\n\n"
	const content = "event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\ndata: \"delta\":\"private-fixture-output\"}\n\n"
	const complete = "data: {\"type\":\"response.completed\",\"response\":{\"object\":\"response\",\"status\":\"completed\",\"usage\":{\"input_tokens\":23,\"output_tokens\":8,\"input_tokens_details\":{\"cached_tokens\":7,\"cache_write_tokens\":0}}}}\n\ndata: [DONE]\n\n"
	dir := t.TempDir()
	r := a6AuditRouter(t, dir, true, true, func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream; charset=utf-8")
		c.Header("X-Request-ID", "private-fixture-remote")
		_, err := c.Writer.WriteString(setup)
		require.NoError(t, err)
		c.Writer.Flush()
		time.Sleep(15 * time.Millisecond)
		for _, v := range []byte(content) {
			_, err := c.Writer.Write([]byte{v})
			require.NoError(t, err)
		}
		c.Writer.Flush()
		time.Sleep(15 * time.Millisecond)
		_, err = c.Writer.WriteString(complete)
		require.NoError(t, err)
	})
	w := a6AuditCall(t, r)
	require.True(t, w.Flushed)
	require.Equal(t, setup+content+complete, w.Body.String())
	row := a6AuditRead(t, dir)
	require.Equal(t, w.Header().Get("X-Client-Request-ID"), row["request_id"])
	require.Equal(t, row["request_id"], row["native_client_request_id"])
	for key, want := range map[string]any{"source": "sub2_native", "model": "fixture-model", "plan_version": "plan-56", "route_kind": "affinity", "group_id": 2.0, "policy_channel_id": 1.0, "supplier_id": 17.0, "channel_id": 31.0, "listing_id": 63.0, "account_id": 21.0, "http_status": 200.0, "stream": true, "outcome": "success", "terminal": "response.completed", "input_tokens": 23.0, "output_tokens": 8.0, "cached_input_tokens": 7.0, "cache_creation_input_tokens": 0.0} {
		require.Equal(t, want, row[key], key)
	}
	ttft := a6AuditMilliseconds(t, row, "ttft_ms")
	require.GreaterOrEqual(t, ttft, 14.0)
	require.GreaterOrEqual(t, a6AuditMilliseconds(t, row, "duration_ms")-ttft, 14.0)
}

func TestA6NativeAuditOutcomes(t *testing.T) {
	cases := []struct {
		name, body, contentType, outcome string
		terminal                         any
		status                           int
		stream                           bool
	}{
		{"json", `{"object":"response","id":"resp_x","status":"completed","output":[{"text":"private-fixture-output"}]}`, "application/json", "success", "completed", 200, false},
		{"no-status", `{"object":"response","id":"resp_x"}`, "application/json", "incomplete", nil, 200, false},
		{"json-error", `{"error":{"message":"private-fixture-error"}}`, "application/json", "response_failed", "error", 200, false},
		{"non-2xx", `{"object":"response","status":"completed"}`, "application/json", "upstream_error", nil, 503, true},
		{"no-terminal", "data: [DONE]\n\n", "text/event-stream", "upstream_abort", nil, 200, true},
		{"sse-failure", "event: error\ndata: {\"type\":\"error\",\"message\":\"private-fixture-error\"}\n\n", "text/event-stream", "response_failed", "error", 200, true},
		{"incomplete", "data: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\"}}\n\n", "text/event-stream", "incomplete", "response.incomplete", 200, true},
		{"conflicting-status", "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"failed\"}}\n\n", "text/event-stream", "response_failed", "response.failed", 200, true},
		{"empty-completed", "data: {\"type\":\"response.completed\",\"response\":{}}\n\n", "text/event-stream", "upstream_abort", nil, 200, true},
		{"unframed", "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n", "text/event-stream", "upstream_abort", nil, 200, true},
		{"metadata-only", "data: {\"type\":\"response.output_text.done\",\"text\":\"private-fixture-output\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n", "text/event-stream", "success", "response.completed", 200, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r := a6AuditRouter(t, dir, true, tc.stream, func(c *gin.Context) {
				c.Data(tc.status, tc.contentType, []byte(tc.body))
			})
			w := a6AuditCall(t, r)
			require.Equal(t, tc.body, w.Body.String())
			row := a6AuditRead(t, dir)
			require.Equal(t, tc.outcome, row["outcome"])
			require.Equal(t, tc.terminal, row["terminal"])
			require.Equal(t, float64(tc.status), row["http_status"])
			require.Equal(t, tc.stream, row["stream"])
			require.Nil(t, row["ttft_ms"])
			require.Nil(t, row["input_tokens"])
		})
	}
}

func TestA6NativeAuditScopeAndSinkFailure(t *testing.T) {
	dir := t.TempDir()
	r := a6AuditRouter(t, dir, false, false, func(c *gin.Context) { c.JSON(200, gin.H{"status": "completed"}) })
	w := a6AuditCall(t, r)
	require.Equal(t, 200, w.Code)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
	unavailable := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(unavailable, []byte("kept"), 0o600))
	r = a6AuditRouter(t, unavailable, true, false, func(c *gin.Context) { c.Data(201, "application/json", []byte(`{"id":"resp_x","status":"completed"}`)) })
	w = a6AuditCall(t, r)
	require.Equal(t, 201, w.Code)
	require.Equal(t, `{"id":"resp_x","status":"completed"}`, w.Body.String())
	unmodified, err := os.ReadFile(unavailable)
	require.NoError(t, err)
	require.Equal(t, "kept", string(unmodified))
}

func TestA6NativeAuditCancelledStream(t *testing.T) {
	dir := t.TempDir()
	r := a6AuditRouter(t, dir, true, true, func(c *gin.Context) {
		ctx, cancel := context.WithCancel(c.Request.Context())
		c.Request = c.Request.WithContext(ctx)
		c.Data(200, "text/event-stream", []byte(": keepalive\n\n"))
		cancel()
	})
	a6AuditCall(t, r)
	row := a6AuditRead(t, dir)
	require.Equal(t, "client_abort", row["outcome"])
	require.Nil(t, row["terminal"])
}

func TestA6NativeAuditLargeFragmentedResponses(t *testing.T) {
	// The audit examines an arbitrary response written in small fragments. A large
	// generated string or output array must not conceal the real terminal or usage.
	text := strings.Repeat("private-fixture-output", 64000)
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			dir := t.TempDir()
			body := `{"id":"resp_x","object":"response","output":[{"text":"` + text + `"}],"status":"completed","usage":{"input_tokens":12,"output_tokens":45}}`
			contentType := "application/json"
			if stream {
				body = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"" + text + "\"}\n\n" + "data: {\"type\":\"response.completed\",\"response\":" + body + "}\n\n"
				contentType = "text/event-stream"
			}
			r := a6AuditRouter(t, dir, true, stream, func(c *gin.Context) {
				c.Header("Content-Type", contentType)
				for i := 0; i < len(body); i += 97 {
					_, err := c.Writer.WriteString(body[i:min(i+97, len(body))])
					require.NoError(t, err)
				}
			})
			w := a6AuditCall(t, r)
			require.Equal(t, body, w.Body.String())
			row := a6AuditRead(t, dir)
			require.Equal(t, "success", row["outcome"])
			require.Equal(t, 12.0, row["input_tokens"])
			require.Equal(t, 45.0, row["output_tokens"])
			require.Equal(t, stream, row["ttft_ms"] != nil)
		})
	}
}

func TestA6NativeAuditSegments(t *testing.T) {
	dir := t.TempDir()
	s := a6AuditSink{dir: dir, segmentSize: 1, retain: 3}
	old := time.Date(2026, 9, 1, 5, 0, 0, 0, time.UTC)
	now := time.Date(2026, 10, 21, 23, 59, 59, 0, time.UTC)
	row := a6AuditRecord{RequestID: "one", TS: old}
	require.NoError(t, s.append(old, row))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes"), []byte("keep"), 0600))
	for i := 0; i < 4; i++ {
		row.RequestID = fmt.Sprint(i)
		require.NoError(t, s.append(now, row))
	}
	require.NoError(t, s.append(now.Add(time.Second).In(time.FixedZone("local", 8*3600)), row))
	names, err := os.ReadDir(dir)
	require.NoError(t, err)
	var listed []string
	for _, e := range names {
		listed = append(listed, e.Name())
	}
	require.ElementsMatch(t, []string{"2026-10-21.0002.jsonl", "2026-10-21.0003.jsonl", "2026-10-22.jsonl", "notes"}, listed)
}

func TestA6NativeAuditTornTailAndConcurrentAppends(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "2026-11-01.jsonl")
	require.NoError(t, os.WriteFile(src, []byte("{partial"), 0600))
	end := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	s := a6AuditSink{dir: dir, segmentSize: 8 << 20, retain: 64}
	errs := make(chan error, 30)
	for i := 0; i < 30; i++ {
		go func(id int) { errs <- s.append(end, a6AuditRecord{RequestID: fmt.Sprint(id), TS: end}) }(i)
	}
	for i := 0; i < 30; i++ {
		require.NoError(t, <-errs)
	}
	original, err := os.ReadFile(src)
	require.NoError(t, err)
	require.Equal(t, "{partial", string(original))
	data, err := os.ReadFile(filepath.Join(dir, "2026-11-01.0001.jsonl"))
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		var r a6AuditRecord
		require.NoError(t, json.Unmarshal([]byte(line), &r))
		require.False(t, seen[r.RequestID])
		seen[r.RequestID] = true
	}
	require.Len(t, seen, 30)
}

func TestA6NativeAuditStorageOnlyRegularPrivateSegments(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(t.TempDir(), "other")
	require.NoError(t, os.WriteFile(dest, []byte("private-fixture-unchanged"), 0600))
	p := filepath.Join(dir, "2026-11-01.jsonl")
	s := a6AuditSink{dir: dir, segmentSize: 1024, retain: 64}
	end := time.Date(2026, 11, 1, 18, 0, 0, 0, time.UTC)
	for _, link := range []func(string, string) error{os.Symlink, os.Link} {
		require.NoError(t, link(dest, p))
		require.Error(t, s.append(end, a6AuditRecord{}))
		data, err := os.ReadFile(dest)
		require.NoError(t, err)
		require.Equal(t, "private-fixture-unchanged", string(data))
		require.NoError(t, os.Remove(p))
	}
}

func TestA6NativeAuditSelectedBeforeTransport(t *testing.T) {
	dir := t.TempDir()
	r := a6AuditRouter(t, dir, true, false, func(c *gin.Context) { c.AbortWithStatusJSON(503, gin.H{"error": "fixture-selection-lost"}) })
	a6AuditCall(t, r)
	row := a6AuditRead(t, dir)
	require.Equal(t, false, row["upstream_attempted"])
	require.Equal(t, "upstream_error", row["outcome"])
}

func TestA6NativeAuditDrainedNativeMetering(t *testing.T) {
	dir := t.TempDir()
	r := a6AuditRouter(t, dir, true, true, func(c *gin.Context) {
		c.Data(200, "text/event-stream", []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"private-fixture-output\"}\n\n"))
		service.ObserveA6NativeAuditUsage(c.Request.Context(), &service.OpenAIForwardResult{Usage: service.OpenAIUsage{InputTokens: 123, OutputTokens: 5, CacheReadInputTokens: 32}, ClientDisconnect: true})
	})
	a6AuditCall(t, r)
	row := a6AuditRead(t, dir)
	require.Equal(t, "client_abort", row["outcome"])
	require.Equal(t, 123.0, row["input_tokens"])
	require.Equal(t, 5.0, row["output_tokens"])
	require.Equal(t, 32.0, row["cached_input_tokens"])
	require.Nil(t, row["cache_creation_input_tokens"])
}
