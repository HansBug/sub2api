package service

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/pkg/a6cache"
)

type a6AccountRouteKey struct{}
type a6AccountRoute struct {
	protocol                                              string
	registered                                            bool
	expected                                              *a6CommittedMember
	legacyScope                                           string
	groupID, accountID, policyChannelID, userID, apiKeyID int64
	model, revision, kind, owner, conversation            string
	cache                                                 *a6cache.Store
}

// WithA6NativeScope records the authenticated subscriber and native group. Native policy selection fills the account.
func WithA6NativeScope(ctx context.Context, group, channel, user, key int64, model string, cache *a6cache.Store, credential string) context.Context {
	r := &a6AccountRoute{protocol: A6ProtocolResponses, groupID: group, policyChannelID: channel, userID: user, apiKeyID: key, model: model, cache: cache}
	if credential != "" {
		r.legacyScope = a6LegacyDigest(credential, model)
	}
	return context.WithValue(ctx, a6AccountRouteKey{}, r)
}

// WithA6NativeProtocolScope records an explicit registration after the native API-key group and channel have been verified.
func WithA6NativeProtocolScope(ctx context.Context, group, channel, user, key int64, model, protocol string, cache *a6cache.Store, credential string) context.Context {
	ctx = WithA6NativeScope(ctx, group, channel, user, key, model, cache, credential)
	r := a6RouteFromContext(ctx)
	r.registered, r.protocol = true, protocol
	return ctx
}

type a6MessagesEligibilityKey struct{}
type a6MessagesEligibilityFunc func(context.Context, *Account, *int64, string) bool

func WithA6MessagesEligibility(ctx context.Context, check a6MessagesEligibilityFunc) context.Context {
	return context.WithValue(ctx, a6MessagesEligibilityKey{}, check)
}

func a6RouteFromContext(ctx context.Context) *a6AccountRoute {
	r, _ := ctx.Value(a6AccountRouteKey{}).(*a6AccountRoute)
	return r
}

func HasA6AccountRoute(ctx context.Context) bool { return a6RouteFromContext(ctx) != nil }

// A registered credential can be considered only in its verified native scope.
// This also excludes it from stock selection on other endpoints or after an
// accidental reassignment, before accounting, slot acquisition or forwarding.
func a6AccountPermittedInScope(ctx context.Context, account *Account, model string) bool {
	if !isA6RegisteredAccount(account) {
		return true
	}
	if ctx == nil {
		return false
	}
	r := a6RouteFromContext(ctx)
	return r != nil && model == r.model && r.memberConfiguration(account)
}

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
	if account == nil || account.Platform != r.platform() || account.Type != AccountTypeAPIKey || account.IsShadow() || !openAIStickyAccountMatchesGroup(account, &r.groupID) {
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
	if r.model == "" || pool["model"] != r.model || dispatch["model"] != r.model ||
		(r.registered || pool["protocol"] != nil) && pool["protocol"] != r.nativeProtocol() ||
		len(mapping) != 1 || mapping[r.model] != r.model || account.Concurrency < 0 || account.IsPoolMode() ||
		len(stringMappingFromRaw(account.Credentials[credKeyHeaderOverrides])) != 0 || account.GetCredential("api_key") == "" {
		return false
	}
	switch r.nativeProtocol() {
	case A6ProtocolMessages:
		return account.Credentials["base_url"] == "https://api.a6api.vip" && account.IsAnthropicAPIKeyPassthroughEnabled()
	case A6ProtocolChatCompletions, A6ProtocolResponses:
		return account.Credentials["base_url"] == "https://api.a6api.vip/v1" && account.IsOpenAIWSForceHTTPEnabled() &&
			account.Extra["openai_passthrough"] == false && account.Extra["openai_responses_mode"] == "force_"+r.nativeProtocol()
	default:
		return false
	}
}

func (s *OpenAIGatewayService) a6Eligible(ctx context.Context, route *a6AccountRoute, account *Account) bool {
	if route.nativeProtocol() == A6ProtocolMessages {
		check, _ := ctx.Value(a6MessagesEligibilityKey{}).(a6MessagesEligibilityFunc)
		return check != nil && check(ctx, account, &route.groupID, route.model)
	}
	capability := OpenAIEndpointCapabilityResponses
	if route.nativeProtocol() == A6ProtocolChatCompletions {
		capability = OpenAIEndpointCapabilityChatCompletions
	}
	if !isOpenAICompatibleAccountEligibleForRequestBeforeProfit(ctx, account, PlatformOpenAI, route.model, false, capability) ||
		s.isOpenAIAccountBlockedBySchedulingThreshold(ctx, account) {
		return false
	}
	scheduler := defaultOpenAIAccountScheduler{service: s}
	req := OpenAIAccountScheduleRequest{GroupID: &route.groupID, Platform: PlatformOpenAI, RequestedModel: route.model, RequiredCapability: capability, RequirePrivacySet: s.openAIGroupRequiresPrivacySet(ctx, &route.groupID)}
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
	if _, failed := excluded[route.accountID]; failed || groupID == nil || *groupID != route.groupID || model != route.model || platform != route.platform() || s.concurrencyService == nil {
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

// SelectA6NativeMessagesAccount uses the same selected native account and slot
// contract as Responses, with Anthropic's group, quota and profit eligibility.
func (s *OpenAIGatewayService) SelectA6NativeMessagesAccount(ctx context.Context, groupID *int64, model string) (*AccountSelectionResult, error) {
	r := a6RouteFromContext(ctx)
	if r == nil || r.nativeProtocol() != A6ProtocolMessages {
		return nil, ErrNoAvailableAccounts
	}
	selection, _, err := s.selectA6Account(ctx, r, groupID, model, nil, PlatformAnthropic)
	return selection, err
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
