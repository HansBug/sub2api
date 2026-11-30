package middleware

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestA6AuditProtocolTerminals(t *testing.T) {
	for _, tc := range []struct {
		name, path, protocol, body, media, outcome string
		stream, first                              bool
	}{
		{"chat-json", "/v1/chat/completions", "chat_completions", `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"fixture"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`, "application/json", "success", false, false},
		{"chat-sse", "/v1/chat/completions", "chat_completions", "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":\"fixture\"},\"finish_reason\":null}]}\n\ndata: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", "success", true, true},
		{"chat-truncated", "/v1/chat/completions", "chat_completions", "data: {\"choices\":[{\"delta\":{\"content\":\"fixture\"}}]}\n\n", "text/event-stream", "upstream_abort", true, true},
		{"messages-json", "/v1/messages", "messages", `{"type":"message","id":"msg_1","role":"assistant","stop_reason":"end_turn","content":[],"usage":{"input_tokens":5,"output_tokens":2}}`, "application/json", "success", false, false},
		{"messages-sse", "/v1/messages", "messages", "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"id\":\"msg_fixture\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"fixture\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", "text/event-stream", "success", true, true},
		{"messages-orphan-stop", "/v1/messages", "messages", "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", "text/event-stream", "upstream_abort", true, false},
		{"chat-orphan-done", "/v1/chat/completions", "chat_completions", "data: [DONE]\n\n", "text/event-stream", "upstream_abort", true, false},
		{"messages-truncated", "/v1/messages", "messages", "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n", "text/event-stream", "upstream_abort", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("A6_NATIVE_AUDIT_DIR", dir)
			r := gin.New()
			r.Use(A6NativeAudit(), ClientRequestID())
			r.POST(tc.path, func(c *gin.Context) {
				c.Set("a6_native_account_id", int64(8))
				c.Set("a6_native_protocol", tc.protocol)
				c.Set("ops_stream", tc.stream)
				c.Data(200, tc.media, []byte(tc.body))
			})
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("POST", tc.path, nil))
			require.Equal(t, tc.body, w.Body.String())
			row := a6AuditRead(t, dir)
			require.Equal(t, tc.protocol, row["protocol"])
			require.Equal(t, tc.outcome, row["outcome"])
			require.Equal(t, tc.first, row["ttft_ms"] != nil)
			if !tc.stream {
				require.Equal(t, float64(5), row["input_tokens"])
				require.Equal(t, float64(2), row["output_tokens"])
			}
		})
	}
}
