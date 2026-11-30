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
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestA6NativeMessagesDoesNotInheritUnownedStockSession(t *testing.T) {
	const model = "claude-opus-4-8"
	f := newA6ModelSessionFixture(t, miniredis.RunT(t), model)
	for i := range f.rows {
		a := &f.rows[i]
		a.Platform = PlatformAnthropic
		a.Credentials["base_url"] = "https://api.a6api.vip"
		a.Extra["anthropic_passthrough"] = true
		a.Extra["a6_pool"].(map[string]any)["protocol"] = A6ProtocolMessages
	}
	channel := f.gateway.channelService.repo.(a6SessionChannel).channel
	dispatch := channel.FeaturesConfig["a6_dispatch"].(map[string]any)
	dispatch["protocol"] = A6ProtocolMessages
	heads := dispatch["models"].(map[string]a6Commit)
	head := heads[model]
	enabled := true
	head.Protocol, head.Enabled = A6ProtocolMessages, &enabled
	heads[model] = head
	f.gateway.channelService.repo = a6SessionChannel{channel: channel}

	group := &Group{ID: f.route.groupID, Platform: PlatformAnthropic, Status: StatusActive, Hydrated: true}
	stock := &GatewayService{}
	for _, body := range []string{
		`{"model":"claude-opus-4-8","metadata":{"user_id":"{\"device_id\":\"client\",\"session_id\":\"shared\"}"},"messages":[{"role":"user","content":"hello"}]}`,
		`{"model":"claude-opus-4-8","system":[{"type":"text","text":"shared cacheable text","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello"}]}`,
		`{"model":"claude-opus-4-8","messages":[{"role":"user","content":"a new uncached prompt"}]}`,
	} {
		for buyer := int64(1); buyer <= 2; buyer++ {
			ctx := WithA6NativeProtocolScope(context.Background(), group.ID, f.route.policyChannelID, buyer, buyer, model, A6ProtocolMessages, f.route.cache, "")
			// The old stock cache records only {group, hash}->account. The
			// metadata session and cache breakpoint can be identical across buyers.
			ctx = WithPrefetchedStickySession(ctx, 73, group.ID, true)
			ctx, err := stock.WithA6MessagesScheduling(ctx, group)
			require.NoError(t, err)
			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
			require.NoError(t, err)
			parsed.SessionContext = &SessionContext{APIKeyID: buyer}
			hash := stock.GenerateSessionHash(parsed)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			_, err = f.gateway.PrepareA6NativeRoute(ctx, c, model, []byte(body), hash)
			require.NoError(t, err)
			route := a6RouteFromContext(ctx)
			require.Equal(t, "new", route.kind)
			require.NotEqual(t, int64(73), route.accountID, "a foreign stock hint cannot assign a standby")
		}
	}
}

func TestA6NativeMessagesWeightsOnlyNewConversations(t *testing.T) {
	r, commit, rows := a6NativeFixture()
	plan, err := new(OpenAIGatewayService).a6CompilePlan(context.Background(), r, commit, rows, time.Now())
	require.NoError(t, err)
	redisServer := miniredis.RunT(t)
	r.cache = redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	t.Cleanup(func() { _ = r.cache.Close() })
	pick := func(headerName, id, body string) (int64, string) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		if headerName != "" {
			c.Request.Header.Set(headerName, id)
		}
		keys, err := a6MessagesContinuity(c, r, []byte(body))
		require.NoError(t, err)
		m, kind, err := plan.pick(context.Background(), r, keys, "", "")
		require.NoError(t, err)
		return m.accountID, kind
	}
	for i := 0; i < 12; i++ {
		first := fmt.Sprintf(`{"system":"fixed","messages":[{"role":"user","content":[{"type":"text","text":"prompt %d","cache_control":{"type":"ephemeral"}}]}]}`, i)
		next := fmt.Sprintf(`{"system":"fixed","messages":[{"role":"user","content":[{"text":"prompt %d","type":"text"}]},{"role":"assistant","content":"yes"},{"role":"user","content":"another"}]}`, i)
		id, kind := pick("", "", first)
		require.Equal(t, "new", kind)
		require.Equal(t, []int64{71, 71, 72, 71}[i%4], id)
		same, kind := pick("", "", next)
		require.Equal(t, id, same)
		require.Equal(t, "affinity", kind)
	}
	const one = `{"messages":[{"role":"user","content":"first"}]}`
	id, kind := pick("X-Claude-Code-Session-Id", "abc", one)
	require.Equal(t, "new", kind)
	same, kind := pick("", "", `{"metadata":{"user_id":"{\"session_id\":\"abc\"}"},"messages":[{"role":"user","content":"changed"}]}`)
	require.Equal(t, id, same)
	require.Equal(t, "affinity", kind)
	r.apiKeyID++
	_, kind = pick("X-Session-ID", "abc", one)
	require.Equal(t, "new", kind)
}

