package service

import (
	"context"
	"encoding/json"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// WithA6MessagesScheduling installs the same group and price gate used by the
// Anthropic scheduler. A managed request may only use its authenticated group.
func (s *GatewayService) WithA6MessagesScheduling(ctx context.Context, group *Group) (context.Context, error) {
	r := a6RouteFromContext(ctx)
	if r == nil || r.protocol != A6ProtocolMessages || group == nil || group.ID != r.groupID || group.Platform != PlatformAnthropic {
		return ctx, errA6Plan
	}
	if group.ClaudeCodeOnly && !IsClaudeCodeClient(ctx) {
		return ctx, ErrClaudeCodeOnly
	}
	ctx = s.withGroupContext(ctx, group)
	ctx = s.withGatewayProfitControlGate(ctx, &group.ID)
	return WithA6MessagesEligibility(ctx, s.A6MessagesEligibility), nil
}

// A6MessagesEligibility evaluates only native API-key accounts. OAuth-only
// RPM, window-cost and session caps do not apply to these accounts.
func (s *GatewayService) A6MessagesEligibility(ctx context.Context, a *Account, groupID *int64, model string) bool {
	if a == nil || groupID == nil || model == "" || !a.IsAnthropicAPIKeyPassthroughEnabled() {
		return false
	}
	if group := s.groupFromContext(ctx, *groupID); group != nil && group.RequirePrivacySet && !a.IsPrivacySet() {
		return false
	}
	return s.isAccountSchedulableForModelSelection(ctx, a, model) && s.isModelSupportedByAccountWithContext(ctx, a, model) &&
		s.isAccountSchedulableForQuota(a) && !s.isAccountBlockedBySchedulingThreshold(ctx, a) &&
		s.isGatewayAccountProfitEligible(ctx, a) && !s.checkChannelPricingRestriction(ctx, groupID, model) &&
		!s.isStickyAccountUpstreamRestricted(ctx, groupID, a, model)
}

func a6MessagesContinuity(c *gin.Context, r *a6AccountRoute, body []byte) (a6AffinityKeys, error) {
	var out a6AffinityKeys
	id, err := a6ExplicitSessionHeader(c, clientSessionIDHeaders)
	if err != nil {
		return out, err
	}
	if id == "" {
		id = extractClaudeCodeSessionIDFromPayload(body)
	}
	if len(id) > 1024 {
		return out, errA6Continuity
	}
	if id != "" {
		return r.explicitAffinity("messages_session", id), nil
	}

	root := parseRawJSONView(body)
	first := root.Get(`messages.#(role=="user").content`)
	if !first.Exists() || first.Type == gjson.Null {
		return out, nil
	}
	// The first turn stays in the transcript when assistant/tool turns are
	// appended. Clients move ephemeral cache breakpoints as that history grows.
	seed := a6Digest(a6MessagesPrefix(root.Get("system")), a6MessagesPrefix(root.Get("tools")), a6MessagesPrefix(first))
	out.softKey = r.pinKey("messages_content", seed)
	out.softTTL = stickySessionTTL
	return out, nil
}

// Strip only the mutable cache annotations from the content used for affinity.
// The request sent to Anthropic retains every cache_control block.
func a6MessagesPrefix(value gjson.Result) string {
	if !value.IsArray() {
		return string(canonicalAnthropicDigestJSON([]byte(value.Raw)))
	}
	var parts []json.RawMessage
	value.ForEach(func(_, block gjson.Result) bool {
		raw := block.Raw
		if block.Get("cache_control").Exists() {
			raw, _ = sjson.Delete(raw, "cache_control")
		}
		parts = append(parts, canonicalAnthropicDigestJSON([]byte(raw)))
		return true
	})
	raw, _ := json.Marshal(parts)
	return string(raw)
}
