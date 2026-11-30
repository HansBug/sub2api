package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/a6cache"
	"github.com/Wei-Shaw/sub2api/internal/testutil/redisfixture"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

func a6FixtureMap(t *testing.T, fields map[string]any, key string) map[string]any {
	t.Helper()
	object, ok := fields[key].(map[string]any)
	require.Truef(t, ok, "expected %q to be a JSON object, got %T", key, fields[key])
	return object
}

func a6NativeFixture() (*a6AccountRoute, a6Commit, []Account) {
	const rev = "0123456789abcdef"
	route := &a6AccountRoute{groupID: 2, policyChannelID: 1, userID: 123, apiKeyID: 456, model: "gpt-6.2-astra"}
	c := a6Commit{Group: 2, Revision: rev, Observed: time.Now().Add(-time.Minute), Expires: time.Now().Add(time.Hour), Feasible: true, Cap: 1, Members: map[string]a6CommittedMember{}, Failovers: map[string]a6Failure{
		"11": {Domain: "11", Weights: map[string]float64{"22": .5, "33": .5}}, "22": {Domain: "22", Weights: map[string]float64{"11": .5, "33": .5}}}}
	var rows []Account
	for i, w := range []float64{.75, .25, 0} {
		sid := int64(11 * (i + 1))
		id := int64(i + 71)
		role := "standby"
		if w > 0 {
			role = "primary"
		}
		a := a6TestMember(id)
		a.Name = fmt.Sprintf("A6 S%d", sid)
		a.Extra["a6_pool"] = map[string]any{"model": route.model, "version": 1, "supplier_id": sid, "channel_id": sid + 10, "listing_id": sid + 20}
		a.Extra["a6_dispatch"] = map[string]any{"model": route.model, "revision": rev, "share": w, "role": role, "state": "selected", "domain": fmt.Sprint(sid)}
		rows = append(rows, a)
		c.IDs = append(c.IDs, id)
		share := w
		c.Members[fmt.Sprint(id)] = a6CommittedMember{a6Binding: a6Binding{sid, sid + 10, sid + 20}, a6Allocation: a6Allocation{Share: &share, Role: role, State: "selected", Domain: fmt.Sprint(sid)}}
	}
	return route, c, rows
}
func TestA6NativeCommittedPlanAndAtomicEnrollment(t *testing.T) {
	s := new(OpenAIGatewayService)
	ctx := context.Background()
	r, commit, rows := a6NativeFixture()
	check := func() (*a6Plan, error) { return s.a6CompilePlan(ctx, r, commit, rows, time.Now()) }
	p, err := check()
	require.NoError(t, err)
	require.Len(t, p.weights, 2)
	commit.Failovers["33"] = a6Failure{Domain: "33", Weights: map[string]float64{"11": .75, "22": .25}}
	_, err = check()
	require.NoError(t, err)
	first := a6FixtureMap(t, rows[0].Extra, "a6_dispatch")
	first["share"] = .7
	_, err = check()
	require.Error(t, err)
	first["share"] = .75
	rows[0].Extra["a6_dispatch_previous"] = first
	rows[0].Extra["a6_dispatch"] = map[string]any{"model": r.model, "revision": "9999999999999999", "share": 0., "role": "standby", "state": "excluded", "domain": "11"}
	p, err = check()
	require.NoError(t, err)
	require.Equal(t, .75, p.weights["71/11/21/31"])
	selected := commit.Members["71"]
	r.accountID, r.revision, r.expected = 71, commit.Revision, &selected
	require.True(t, r.matches(&rows[0]))
	base := a6TestMember(88)
	base.Name = "A6 S88"
	base.Extra["a6_pool"] = map[string]any{"version": 1, "model": r.model, "supplier_id": 88, "channel_id": 98, "listing_id": 108}
	base.Extra["a6_dispatch"] = map[string]any{"model": r.model, "revision": "", "share": 0, "role": "standby", "state": "managed_pending", "domain": "88"}
	rows = append(rows, base)
	_, err = check()
	require.Error(t, err)
	rows[3].Extra["a6_dispatch_pending"] = true
	p, err = check()
	require.NoError(t, err)
	require.Len(t, p.members, 3)
	rows[0].Status = "inactive"
	p, err = check()
	require.NoError(t, err)
	require.Equal(t, map[string]float64{"72/22/32/42": .5, "73/33/43/53": .5}, p.weights)
	rows[2].Status = "inactive"
	_, err = check()
	require.Error(t, err)
	rows[2].Status = StatusActive
	rows[0].Status = StatusActive
	health := map[string]any{"version": 1, "model": r.model, "supplier_id": 11, "channel_id": 21, "listing_id": 31, "until": time.Now().Add(time.Minute).Format(time.RFC3339)}
	rows[0].Extra["a6_dispatch_health"] = health
	p, err = check()
	require.NoError(t, err)
	require.False(t, p.allowed["71/11/21/31"])
	health["listing_id"] = 111
	_, err = check()
	require.Error(t, err)
	health["until"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	p, err = check()
	require.NoError(t, err)
	require.True(t, p.allowed["71/11/21/31"])
	commit.Cap = .35
	_, err = check()
	require.Error(t, err)
}
func TestA6NativePendingReplacementLifecycle(t *testing.T) {
	gateway := new(OpenAIGatewayService)
	route, commit, rows := a6NativeFixture()
	pending := a6TestMember(80)
	pending.Name = "A6 S11"
	pending.Extra["a6_dispatch_pending"] = true
	pending.Extra["a6_pool"] = map[string]any{"version": 1, "model": route.model, "supplier_id": 11, "channel_id": 121, "listing_id": 131}
	staged := map[string]any{"model": route.model, "revision": "", "share": 0., "role": "standby", "state": "managed_pending", "domain": "11"}
	pending.Extra["a6_dispatch"] = staged
	rows = append(rows, pending)
	for _, tc := range []struct {
		state, revision, role string
		share                 float64
		allowed               bool
	}{
		{"managed_pending", "", "standby", 0, true},
		{"managed_pending", "", "primary", .5, false},
		{"selected", "0123456789abcde9", "primary", .5, true},
		{"selected", "", "primary", .5, false},
		{"excluded", "0123456789abcde9", "primary", .5, false},
		{"halted", "0123456789abcde9", "standby", 0, true},
	} {
		staged["state"], staged["revision"], staged["role"], staged["share"] = tc.state, tc.revision, tc.role, tc.share
		p, err := gateway.a6CompilePlan(context.Background(), route, commit, rows, time.Now())
		if tc.allowed {
			require.NoError(t, err)
			require.Len(t, p.accounts, 3)
			require.NotContains(t, p.accounts, pending.ID)
		} else {
			require.Error(t, err)
		}
	}
}

func TestA6NativeRedisWeightedAffinity(t *testing.T) {
	ctx := context.Background()
	r, c, rows := a6NativeFixture()
	s := new(OpenAIGatewayService)
	p, err := s.a6CompilePlan(ctx, r, c, rows, time.Now())
	require.NoError(t, err)
	server := miniredis.RunT(t)
	r.cache = a6cache.New(redisfixture.NewClient(t, server))
	var lock sync.Mutex
	counts := map[int64]int{}
	modes := map[string]int{}
	var wg sync.WaitGroup
	dispatch := func(affinity a6AffinityKeys) {
		defer wg.Done()
		m, kind, e := p.pick(ctx, r, affinity, "", "")
		lock.Lock()
		defer lock.Unlock()
		if e != nil {
			t.Error(e)
			return
		}
		counts[m.Supplier]++
		modes[kind]++
	}
	for i := 0; i < 120; i++ {
		wg.Add(1)
		go dispatch(a6AffinityKeys{})
	}
	wg.Wait()
	require.Equal(t, map[int64]int{11: 90, 22: 30}, counts)
	scores := server.Keys()
	require.Len(t, scores, 1)
	require.True(t, strings.HasPrefix(scores[0], "a6:native:{2-1}:scores:"))
	require.Equal(t, 24*time.Hour, server.TTL(scores[0]))
	sticky := a6AffinityKeys{keys: []string{r.pinKey("session", "same")}, legacy: []string{r.legacyKey("session", "same")}, modes: "s"}
	counts = map[int64]int{}
	modes = map[string]int{}
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go dispatch(sticky)
	}
	wg.Wait()
	require.Len(t, counts, 1)
	require.Equal(t, map[string]int{"new": 1, "affinity": 31}, modes)
	owner, err := server.Get(sticky.keys[0])
	require.NoError(t, err)
	require.Equal(t, 30*24*time.Hour, server.TTL(sticky.keys[0]))
	delete(p.allowed, owner)
	_, _, err = p.pick(ctx, r, sticky, "", "")
	require.ErrorIs(t, err, errA6Plan)
	unknown := a6AffinityKeys{keys: []string{"missing"}, legacy: []string{"missing-old"}, modes: "r"}
	_, _, err = p.pick(ctx, r, unknown, "", "")
	require.ErrorIs(t, err, errA6Continuity)
	require.Equal(t, "a6abe3380f20aec85c3f11573d065fc336f659ec4fe0c286800d3a00a0489cee", a6LegacyDigest("key-v3", r.model))
	require.Equal(t, "c53e3cb8e1de05211a1a5ddf18f39f3cab63bb029cbe23fc504a835a62430d6c", a6LegacyDigest("can<>&", "工具😀\x7f"))
	other := "73/33/43/53"
	require.NoError(t, server.Set("missing-old", other))
	server.SetTTL("missing-old", time.Hour)
	result, kind, err := p.pick(ctx, r, unknown, "", "")
	require.NoError(t, err)
	require.Equal(t, other, result.owner)
	require.Equal(t, "affinity", kind)
	saved, err := server.Get("missing")
	require.NoError(t, err)
	require.Equal(t, other, saved)
	// No requests retain credentials in data persisted by the scheduler.
	for _, key := range server.Keys() {
		require.False(t, strings.Contains(key, "key-v3"))
	}
}

