package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/a6cache"
	"github.com/Wei-Shaw/sub2api/internal/testutil/redisfixture"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type a6SessionAccounts struct {
	schedulerTestOpenAIAccountRepo
}

func (repo a6SessionAccounts) ListAllWithFilters(context.Context, string, string, string, string, int64, string) ([]Account, error) {
	return repo.accounts, nil
}

type a6SessionChannel struct {
	ChannelRepository
	channel Channel
}

func (repo a6SessionChannel) GetByID(_ context.Context, id int64) (*Channel, error) {
	if repo.channel.ID != id {
		return nil, ErrChannelNotFound
	}
	return &repo.channel, nil
}

type a6SessionFixture struct {
	gateway *OpenAIGatewayService
	route   *a6AccountRoute
	rows    []Account
	stock   *schedulerTestGatewayCache
}

func newA6SessionFixture(t *testing.T, server *miniredis.Miniredis) *a6SessionFixture {
	return newA6ModelSessionFixture(t, server, "gpt-6.2-astra")
}

func newA6ModelSessionFixture(t *testing.T, server *miniredis.Miniredis, model string) *a6SessionFixture {
	t.Helper()
	r, commit, rows := a6NativeFixture()
	r.model = model
	for i := range rows {
		a6FixtureMap(t, rows[i].Extra, "a6_pool")["model"] = model
		a6FixtureMap(t, rows[i].Extra, "a6_dispatch")["model"] = model
		rows[i].Credentials["model_mapping"] = map[string]any{model: model}
	}
	r.cache = a6cache.New(redisfixture.NewClient(t, server))
	channel := Channel{
		ID: r.policyChannelID, Status: StatusActive, GroupIDs: []int64{r.groupID}, BillingModelSource: BillingModelSourceUpstream,
		FeaturesConfig: map[string]any{"a6_dispatch": map[string]any{"version": 1, "models": map[string]a6Commit{r.model: commit}}},
	}
	channels := &ChannelService{repo: a6SessionChannel{channel: channel}}
	channels.cache.Store(populateChannelCache([]Channel{channel}, map[int64]string{r.groupID: PlatformOpenAI}))
	stock := &schedulerTestGatewayCache{}
	gateway := &OpenAIGatewayService{
		cfg: &config.Config{}, accountRepo: a6SessionAccounts{schedulerTestOpenAIAccountRepo{accounts: rows}},
		channelService: channels, cache: stock,
	}
	return &a6SessionFixture{gateway: gateway, route: r, rows: rows, stock: stock}
}

func (f *a6SessionFixture) channel(t *testing.T) Channel {
	t.Helper()
	channel, err := f.gateway.channelService.repo.GetByID(context.Background(), f.route.policyChannelID)
	require.NoError(t, err)
	return *channel
}

func (f *a6SessionFixture) registerProtocol(t *testing.T, protocol string) {
	t.Helper()
	channel := f.channel(t)
	dispatch := a6FixtureMap(t, channel.FeaturesConfig, "a6_dispatch")
	dispatch["protocol"] = protocol
	heads, ok := dispatch["models"].(map[string]a6Commit)
	require.True(t, ok)
	head := heads[f.route.model]
	enabled := true
	head.Protocol, head.Enabled = protocol, &enabled
	heads[f.route.model] = head
	f.gateway.channelService.repo = a6SessionChannel{channel: channel}
}

func (f *a6SessionFixture) request(body string, headers http.Header, apiKeyID int64) (*gin.Context, string) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	if headers != nil {
		c.Request.Header = headers.Clone()
	}
	r := f.route
	c.Request = c.Request.WithContext(WithA6NativeScope(c.Request.Context(), r.groupID, r.policyChannelID, r.userID, apiKeyID, r.model, r.cache, ""))
	hash := f.gateway.GenerateSessionHash(c, []byte(body))
	c.Request = c.Request.WithContext(WithOpenAIGuardianParentAffinity(c.Request.Context(), c, []byte(body), r.model))
	return c, hash
}

func (f *a6SessionFixture) prepare(body string, headers http.Header, apiKeyID int64) (*a6AccountRoute, int, error) {
	c, hash := f.request(body, headers, apiKeyID)
	ctx := c.Request.Context()
	status, err := f.gateway.PrepareA6NativeRoute(ctx, c, f.route.model, []byte(body), hash)
	return a6RouteFromContext(ctx), status, err
}

