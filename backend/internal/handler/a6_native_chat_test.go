package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestA6ChatRefusesResponsesShapedBodiesBeforeScheduling(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"claude-haiku-5-5","input":[{"role":"user","content":"hi"}]}`,
	))
	scope := service.WithA6NativeProtocolScope(req.Context(), 2, 1, 4348, 4348, "claude-haiku-5-5", service.A6ProtocolChatCompletions, nil, "")
	c.Request = req.WithContext(scope)
	setImageChatTestAuth(c)
	newOpenAIImageChatRejectionHandler(t).ChatCompletions(c)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Equal(t, "invalid_request_error", gjson.Get(recorder.Body.String(), "error.type").String())
	require.Contains(t, gjson.Get(recorder.Body.String(), "error.message").String(), "messages")
	require.False(t, service.A6ResponsesAttemptSpent(c.Request.Context()))
}