type a6MissingLegacyOwner struct {
	*stubGatewayCache
	cause error
}

func (c a6MissingLegacyOwner) GetSessionAccountID(context.Context, int64, string) (int64, error) {
	return 0, c.cause
}

func TestA6NativeMissingLegacyOwnerAndStorageFailure(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	r, _, _ := a6NativeFixture()
	client := redisfixture.NewClient(t, server)
	r.cache = a6cache.New(client)
	missing := client.Get(ctx, "absent-response-owner").Err()
	require.Error(t, missing)
	for _, tc := range []struct{ cause, expected error }{
		{ErrStickySessionNotFound, errA6Continuity},
		{missing, errA6Continuity},
		{context.DeadlineExceeded, errA6Plan},
	} {
		svc := &OpenAIGatewayService{cache: a6MissingLegacyOwner{&stubGatewayCache{}, tc.cause}}
		_, _, err := svc.a6Prior(ctx, r, "resp_unknown_native")
		require.ErrorIs(t, err, tc.expected)
	}
}

func TestA6NativeContinuityRoutesUseOnlyLiveCommittedAccounts(t *testing.T) {
	r, c, rows := a6NativeFixture()
	raw := map[string]any{}
	require.True(t, a6Decode(c, &raw))
	raw["continuity_first"], raw["continuity_state"], raw["normal_merchant_cap"] = true, "degraded", .35
	raw["merchant_cap"], raw["usable_forecast_per_hour"] = .75, 100.
	members := a6FixtureMap(t, raw, "members")
	for _, a := range rows {
		member := a6FixtureMap(t, members, fmt.Sprint(a.ID))
		member["capacity_per_hour"] = 120.
		a6FixtureMap(t, a.Extra, "a6_dispatch")["capacity_per_hour"] = 120.
	}
	failovers := a6FixtureMap(t, raw, "failovers")
	failovers["11"] = map[string]any{"domain": "11", "weights": map[string]float64{"33": 1}, "merchant_cap": 1.}
	failovers["22"] = map[string]any{"domain": "22", "weights": map[string]float64{"11": .5, "33": .5}, "merchant_cap": .5}
	require.True(t, a6Decode(raw, &c))
	s := new(OpenAIGatewayService)
	ctx := context.Background()
	check := func() *a6Plan {
		t.Helper()
		p, err := s.a6CompilePlan(ctx, r, c, rows, time.Now())
		require.NoError(t, err)
		return p
	}
	a, b, reserve := "71/11/21/31", "72/22/32/42", "73/33/43/53"
	require.Equal(t, map[string]float64{a: .75, b: .25}, check().weights)
	rows[0].Schedulable = false
	require.Equal(t, map[string]float64{reserve: 1}, check().weights)
	rows[1].GroupIDs = nil
	p := check()
	require.Equal(t, map[string]float64{reserve: 1}, p.weights)
	require.False(t, p.allowed[b])
	rows = rows[2:]
	rows[0].Concurrency = 0
	p = check()
	require.Equal(t, map[string]float64{reserve: 1}, p.weights)
	require.Len(t, p.allowed, 1)
	rows[0].Credentials["api_key"] = ""
	_, err := s.a6CompilePlan(ctx, r, c, rows, time.Now())
	require.Error(t, err)
}