func TestA6NativeContentSessionAtomicAcrossReplicas(t *testing.T) {
	server := miniredis.RunT(t)
	replicas := []*a6SessionFixture{newA6SessionFixture(t, server), newA6SessionFixture(t, server)}
	const first = `{"model":"gpt-6.2-astra","input":[{"role":"user","content":"hello"}]}`
	const next = `{"model":"gpt-6.2-astra","input":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"next"}]}`
	results := make(chan *a6AccountRoute, 24)
	var wg sync.WaitGroup
	for i := 0; i < cap(results); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f := replicas[i%2]
			r, _, err := f.prepare([]string{first, next}[i%2], nil, f.route.apiKeyID)
			if err != nil {
				t.Error(err)
				return
			}
			results <- r
		}()
	}
	wg.Wait()
	close(results)
	kinds := map[string]int{}
	ids := map[int64]int{}
	for r := range results {
		kinds[r.kind]++
		ids[r.accountID]++
	}
	require.Equal(t, map[string]int{"new": 1, "affinity": 23}, kinds)
	require.Equal(t, map[int64]int{71: 24}, ids)

	// Independent first prompts consume the remaining turns in the 3:1 plan.
	counts := map[int64]int{71: 1}
	for i := 1; i < 8; i++ {
		body := fmt.Sprintf(`{"model":"gpt-6.2-astra","input":[{"role":"user","content":"different %d"}]}`, i)
		f := replicas[i%2]
		r, _, err := f.prepare(body, nil, f.route.apiKeyID)
		require.NoError(t, err)
		require.Equal(t, "new", r.kind)
		counts[r.accountID]++
	}
	require.Equal(t, map[int64]int{71: 6, 72: 2}, counts)
	// The native pin is scoped per API key even if two users send the same prefix.
	r, _, err := replicas[0].prepare(first, nil, replicas[0].route.apiKeyID+1)
	require.NoError(t, err)
	require.Equal(t, "new", r.kind)
	for i := 0; i < 2; i++ {
		r, _, err := replicas[0].prepare("{}", nil, replicas[0].route.apiKeyID)
		require.NoError(t, err)
		require.Equal(t, "new", r.kind)
	}
}

func TestA6NativeAdoptsEligibleStockSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		header     http.Header
		body       string
		currentID  int64
		legacyID   int64
		readLegacy bool
		cooldown   bool
		wantID     int64
		wantKind   string
	}{
		{"content", nil, `{"input":"hello"}`, 73, 0, false, false, 73, "affinity"},
		{"header", http.Header{"X-Conversation-Id": {"thread"}}, `{"prompt_cache_key":"shared"}`, 73, 0, false, false, 73, "affinity"},
		{"prompt cache key", nil, `{"prompt_cache_key":"cache"}`, 73, 0, false, false, 73, "affinity"},
		{"sha256 enabled", nil, `{"input":"hello"}`, 0, 73, true, false, 73, "affinity"},
		{"sha256 disabled", nil, `{"input":"hello"}`, 0, 73, false, false, 71, "new"},
		{"current precedes sha256", nil, `{"input":"hello"}`, 72, 73, true, false, 72, "affinity"},
		{"removed account", nil, `{"input":"hello"}`, 999, 0, false, false, 71, "new"},
		{"cooldown", nil, `{"input":"hello"}`, 73, 0, false, true, 71, "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newA6SessionFixture(t, miniredis.RunT(t))
			f.gateway.cfg.Gateway.OpenAIWS.SessionHashReadOldFallback = tc.readLegacy
			c, hash := f.request(tc.body, tc.header, f.route.apiKeyID)
			cache := f.stock
			cache.sessionBindings = map[string]int64{
				"openai:" + hash: tc.currentID, "openai:" + openAILegacySessionHashFromContext(c.Request.Context()): tc.legacyID,
			}
			if tc.cooldown {
				until := time.Now().Add(time.Hour)
				f.rows[2].RateLimitResetAt = &until
			}
			r, _, err := f.prepare(tc.body, tc.header, f.route.apiKeyID)
			require.NoError(t, err)
			require.Equal(t, tc.wantID, r.accountID)
			require.Equal(t, tc.wantKind, r.kind)

			// Once the tenant has a native pin, a changed stock binding cannot redirect it.
			cache.sessionBindings["openai:"+hash] = 72
			r, _, err = f.prepare(tc.body, tc.header, f.route.apiKeyID)
			require.NoError(t, err)
			require.Equal(t, tc.wantID, r.accountID)
			require.Equal(t, "affinity", r.kind)
		})
	}
}

