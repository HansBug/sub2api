package service

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func a6TestMember(id int64) Account {
	return Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, GroupIDs: []int64{2}, Concurrency: 4, Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{"api_key": "fixture", "base_url": "https://api.a6api.vip/v1", "model_mapping": map[string]any{"gpt-6.2-astra": "gpt-6.2-astra"}},
		Extra:       map[string]any{"a6_pool": map[string]any{"model": "gpt-6.2-astra"}, "a6_dispatch": map[string]any{"model": "gpt-6.2-astra", "state": "selected"}, "openai_ws_force_http": true, "openai_responses_mode": "force_responses", "openai_passthrough": false}}
}

func TestA6AccountRouteSelectsOnlyChosenNativeID(t *testing.T) {
	const model = "gpt-6.2-astra"
	groupID := int64(2)
	accounts := []Account{a6TestMember(71), a6TestMember(72)}
	var acquired, released []int64
	results := map[int64]bool{71: true, 72: true}
	gateway := &OpenAIGatewayService{accountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts}, concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: results, acquiredIDs: &acquired, releasedIDs: &released})}
	ctx := withA6TestRoute(context.Background(), groupID, 72, model)
	pick := func(ctx context.Context, gid *int64, model string, excluded map[int64]struct{}) (*AccountSelectionResult, error) {
		out, _, err := gateway.SelectAccountWithScheduler(ctx, gid, "resp_owned_by_someone_else", "unrelated prior sticky", model, excluded, OpenAIUpstreamTransportAny, false)
		return out, err
	}
	selected, err := pick(ctx, &groupID, model, nil)
	require.NoError(t, err)
	require.Equal(t, int64(72), selected.Account.ID)
	require.True(t, selected.Acquired)
	selected.ReleaseFunc()
	require.Equal(t, []int64{72}, released)
	accounts[1].Concurrency = 9
	results[72] = false
	waiting, err := pick(ctx, &groupID, model, nil)
	require.NoError(t, err)
	require.False(t, waiting.Acquired)
	require.Equal(t, int64(72), waiting.WaitPlan.AccountID)
	require.Equal(t, 9, waiting.WaitPlan.MaxConcurrency)
	require.Equal(t, []int64{72, 72}, acquired)
	original := *waiting.Account
	fresh, ok := gateway.RefreshA6AccountForForward(ctx, &original)
	require.True(t, ok)
	require.Equal(t, int64(72), fresh.ID)
	accounts[1].Concurrency = 2
	_, ok = gateway.RefreshA6AccountForForward(ctx, &original)
	require.False(t, ok)
	for _, mutate := range []func(*Account){
		func(a *Account) { a.Concurrency = -1 },
		func(a *Account) { a.Status = "inactive" },
		func(a *Account) { a.Schedulable = false },
		func(a *Account) { a.GroupIDs = nil },
		func(a *Account) { a.GroupIDs = []int64{3} },
		func(a *Account) { a.GroupIDs = []int64{2, 3} },
		func(a *Account) { a6FixtureMap(t, a.Extra, "a6_dispatch")["state"] = "excluded" },
		func(a *Account) { a6FixtureMap(t, a.Extra, "a6_pool")["model"] = "wrong" },
		func(a *Account) { a.Credentials["model_mapping"] = map[string]any{model: "other"} },
		func(a *Account) { a.Extra["quota_limit"], a.Extra["quota_used"] = 1., 1. },
		func(a *Account) { a.Type = AccountTypeOAuth },
		func(a *Account) { a.Extra["openai_ws_force_http"] = false },
	} {
		accounts[1] = a6TestMember(72)
		mutate(&accounts[1])
		selection, err := pick(ctx, &groupID, model, nil)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
		require.Nil(t, selection)
		_, ok := gateway.RefreshA6AccountForForward(ctx, &original)
		require.False(t, ok)
	}
	accounts[1] = a6TestMember(72)
	_, err = pick(ctx, &groupID, model, map[int64]struct{}{72: {}})
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	_, err = pick(ctx, nil, model, nil)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	otherGroup := int64(3)
	_, err = pick(ctx, &otherGroup, model, nil)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	_, err = pick(ctx, &groupID, "different", nil)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	_, err = pick(withA6TestRoute(context.Background(), 2, 88, model), &groupID, model, nil)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Equal(t, []int64{72, 72}, acquired)
}

func TestA6AccountRouteTransportBeforeAndAfterSpend(t *testing.T) {
	const model = "gpt-6.2-astra"
	chosen, other := a6TestMember(72), a6TestMember(71)
	transport := &pluginRoutingHTTPUpstream{}
	gateway := &OpenAIGatewayService{httpUpstream: transport}
	send := func(ctx context.Context, account *Account, path string) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.a6api.vip"+path, strings.NewReader(`{"model":"gpt-6.2-astra"}`))
		require.NoError(t, err)
		res, err := gateway.doOpenAIUpstream(req, "", account)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		return res.StatusCode
	}
	ctx := WithA6ResponsesAttempt(withA6TestRoute(context.Background(), 2, 72, model))
	require.Equal(t, 409, send(ctx, &other, "/v1/responses"))
	require.Equal(t, 0, transport.doCalls)
	ctx = WithA6ResponsesAttempt(withA6TestRoute(context.Background(), 2, 72, model))
	require.Equal(t, 409, send(ctx, &chosen, "/v1/chat/completions"))
	require.Equal(t, 0, transport.doCalls)
	ctx = WithA6ResponsesAttempt(withA6TestRoute(context.Background(), 2, 72, model))
	require.Equal(t, 200, send(ctx, &chosen, "/v1/responses"))
	require.Equal(t, 409, send(ctx, &chosen, "/v1/responses"))
	require.Equal(t, 409, send(ctx, &other, "/v1/responses"))
	require.Equal(t, 1, transport.doCalls)
}

func TestA6AccountRouteConcurrentTransportAttempts(t *testing.T) {
	account := a6TestMember(72)
	ctx := WithA6ResponsesAttempt(withA6TestRoute(context.Background(), 2, 72, "gpt-6.2-astra"))
	var workers sync.WaitGroup
	var authorized, refused atomic.Int32
	for i := 0; i < 32; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.a6api.vip/v1/responses", strings.NewReader(`{"model":"gpt-6.2-astra"}`))
			if err != nil {
				return
			}
			req.Header.Set("X-A6-Route-Group", "2")
			pass, block := guardA6ResponsesTransport(req, &account)
			if pass != nil {
				if pass.Header.Get("X-A6-Route-Group") == "" && pass.GetBody == nil && HTTPUpstreamRedirectsDisabled(pass.Context()) {
					authorized.Add(1)
				}
				assert.NoError(t, pass.Body.Close())
			} else if block != nil {
				if block.StatusCode == http.StatusConflict {
					refused.Add(1)
				}
				assert.NoError(t, block.Body.Close())
			}
		}()
	}
	workers.Wait()
	require.Equal(t, int32(1), authorized.Load())
	require.Equal(t, int32(31), refused.Load())
}

func withA6TestRoute(ctx context.Context, gid, aid int64, model string) context.Context {
	return context.WithValue(ctx, a6AccountRouteKey{}, &a6AccountRoute{groupID: gid, accountID: aid, model: model})
}