func TestA6NativeContinuityDrainingResumesOnlyItsOwnPins(t *testing.T) {
	r, c, rows := a6NativeFixture()
	raw := map[string]any{}
	require.True(t, a6Decode(c, &raw))
	raw["continuity_first"], raw["continuity_state"], raw["normal_merchant_cap"] = true, "protected", .75
	raw["merchant_cap"], raw["usable_forecast_per_hour"] = .75, 100.
	raw["failovers"] = map[string]any{} // An incomplete slow-monitor projection must not stop healthy accounts.
	members := a6FixtureMap(t, raw, "members")
	for i, a := range rows {
		m := a6FixtureMap(t, members, fmt.Sprint(a.ID))
		d := a6FixtureMap(t, a.Extra, "a6_dispatch")
		if i == 2 {
			m["state"], d["state"] = "draining", "draining"
		} else {
			m["capacity_per_hour"], d["capacity_per_hour"] = 20., 20.
		}
	}
	var commit a6Commit
	require.True(t, a6Decode(raw, &commit))
	rows[0].Status, rows[1].Status = "inactive", "inactive"
	s := new(OpenAIGatewayService)
	ctx := context.Background()
	p, err := s.a6CompilePlan(ctx, r, commit, rows, time.Now())
	require.NoError(t, err)
	require.Empty(t, p.weights)
	server := miniredis.RunT(t)
	r.cache = a6cache.New(redisfixture.NewClient(t, server))
	_, _, err = p.pick(ctx, r, a6AffinityKeys{}, "", "")
	require.ErrorIs(t, err, errA6Plan)
	obj, kind, err := p.pick(ctx, r, a6AffinityKeys{}, "73/33/43/53", "")
	require.NoError(t, err)
	require.Equal(t, int64(73), obj.accountID)
	require.Equal(t, "affinity", kind)
}

