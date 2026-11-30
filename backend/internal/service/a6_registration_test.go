package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

func TestA6CloseStopsEstablishedAndFreshRequests(t *testing.T) {
	server := miniredis.RunT(t)
	f := newA6SessionFixture(t, server)
	body := `{"model":"gpt-6.2-astra","input":"one"}`
	bound, status, err := f.prepare(body, nil, 12)
	require.NoError(t, err)
	require.Zero(t, status)
	channel := f.gateway.channelService.repo.(a6SessionChannel).channel
	raw, err := json.Marshal(channel.FeaturesConfig)
	require.NoError(t, err)
	var features map[string]any
	require.NoError(t, json.Unmarshal(raw, &features))
	config := features["a6_dispatch"].(map[string]any)
	head := config["models"].(map[string]any)[f.route.model].(map[string]any)
	head["enabled"] = false // Even a still feasible head cannot reopen a closed policy.
	channel.FeaturesConfig = features
	f.gateway.channelService.repo = a6SessionChannel{channel: channel}
	for i := range f.rows {
		if f.rows[i].ID == bound.accountID {
			ctx := context.WithValue(context.Background(), a6AccountRouteKey{}, bound)
			_, stillAdmitted := f.gateway.RefreshA6AccountForForward(ctx, &f.rows[i])
			require.False(t, stillAdmitted, "a request waiting for an account slot must see the close before forwarding")
		}
	}
	for _, key := range []int64{12, 24} {
		_, status, err = f.prepare(body, nil, key)
		require.Error(t, err)
		require.Equal(t, 503, status)
	}
}

func TestA6RegistrationSurvivesAPIKeyAuthCache(t *testing.T) {
	g := &Group{ID: 42, Platform: PlatformAnthropic, Status: StatusActive, Description: "a6-procurement:v1", IsExclusive: true, CreatedAt: time.Unix(1732410782, 0).UTC()}
	k := &APIKey{ID: 8, GroupID: &g.ID, Group: g, User: &User{ID: 1, Status: StatusActive}}
	s := &APIKeyService{}
	raw, err := json.Marshal(APIKeyAuthCacheEntry{Snapshot: s.snapshotFromAPIKey(context.Background(), k)})
	require.NoError(t, err)
	var entry APIKeyAuthCacheEntry
	require.NoError(t, json.Unmarshal(raw, &entry))
	key, used, err := s.applyAuthCacheEntry("fixture", &entry)
	require.NoError(t, err)
	require.True(t, used)
	require.Equal(t, "a6-procurement:v1", key.Group.Description)
	require.Equal(t, int64(1732410782), key.Group.CreatedAt.Unix())
}

// Records can change between requests. Each lookup sees the authoritative channel and accounts.
type a6RegistrationRepo struct {
	ChannelRepository
	ch *Channel
}

func (repo a6RegistrationRepo) GetChannelIDByGroupID(_ context.Context, group int64) (int64, error) {
	if repo.ch == nil {
		return 0, nil
	}
	return repo.ch.ID, nil
}
func (repo a6RegistrationRepo) GetByID(_ context.Context, id int64) (*Channel, error) {
	if repo.ch == nil || repo.ch.ID != id {
		return nil, ErrChannelNotFound
	}
	return repo.ch, nil
}

func TestA6RegisteredChannelUsesCurrentOwnershipProtocolAndHealth(t *testing.T) {
	srv := miniredis.RunT(t)
	f := newA6ModelSessionFixture(t, srv, "Vendor-Model.Trial_2")
	ch := f.gateway.channelService.repo.(a6SessionChannel).channel
	ch.ID, ch.GroupIDs = 64, []int64{71}
	g := &Group{ID: 71, IsExclusive: true, Status: StatusActive, Platform: PlatformOpenAI, Description: "a6-procurement:v1", ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{f.route.model}}}
	raw, err := json.Marshal(ch.FeaturesConfig)
	require.NoError(t, err)
	var features map[string]any
	require.NoError(t, json.Unmarshal(raw, &features))
	config := features["a6_dispatch"].(map[string]any)
	head := config["models"].(map[string]any)[f.route.model].(map[string]any)
	head["group_id"], head["protocol"], head["enabled"] = 71, "chat_completions", true
	config["protocol"] = "chat_completions"
	ch.FeaturesConfig = features
	f.gateway.channelService.repo = a6RegistrationRepo{ch: &ch}
	for i := range f.rows {
		f.rows[i].GroupIDs = []int64{71}
		f.rows[i].Extra["a6_pool"].(map[string]any)["protocol"] = "chat_completions"
		f.rows[i].Extra["openai_responses_mode"] = "force_chat_completions"
	}
	check := func() (A6NativeRegistration, error) {
		return f.gateway.A6NativeRegistration(context.Background(), g, 0, true, nil)
	}
	reg, err := check()
	require.NoError(t, err)
	require.True(t, reg.Enabled)
	require.Equal(t, int64(64), reg.ChannelID)
	require.Equal(t, "chat_completions", reg.Protocol)
	head["enabled"] = false
	reg, err = check()
	require.NoError(t, err)
	require.False(t, reg.Enabled)
	head["enabled"] = true
	for i := range f.rows {
		f.rows[i].Status = StatusDisabled
	}
	reg, err = check()
	require.NoError(t, err)
	require.False(t, reg.Enabled)
	for i := range f.rows {
		f.rows[i].Status = StatusActive
	}
	for _, corrupt := range []struct{ apply, restore func() }{
		{func() { ch.GroupIDs = []int64{71, 99} }, func() { ch.GroupIDs = []int64{71} }},
		{func() { head["protocol"] = "responses" }, func() { head["protocol"] = "chat_completions" }},
		{func() { head["group_id"] = 72 }, func() { head["group_id"] = 71 }},
		{func() { g.Platform = PlatformAnthropic }, func() { g.Platform = PlatformOpenAI }},
		{func() { delete(head, "enabled") }, func() { head["enabled"] = true }},
		{func() { g.Description = "ordinary" }, func() { g.Description = "a6-procurement:v1" }},
	} {
		corrupt.apply()
		reg, err = check()
		require.Error(t, err)
		require.False(t, reg.Enabled)
		corrupt.restore()
	}
}

func TestA6RegisteredModelAlphabetAndLength(t *testing.T) {
	for _, model := range []string{"Vendor-Model.trial_2", "7", strings.Repeat("A", 79)} {
		require.True(t, IsA6CanonicalModel(model), model)
	}
	for _, model := range []string{"", " Foo", "_foo", "vendor/model", "model:suffix", "my*model", "Ａ", "A6-S42-old", strings.Repeat("a", 80)} {
		require.False(t, IsA6CanonicalModel(model), model)
	}
}

func TestA6RegisteredAccountCannotBeSelectedByStockGroup(t *testing.T) {
	ctx := context.Background()
	account := a6TestMember(92)
	account.Extra["a6_pool"].(map[string]any)["protocol"] = "responses"
	model := "gpt-6.2-astra"
	require.False(t, isOpenAICompatibleAccountEligibleForRequestBeforeProfit(ctx, &account, PlatformOpenAI, model, false, OpenAIEndpointCapabilityResponses))
	require.False(t, (&defaultOpenAIAccountScheduler{service: &OpenAIGatewayService{}}).isAccountRequestCompatible(ctx, &account, OpenAIAccountScheduleRequest{RequestedModel: model, Platform: PlatformOpenAI}))
	account.Platform = PlatformAnthropic
	account.Extra["a6_pool"].(map[string]any)["protocol"] = "messages"
	require.False(t, (&GatewayService{}).isAccountSchedulableForModelSelection(ctx, &account, model))
}