func TestA6NativeMessagesForwardsNativeWireAndMetersUsage(t *testing.T) {
	const model = "claude-opus-4-8"
	const message = `{"type":"message","id":"msg_fixture","model":"claude-opus-4-8","role":"assistant","content":[{"type":"text","text":"yes"}],"stop_reason":"end_turn","usage":{"input_tokens":12,"output_tokens":4,"cache_creation_input_tokens":7,"cache_read_input_tokens":23}}`
	const stream = "event: message_start\ndata: " + `{"type":"message_start","message":{"type":"message","id":"msg_fixture","model":"claude-opus-4-8","usage":{"input_tokens":12,"output_tokens":1,"cache_creation_input_tokens":7,"cache_read_input_tokens":23}}}` + "\n\nevent: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}` + "\n\nevent: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
	for _, tc := range []struct {
		stream                bool
		contentType, response string
	}{{false, "application/json", message}, {true, "text/event-stream", stream}} {
		t.Run(tc.contentType, func(t *testing.T) {
			body := fmt.Sprintf(`{"model":"%s","max_tokens":16,"stream":%t,"cache_control":{"type":"ephemeral","ttl":"1h"},"tools":[{"name":"lookup","defer_loading":true,"cache_control":{"type":"ephemeral"},"input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"test"}]}`, model, tc.stream)
			account := newAnthropicAPIKeyAccountForTest()
			account.GroupIDs = []int64{2}
			account.Credentials["base_url"] = "https://api.a6api.vip"
			account.Credentials["model_mapping"] = map[string]any{model: model}
			account.Extra["a6_pool"] = map[string]any{"model": model, "protocol": "messages", "version": 1}
			account.Extra["a6_dispatch"] = map[string]any{"model": model, "state": "selected"}
			if tc.stream {
				account.Extra["anthropic_apikey_auth_scheme"] = AnthropicAPIKeyAuthSchemeAuthorizationBearer
			}
			transport := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {tc.contentType}}, Body: io.NopCloser(strings.NewReader(tc.response)),
			}}
			svc := &GatewayService{cfg: &config.Config{}, httpUpstream: transport}
			state := &A6NativeAuditState{}
			ctx := WithA6NativeProtocolScope(WithA6NativeAuditTransport(context.Background(), state), 2, 1, 21, 22, model, "messages", nil, "")
			ctx = WithA6ResponsesAttempt(ctx)
			a6RouteFromContext(ctx).accountID = account.ID
			writer := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			c.Request.Header.Set("X-API-Key", "buyer")
			c.Request.Header.Set("Authorization", "Bearer buyer")
			c.Request.Header.Set("Anthropic-Version", "2023-06-01")
			c.Request.Header.Set("Anthropic-Beta", "prompt-caching-2024-07-31")
			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
			require.NoError(t, err)
			result, err := svc.Forward(ctx, c, account, parsed)
			require.NoError(t, err)
			require.NotNil(t, transport.lastReq)
			require.Equal(t, "https://api.a6api.vip/v1/messages", transport.lastReq.URL.String())
			require.True(t, HTTPUpstreamRedirectsDisabled(transport.lastReq.Context()))
			require.Nil(t, transport.lastReq.GetBody)
			require.Equal(t, "upstream-anthropic-key", getHeaderRaw(transport.lastReq.Header, "x-api-key"))
			require.Equal(t, "Bearer upstream-anthropic-key", getHeaderRaw(transport.lastReq.Header, "authorization"))
			require.Equal(t, "prompt-caching-2024-07-31", getHeaderRaw(transport.lastReq.Header, "anthropic-beta"))
			require.Equal(t, "2023-06-01", getHeaderRaw(transport.lastReq.Header, "anthropic-version"))
			require.Equal(t, body, string(transport.lastBody))
			require.Equal(t, tc.response, writer.Body.String())
			require.True(t, state.Attempted.Load())
			require.Equal(t, 12, result.Usage.InputTokens)
			require.Equal(t, 4, result.Usage.OutputTokens)
			require.Equal(t, 7, result.Usage.CacheCreationInputTokens)
			require.Equal(t, 23, result.Usage.CacheReadInputTokens)
			transport.lastReq = nil
			_, err = svc.Forward(ctx, c, account, parsed)
			require.Error(t, err)
			require.Nil(t, transport.lastReq, "a second call cannot send another POST")
		})
	}
}

func TestA6NativeMessagesRefusesNonMessagesPlanBeforeSending(t *testing.T) {
	const model = "claude-opus-4-8"
	const body = `{"model":"claude-opus-4-8","max_tokens":16,"messages":[{"role":"user","content":"test"}]}`
	account := newAnthropicAPIKeyAccountForTest()
	transport := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(`{"type":"message","usage":{"input_tokens":2,"output_tokens":1}}`)),
	}}
	svc := &GatewayService{cfg: &config.Config{}, httpUpstream: transport}
	ctx := WithA6ResponsesAttempt(withA6TestRoute(context.Background(), 2, account.ID, model))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	_, err = svc.Forward(ctx, c, account, parsed)
	require.Error(t, err)
	require.Nil(t, transport.lastReq, "an unrelated managed route must never send a supplier credential")

	account.Extra["a6_pool"] = map[string]any{"protocol": "messages", "model": model}
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	_, err = svc.Forward(c.Request.Context(), c, account, parsed)
	require.Error(t, err)
	require.Nil(t, transport.lastReq, "an ordinary group cannot dispatch a registered supplier")
}