func TestA6NativeContinuityOverflowUsesStandbyCapacity(t *testing.T) {
	r, c, rows := a6NativeFixture()
	raw := map[string]any{}
	require.True(t, a6Decode(c, &raw))
	raw["continuity_first"], raw["continuity_state"], raw["normal_merchant_cap"] = true, "degraded", .35
	raw["merchant_cap"], raw["usable_forecast_per_hour"] = .75, 100.
	raw["failovers"] = map[string]any{}
	members := a6FixtureMap(t, raw, "members")
	for i, capacity := range []float64{100, 25, 120} {
		m := a6FixtureMap(t, members, fmt.Sprint(rows[i].ID))
		m["capacity_per_hour"] = capacity
		a6FixtureMap(t, rows[i].Extra, "a6_dispatch")["capacity_per_hour"] = capacity
	}
	var commit a6Commit
	require.True(t, a6Decode(raw, &commit))
	rows[0].Status = "inactive"
	s := new(OpenAIGatewayService)
	p, err := s.a6CompilePlan(context.Background(), r, commit, rows, time.Now())
	require.NoError(t, err)
	require.InDelta(t, .25, p.weights["72/22/32/42"], 1e-8)
	require.InDelta(t, .75, p.weights["73/33/43/53"], 1e-8)
}
