package service

import (
	"context"

	"github.com/redis/go-redis/v9"
)

type a6AccountRouteKey struct{}
type a6AccountRoute struct {
	expected                                              *a6CommittedMember
	legacyScope                                           string
	groupID, accountID, policyChannelID, userID, apiKeyID int64
	model, revision, kind, owner, conversation            string
	cache                                                 *redis.Client
}

// WithA6NativeScope records the authenticated subscriber and native group. Native policy selection fills the account.
func WithA6NativeScope(ctx context.Context, group, channel, user, key int64, model string, cache *redis.Client, credential string) context.Context {
	r := &a6AccountRoute{groupID: group, policyChannelID: channel, userID: user, apiKeyID: key, model: model, cache: cache}
	if credential != "" {
		r.legacyScope = a6LegacyDigest(credential, model)
	}
	return context.WithValue(ctx, a6AccountRouteKey{}, r)
}

func a6RouteFromContext(ctx context.Context) *a6AccountRoute {
	r, _ := ctx.Value(a6AccountRouteKey{}).(*a6AccountRoute)
	return r
}

func HasA6AccountRoute(ctx context.Context) bool { return a6RouteFromContext(ctx) != nil }

func (r *a6AccountRoute) matches(account *Account) bool {
	if account == nil || account.ID != r.accountID || !r.memberConfiguration(account) {
		return false
	}
	if r.expected != nil {
		var binding a6Binding
		return a6Decode(account.Extra["a6_pool"], &binding) && binding == r.expected.a6Binding && a6MatchesAllocation(account, r.model, r.revision, r.expected.a6Allocation)
	}
	dispatch, _ := account.Extra["a6_dispatch"].(map[string]any)
	return dispatch["state"] == "selected" && (r.revision == "" || dispatch["revision"] == r.revision)
}

func (r *a6AccountRoute) memberConfiguration(account *Account) bool {
	if account == nil || !account.IsOpenAIApiKey() || account.IsShadow() || !openAIStickyAccountMatchesGroup(account, &r.groupID) {
		return false
	}
	// Require an explicitly bound, exclusive account even in native simple mode.
	for _, groupID := range account.GroupIDs {
		if groupID != r.groupID {
			return false
		}
	}
	for _, member := range account.AccountGroups {
		if member.GroupID != r.groupID {
			return false
		}
	}
	pool, _ := account.Extra["a6_pool"].(map[string]any)
	dispatch, _ := account.Extra["a6_dispatch"].(map[string]any)
	mapping := stringMappingFromRaw(account.Credentials["model_mapping"])
	return r.model != "" && pool["model"] == r.model && dispatch["model"] == r.model &&
		len(mapping) == 1 && mapping[r.model] == r.model && account.Concurrency >= 0 && !account.IsPoolMode() &&
		account.IsOpenAIWSForceHTTPEnabled() && account.Extra["openai_responses_mode"] == "force_responses" &&
		account.Extra["openai_passthrough"] == false && len(stringMappingFromRaw(account.Credentials[credKeyHeaderOverrides])) == 0 && account.GetOpenAIBaseURL() == "https://api.a6api.vip/v1" && account.GetCredential("api_key") != ""
}

func (s *OpenAIGatewayService) a6Eligible(ctx context.Context, route *a6AccountRoute, account *Account) bool {
	if !isOpenAICompatibleAccountEligibleForRequestBeforeProfit(ctx, account, PlatformOpenAI, route.model, false, OpenAIEndpointCapabilityResponses) ||
		s.isOpenAIAccountBlockedBySchedulingThreshold(ctx, account) {
		return false
	}
	scheduler := defaultOpenAIAccountScheduler{service: s}
	req := OpenAIAccountScheduleRequest{GroupID: &route.groupID, Platform: PlatformOpenAI, RequestedModel: route.model, RequiredCapability: OpenAIEndpointCapabilityResponses, RequirePrivacySet: s.openAIGroupRequiresPrivacySet(ctx, &route.groupID)}
	return scheduler.isAccountRequestCompatible(ctx, account, req)
}

func (s *OpenAIGatewayService) latestA6Account(ctx context.Context, route *a6AccountRoute) *Account {
	if s.accountRepo == nil {
		return nil
	}
	account, err := s.accountRepo.GetByID(ctx, route.accountID)
	if err != nil || !route.matches(account) {
		return nil
	}
	if !s.a6Eligible(ctx, route, account) || s.checkChannelPricingRestriction(ctx, &route.groupID, route.model) {
		return nil
	}
	return account
}

func (s *OpenAIGatewayService) selectA6Account(ctx context.Context, route *a6AccountRoute, groupID *int64, model string, excluded map[int64]struct{}, platform string) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	decision := OpenAIAccountScheduleDecision{Layer: "a6_native_swrr"}
	if _, failed := excluded[route.accountID]; failed || groupID == nil || *groupID != route.groupID || model != route.model || platform != PlatformOpenAI || s.concurrencyService == nil {
		return nil, decision, ErrNoAvailableAccounts
	}
	account := s.latestA6Account(ctx, route)
	if account == nil {
		return nil, decision, ErrNoAvailableAccounts
	}
	slot, err := s.tryAcquireAccountSlot(ctx, account.ID, account.Concurrency)
	if err != nil {
		return nil, decision, err
	}
	selection := &AccountSelectionResult{Account: account}
	if slot != nil && slot.Acquired {
		selection.Acquired = true
		selection.ReleaseFunc = slot.ReleaseFunc
	} else {
		cfg := s.schedulingConfig()
		selection.WaitPlan = &AccountWaitPlan{AccountID: account.ID, MaxConcurrency: account.Concurrency, Timeout: cfg.FallbackWaitTimeout, MaxWaiting: cfg.FallbackMaxWaiting}
	}
	decision.CandidateCount, decision.TopK = 1, 1
	decision.SelectedAccountID, decision.SelectedAccountType = account.ID, account.Type
	return attachSelectionProfitGate(ctx, selection), decision, nil
}

// Re-read authoritative membership, account state, quota, and binding after any native Redis slot
// wait. A changed concurrency limit cannot be admitted under the preceding slot contract.
func (s *OpenAIGatewayService) RefreshA6AccountForForward(ctx context.Context, selected *Account) (*Account, bool) {
	route := a6RouteFromContext(ctx)
	if route == nil {
		return selected, true
	}
	if selected == nil || selected.ID != route.accountID {
		return nil, false
	}
	ctx = s.withOpenAIQuotaAutoPauseContext(ctx)
	ctx = s.withOpenAIGroupPrivacyRequirement(ctx, &route.groupID)
	if route.cache != nil {
		plan, err := s.a6EffectivePlan(ctx, route)
		if err != nil || !plan.allowed[route.owner] {
			return nil, false
		}
		current := plan.members[route.owner]
		route.expected = &current.a6CommittedMember
		route.revision = plan.revision
	}
	account := s.latestA6Account(ctx, route)
	if account == nil || account.Concurrency != selected.Concurrency {
		return nil, false
	}
	return account, true
}
