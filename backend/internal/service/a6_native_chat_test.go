package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestA6NativeChatSessionsUseOnlyTenantScopedBindings(t *testing.T) {
	const model = "claude-haiku-5-5"
	f := newA6ModelSessionFixture(t, miniredis.RunT(t), model)
	for i := range f.rows {
		f.rows[i].Extra["a6_pool"].(map[string]any)["protocol"] = "chat_completions"
		f.rows[i].Extra["openai_responses_mode"] = "force_chat_completions"
	}
	channel := f.gateway.channelService.repo.(a6SessionChannel).channel
	dispatch := channel.FeaturesConfig["a6_dispatch"].(map[string]any)
	dispatch["protocol"] = "chat_completions"
	heads := dispatch["models"].(map[string]a6Commit)
	head := heads[model]
	enabled := true
	head.Protocol, head.Enabled = "chat_completions", &enabled
	heads[model] = head
	f.gateway.channelService.repo = a6SessionChannel{channel: channel}

	const opening = `{"model":"claude-haiku-5-5","messages":[{"role":"system","content":"format"},{"role":"user","content":"first"}]}`
	const continuation = `{"model":"claude-haiku-5-5","messages":[{"role":"system","content":"format"},{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]}`
	prepare := func(body string, headers http.Header, user, key int64) (*a6AccountRoute, int, error) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		scope := WithA6NativeProtocolScope(context.Background(), f.route.groupID, f.route.policyChannelID, user, key, model, "chat_completions", f.route.cache, "")
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(scope)
		if headers != nil {
			c.Request.Header = headers.Clone()
		}
		hash := f.gateway.GenerateSessionHash(c, []byte(body))
		// A stock group-wide binding can belong to another key.
		f.gateway.cache.(*schedulerTestGatewayCache).sessionBindings = map[string]int64{"openai:" + hash: 73}
		status, err := f.gateway.PrepareA6NativeRoute(c.Request.Context(), c, model, []byte(body), hash)
		return a6RouteFromContext(scope), status, err
	}
	pick := func(body string, headers http.Header, user, key int64, kind string) int64 {
		t.Helper()
		r, _, err := prepare(body, headers, user, key)
		require.NoError(t, err)
		require.Equal(t, kind, r.kind)
		return r.accountID
	}
	const user, key = 21, 42
	openingAccount := pick(opening, nil, user, key, "new")
	require.Equal(t, int64(71), openingAccount)
	require.Equal(t, openingAccount, pick(continuation, nil, user, key, "affinity"))
	pick(opening, nil, user, key+1, "new")
	pick(opening, nil, user+1, key, "new")
	const systemOnly = `{"model":"claude-haiku-5-5","messages":[{"role":"system","content":"common prefix"}]}`
	pick(systemOnly, nil, user, key, "new")
	pick(systemOnly, nil, user, key, "new")

	headers := http.Header{"X-Session-Id": {"thread"}}
	hardAccount := pick(opening, headers, user, key, "new")
	require.Equal(t, hardAccount, pick(systemOnly, headers, user, key, "affinity"))
	pick(opening, headers, user, key+1, "new")
	const cacheKey = `{"model":"claude-haiku-5-5","prompt_cache_key":"client-cache","messages":[{"role":"user","content":"other"}]}`
	cacheAccount := pick(cacheKey, nil, user, key, "new")
	require.Equal(t, cacheAccount, pick(cacheKey, nil, user, key, "affinity"))
	totals := map[int64]int{}
	for i := 0; i < 8; i++ {
		body := fmt.Sprintf(`{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"independent prompt %d"}]}`, i)
		totals[pick(body, nil, user, key, "new")]++
	}
	require.Equal(t, map[int64]int{71: 6, 72: 2}, totals)

	_, status, err := prepare(opening, http.Header{"X-Session-Id": {"one", "two"}}, user, key)
	require.Error(t, err)
	require.Equal(t, http.StatusConflict, status)
	until := time.Now().Add(time.Hour)
	for i := range f.rows {
		if f.rows[i].ID == hardAccount {
			f.rows[i].RateLimitResetAt = &until
		}
	}
	_, status, err = prepare(continuation, headers, user, key)
	require.Error(t, err)
	require.Equal(t, http.StatusServiceUnavailable, status)
	for i := range f.rows {
		f.rows[i].RateLimitResetAt = nil
		if f.rows[i].ID == openingAccount {
			f.rows[i].RateLimitResetAt = &until
		}
	}
	replacement := pick(continuation, nil, user, key, "new")
	require.NotEqual(t, openingAccount, replacement)
	require.Equal(t, replacement, pick(continuation, nil, user, key, "affinity"))
}

func TestA6NativeChatNeverSendsToAResponsesAccount(t *testing.T) {
	account := a6TestMember(71)
	const model = "gpt-6.2-astra"
	const body = `{"model":"gpt-6.2-astra","messages":[{"role":"user","content":"hello"}]}`
	ctx := WithA6ResponsesAttempt(withA6TestRoute(context.Background(), 2, account.ID, model))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	transport := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"wrong protocol"}}`)),
	}}
	s := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: transport}
	_, err := s.ForwardAsChatCompletions(ctx, c, &account, []byte(body), "", "")
	require.Error(t, err)
	require.Empty(t, transport.requests, "a Chat client must never spend a Responses supplier credential")
}
