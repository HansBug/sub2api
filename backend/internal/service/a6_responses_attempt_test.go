package service

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestA6ResponsesSingleUpstreamPost(t *testing.T) {
	managed := &Account{ID: 10, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Extra: map[string]any{
		"a6_pool": map[string]any{"model": "sample"}, "a6_dispatch": map[string]any{"model": "sample"},
	}}
	plain := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	transport := &pluginRoutingHTTPUpstream{}
	gateway := &OpenAIGatewayService{httpUpstream: transport}
	ctx := WithA6ResponsesAttempt(context.Background())
	detached, cancel := detachUpstreamContext(ctx)
	defer cancel()
	send := func(context context.Context, account *Account, expected int) {
		req, err := http.NewRequestWithContext(context, http.MethodPost, "https://example.invalid/v1/responses", strings.NewReader("{}"))
		require.NoError(t, err)
		res, err := gateway.doOpenAIUpstream(req, "", account)
		require.NoError(t, err)
		require.Equal(t, expected, res.StatusCode)
		require.NoError(t, res.Body.Close())
	}
	send(detached, managed, http.StatusOK)
	send(ctx, managed, http.StatusConflict)
	send(ctx, plain, http.StatusConflict)
	require.Equal(t, 1, transport.doCalls)
	require.True(t, A6ResponsesAttemptSpent(ctx))
	another := WithA6ResponsesAttempt(context.Background())
	send(another, plain, http.StatusOK)
	send(another, plain, http.StatusOK)
	require.False(t, A6ResponsesAttemptSpent(another))
	send(another, managed, http.StatusOK)
	require.Equal(t, 4, transport.doCalls)
}

func TestA6ResponsesClosesTransportReplayAndRedirects(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Extra: map[string]any{
		"a6_pool": map[string]any{"model": "sample"}, "a6_dispatch": map[string]any{"model": "sample"},
	}}
	req, err := http.NewRequestWithContext(WithA6ResponsesAttempt(context.Background()), http.MethodPost, "https://example.invalid/v1/responses", strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("Idempotency-Key", "caller")
	guarded, blocked := guardA6ResponsesTransport(req, account)
	require.Nil(t, blocked)
	require.True(t, HTTPUpstreamRedirectsDisabled(guarded.Context()))
	require.Nil(t, guarded.GetBody)
	require.Empty(t, guarded.Header.Get("Idempotency-Key"))
	require.Equal(t, "caller", req.Header.Get("Idempotency-Key"))
}