func TestA6NativeStrongContinuityAndSharedCacheKey(t *testing.T) {
	server := miniredis.RunT(t)
	f := newA6SessionFixture(t, server)
	const shared = `{"prompt_cache_key":"shared","input":"hello"}`
	const other = "73/33/43/53"
	key := f.route.apiKeyID
	r, _, err := f.prepare(shared, nil, key)
	require.NoError(t, err)
	require.Equal(t, int64(71), r.accountID)
	prior := *f.route
	prior.owner, prior.conversation = other, "known"
	rememberA6Response(context.WithValue(context.Background(), a6AccountRouteKey{}, &prior), "known")
	for _, kind := range []string{"response", "conversation"} {
		pin := f.route.pinKey(kind, "known")
		owner, err := server.Get(pin)
		require.NoError(t, err)
		require.Equal(t, other, owner)
		require.Equal(t, 30*24*time.Hour, server.TTL(pin))
	}
	header := http.Header{"Session-Id": {"independent-thread"}}
	r, _, err = f.prepare(shared, header, key)
	require.NoError(t, err)
	require.Equal(t, "new", r.kind)
	for _, body := range []string{
		`{"prompt_cache_key":"shared","previous_response_id":"known"}`,
		`{"prompt_cache_key":"shared","conversation":{"id":"known"}}`,
		`{"input":"hello","previous_response_id":"known"}`,
	} {
		r, _, err = f.prepare(body, nil, key)
		require.NoError(t, err)
		require.Equal(t, int64(73), r.accountID)
	}
	r, _, err = f.prepare(shared, nil, key)
	require.NoError(t, err)
	require.Equal(t, int64(71), r.accountID)

	// Post-slot admission normally writes a stock binding. A response owner is
	// only authoritative for its own chain, including when the slot had to wait.
	const turn = `{"previous_response_id":"known","prompt_cache_key":"shared"}`
	c, stockHash := f.request(turn, nil, key)
	f.stock.sessionBindings = map[string]int64{"openai:" + stockHash: 71}
	_, err = f.gateway.PrepareA6NativeRoute(c.Request.Context(), c, f.route.model, []byte(turn), stockHash)
	require.NoError(t, err)
	require.NoError(t, f.gateway.BindStickySessionAfterProfitAdmission(c.Request.Context(), &f.route.groupID, stockHash, 73))
	stockID, err := f.gateway.getStickySessionAccountID(c.Request.Context(), &f.route.groupID, stockHash)
	require.NoError(t, err)
	require.Equal(t, int64(71), stockID)

	// A group-scoped scheduling hint cannot satisfy a hard identifier.
	_, hash := f.request(shared, nil, key)
	f.stock.sessionBindings = map[string]int64{"openai:" + hash: 73}
	for _, tc := range []struct {
		body    string
		headers http.Header
		key     int64
	}{
		{`{"previous_response_id":"known","prompt_cache_key":"shared"}`, nil, key + 1},
		{`{"previous_response_id":"unknown","prompt_cache_key":"shared"}`, nil, key},
		{`{"conversation":"unknown","prompt_cache_key":"shared"}`, nil, key},
		{`{"previous_response_id":"known","prompt_cache_key":"shared"}`, header, key},
		{`{"input":[{"type":"item_reference","id":"x"}]}`, nil, key},
		{shared, http.Header{"X-Codex-Turn-State": {"state"}}, key + 1},
	} {
		_, status, err := f.prepare(tc.body, tc.headers, tc.key)
		require.ErrorIs(t, err, errA6Continuity)
		require.Equal(t, http.StatusConflict, status)
	}
}

func TestA6NativeSoftSessionExpiryAndHealth(t *testing.T) {
	server := miniredis.RunT(t)
	f := newA6SessionFixture(t, server)
	f.gateway.cfg.Gateway.OpenAIWS.StickySessionTTLSeconds = 10
	const body = `{"input":"first prompt"}`
	key := f.route.apiKeyID
	header := http.Header{"Session-Id": {"explicit"}}
	check := func(headers http.Header, kind string) int64 {
		t.Helper()
		r, _, err := f.prepare(body, headers, key)
		require.NoError(t, err)
		require.Equal(t, kind, r.kind)
		return r.accountID
	}
	soft := check(nil, "new")
	hard := check(header, "new")
	server.FastForward(8 * time.Second)
	require.Equal(t, soft, check(nil, "affinity"))
	server.FastForward(8 * time.Second)
	require.Equal(t, soft, check(nil, "affinity"))
	server.FastForward(11 * time.Second)
	require.Equal(t, hard, check(header, "affinity"))
	newAccount := check(nil, "new")
	until := time.Now().Add(time.Hour)
	for i := range f.rows {
		if f.rows[i].ID == newAccount {
			f.rows[i].RateLimitResetAt = &until
		}
	}
	healthy := check(nil, "new")
	require.NotEqual(t, newAccount, healthy)
	require.Equal(t, healthy, check(nil, "affinity"))
}

