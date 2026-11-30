package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
)

type a6ResponsesAttemptKey struct{}

// WithA6ResponsesAttempt bounds each managed inbound request to one supplier POST.
// Its name is retained for the original single-group Responses integration.
func WithA6ResponsesAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, a6ResponsesAttemptKey{}, new(atomic.Bool))
}

func A6ResponsesAttemptSpent(ctx context.Context) bool {
	spent, _ := ctx.Value(a6ResponsesAttemptKey{}).(*atomic.Bool)
	return spent != nil && spent.Load()
}

func isA6DispatchAccount(account *Account) bool {
	if account == nil || !account.IsOpenAIApiKey() {
		return false
	}
	pool, _ := account.Extra["a6_pool"].(map[string]any)
	dispatch, _ := account.Extra["a6_dispatch"].(map[string]any)
	model, _ := pool["model"].(string)
	return model != "" && dispatch["model"] == model
}

// Registered credentials can only leave under an authenticated native plan,
// including when an operator accidentally attaches the account to a stock group.
func isA6RegisteredAccount(account *Account) bool {
	if account == nil {
		return false
	}
	pool, _ := account.Extra["a6_pool"].(map[string]any)
	_, registered := pool["protocol"]
	return registered
}

func guardA6ResponsesTransport(req *http.Request, account *Account) (*http.Request, *http.Response) {
	ctx := req.Context()
	spent, _ := ctx.Value(a6ResponsesAttemptKey{}).(*atomic.Bool)
	route := a6RouteFromContext(ctx)
	if route != nil {
		// Even the first transport attempt must match the account and exact endpoint. Reject a
		// lost single-send guard or a changed route before any credential reaches another server.
		if spent == nil || !route.matches(account) || !account.IsSchedulableForModelWithContext(ctx, route.model) || req.Method != http.MethodPost ||
			req.URL.Scheme != "https" || req.URL.Host != "api.a6api.vip" || req.URL.User != nil || req.URL.Fragment != "" || req.URL.EscapedPath() != A6ProtocolPath(route.nativeProtocol()) || req.URL.RawQuery != "" || req.URL.ForceQuery {
			if spent != nil {
				spent.Store(true)
			}
			return blockA6ResponsesTransport(req)
		}
	} else if isA6RegisteredAccount(account) {
		return blockA6ResponsesTransport(req)
	} else if spent == nil || (!spent.Load() && !isA6DispatchAccount(account)) {
		return req, nil
	}
	if !spent.CompareAndSwap(false, true) {
		return blockA6ResponsesTransport(req)
	}
	one := req.Clone(WithHTTPUpstreamRedirectsDisabled(ctx))
	one.GetBody = nil
	one.Header.Del("Idempotency-Key")
	one.Header.Del("X-Idempotency-Key")
	for name := range one.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-a6-route-") || strings.EqualFold(name, "X-A6-Authenticated-Group") {
			delete(one.Header, name)
		}
	}
	return one, nil
}

func blockA6ResponsesTransport(req *http.Request) (*http.Request, *http.Response) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, &http.Response{
		StatusCode: http.StatusConflict, Status: "409 Conflict", Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"error":{"type":"gateway_error","code":"a6_route_blocked","message":"The selected supplier request cannot be sent."}}`)), Request: req,
	}
}