func TestA6NativeSlotAdmissionKeepsSessionsScoped(t *testing.T) {
	f := newA6SessionFixture(t, miniredis.RunT(t))
	const body = `{"model":"gpt-6.2-astra","input":"the same opening"}`
	key := f.route.apiKeyID
	c, hash := f.request(body, nil, key)
	ctx := c.Request.Context()
	_, err := f.gateway.PrepareA6NativeRoute(ctx, c, f.route.model, []byte(body), hash)
	require.NoError(t, err)
	served := a6RouteFromContext(ctx).accountID
	// A queue wait must not publish this tenant's new assignment in the
	// stock group-wide cache, where another tenant could mistake it for its own.
	require.NoError(t, f.gateway.BindStickySessionAfterProfitAdmission(ctx, &f.route.groupID, hash, served))
	r, _, err := f.prepare(body, nil, key+1)
	require.NoError(t, err)
	require.Equal(t, "new", r.kind)
	// An independently populated stock binding likewise survives admission.
	require.NoError(t, f.gateway.BindStickySession(context.Background(), &f.route.groupID, hash, 73))
	require.NoError(t, f.gateway.BindStickySessionAfterProfitAdmission(ctx, &f.route.groupID, hash, served))
	stock, err := f.gateway.getStickySessionAccountID(ctx, &f.route.groupID, hash)
	require.NoError(t, err)
	require.Equal(t, int64(73), stock)
}

func TestA6NativeSlotAdmissionPreservesStockMigration(t *testing.T) {
	const body = `{"input":"an existing stock session"}`
	for _, oldFormat := range []bool{false, true} {
		t.Run(fmt.Sprintf("sha256=%t", oldFormat), func(t *testing.T) {
			f := newA6SessionFixture(t, miniredis.RunT(t))
			f.gateway.cfg.Gateway.OpenAIWS.SessionHashReadOldFallback = oldFormat
			f.gateway.cfg.Gateway.OpenAIWS.SessionHashDualWriteOld = true
			key := f.route.apiKeyID
			c, currentHash := f.request(body, nil, key)
			stockHash := currentHash
			if oldFormat {
				stockHash = openAILegacySessionHashFromContext(c.Request.Context())
			}
			cache := f.stock
			cache.sessionBindings = map[string]int64{"openai:" + stockHash: 73}
			for _, apiKeyID := range []int64{key, key + 1} {
				c, hash := f.request(body, nil, apiKeyID)
				ctx := c.Request.Context()
				_, err := f.gateway.PrepareA6NativeRoute(ctx, c, f.route.model, []byte(body), hash)
				require.NoError(t, err)
				r := a6RouteFromContext(ctx)
				require.Equal(t, int64(73), r.accountID)
				require.Equal(t, "affinity", r.kind)
				require.NoError(t, f.gateway.BindStickySessionAfterProfitAdmission(ctx, &f.route.groupID, hash, r.accountID))
			}
			require.Equal(t, map[string]int64{"openai:" + stockHash: 73}, cache.sessionBindings)
		})
	}
}

func TestA6NativeGuardianUsesEligibleStockParent(t *testing.T) {
	f := newA6ModelSessionFixture(t, miniredis.RunT(t), codexAutoReviewModel)
	const parent, child = "parent", "review-session"
	key := f.route.apiKeyID
	cache := f.stock
	cache.sessionBindings = map[string]int64{
		"openai:" + DeriveSessionHashFromSeed(parent): 73,
		"openai:" + DeriveSessionHashFromSeed(child):  72,
	}
	header := http.Header{"X-Openai-Subagent": {"guardian"}, "X-Codex-Parent-Thread-Id": {parent}, "Session-Id": {child}}
	r, _, err := f.prepare("{}", header, key)
	require.NoError(t, err)
	require.Equal(t, int64(73), r.accountID)
	require.Equal(t, "affinity", r.kind)

	// A failed parent's session must remain available for its later recovery.
	header.Set("Session-Id", parent)
	f.rows[2].Schedulable = false
	r, _, err = f.prepare("{}", header, key)
	require.NoError(t, err)
	require.Equal(t, "new", r.kind)
	f.rows[2].Schedulable = true
	r, _, err = f.prepare("{}", header, key)
	require.NoError(t, err)
	require.Equal(t, int64(73), r.accountID)
}
