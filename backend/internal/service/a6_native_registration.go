package service

import (
	"context"
	"regexp"
)

// The group marker is written before creating a channel or attaching accounts. A
// marked group therefore remains managed even during initial setup or an outage.
const (
	A6ProcurementGroupMarker  = "a6-procurement:v1"
	A6ProtocolResponses       = "responses"
	A6ProtocolChatCompletions = "chat_completions"
	A6ProtocolMessages        = "messages"
)

var a6ExactModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
var a6RetiredAlias = regexp.MustCompile(`(?i)^a6-s[0-9]+-`)

func IsA6CanonicalModel(model string) bool {
	return len(model) <= 79 && a6ExactModel.MatchString(model) && !a6RetiredAlias.MatchString(model)
}

// A6NativeModel preserves the original 128-byte allowance for a historical
// Responses group. New registrations share the controller's 79-byte alphabet.
func (g *Group) A6NativeModel() (string, bool) {
	if g == nil || !g.ModelAllowlist.Enabled || len(g.ModelAllowlist.Models) != 1 {
		return "", false
	}
	model := g.ModelAllowlist.Models[0]
	if g.Description == A6ProcurementGroupMarker {
		return model, IsA6CanonicalModel(model)
	}
	return model, a6ExactModel.MatchString(model) && !a6RetiredAlias.MatchString(model)
}

func A6ProtocolPath(protocol string) string {
	switch protocol {
	case A6ProtocolResponses:
		return "/v1/responses"
	case A6ProtocolChatCompletions:
		return "/v1/chat/completions"
	case A6ProtocolMessages:
		return "/v1/messages"
	}
	return ""
}

func (r *a6AccountRoute) nativeProtocol() string {
	if !r.registered && r.protocol == "" {
		return A6ProtocolResponses
	}
	return r.protocol
}

func (r *a6AccountRoute) platform() string {
	if r.nativeProtocol() == A6ProtocolMessages {
		return PlatformAnthropic
	}
	return PlatformOpenAI
}

// A6NativeRegistration describes the effective switch on the single channel
// owned exclusively by the API key's group. It is never taken from client input.
type A6NativeRegistration struct {
	ChannelID int64
	Protocol  string
	Enabled   bool
}

type a6ChannelConfig struct {
	Version  int                 `json:"version"`
	Protocol string              `json:"protocol,omitempty"`
	Models   map[string]a6Commit `json:"models"`
}

func (r *a6AccountRoute) channelCommit(ch *Channel) (a6Commit, error) {
	var cfg a6ChannelConfig
	if ch == nil || ch.ID != r.policyChannelID || ch.Status != StatusActive || len(ch.GroupIDs) != 1 || ch.GroupIDs[0] != r.groupID ||
		ch.RestrictModels || len(ch.ModelMapping[r.platform()]) != 0 || ch.BillingModelSource != BillingModelSourceUpstream ||
		!a6Decode(ch.FeaturesConfig["a6_dispatch"], &cfg) || cfg.Version != 1 || len(cfg.Models) != 1 {
		return a6Commit{}, errA6Plan
	}
	head, ok := cfg.Models[r.model]
	if !ok || head.Group != r.groupID {
		return a6Commit{}, errA6Plan
	}
	if r.registered || cfg.Protocol != "" || head.Protocol != "" {
		if cfg.Protocol != r.nativeProtocol() || head.Protocol != cfg.Protocol || head.Enabled == nil || A6ProtocolPath(cfg.Protocol) == "" {
			return a6Commit{}, errA6Plan
		}
	}
	return head, nil
}

// A6NativeRegistration reads the authoritative row, including an inactive or
// closed channel. A cache miss must never fall through to the stock scheduler.
// For model discovery it additionally checks for an eligible first assignment
// without taking a slot or advancing the Redis scheduler.
func (s *OpenAIGatewayService) A6NativeRegistration(ctx context.Context, group *Group, legacyChannelID int64, listing bool, prepareMessages func(context.Context, *Group) (context.Context, error)) (A6NativeRegistration, error) {
	var reg A6NativeRegistration
	model, valid := group.A6NativeModel()
	if s == nil || s.channelService == nil || s.channelService.repo == nil || !valid || group.ID <= 0 || !group.IsActive() {
		return reg, errA6Plan
	}
	r := &a6AccountRoute{groupID: group.ID, model: model, policyChannelID: legacyChannelID, registered: group.Description == A6ProcurementGroupMarker}
	if r.registered {
		if !group.IsExclusive || group.RequireOAuthOnly || group.FallbackGroupID != nil || group.FallbackGroupIDOnInvalidRequest != nil || group.DefaultMappedModel != "" || group.ModelRoutingEnabled || group.AllowMessagesDispatch {
			return reg, errA6Plan
		}
		id, err := s.channelService.repo.GetChannelIDByGroupID(ctx, group.ID)
		if err != nil {
			return reg, err
		}
		r.policyChannelID = id
	}
	if r.policyChannelID <= 0 {
		return reg, errA6Plan
	}
	ch, err := s.channelService.GetByID(ctx, r.policyChannelID)
	if err != nil {
		return reg, err
	}
	if r.registered {
		var identity struct {
			Protocol string `json:"protocol"`
		}
		if !a6Decode(ch.FeaturesConfig["a6_dispatch"], &identity) || A6ProtocolPath(identity.Protocol) == "" {
			return reg, errA6Plan
		}
		r.protocol = identity.Protocol
	}
	if group.Platform != r.platform() {
		return reg, errA6Plan
	}
	head, err := r.channelCommit(ch)
	if err != nil {
		return reg, err
	}
	reg.ChannelID, reg.Protocol = r.policyChannelID, r.nativeProtocol()
	if head.Enabled != nil && !*head.Enabled || !head.Feasible {
		return reg, nil
	}
	reg.Enabled = true
	if listing {
		ctx = context.WithValue(ctx, a6AccountRouteKey{}, r)
		if reg.Protocol == A6ProtocolMessages && prepareMessages != nil {
			ctx, err = prepareMessages(ctx, group)
			if err != nil {
				return A6NativeRegistration{}, err
			}
		}
		ctx = s.withOpenAIQuotaAutoPauseContext(ctx)
		ctx = s.withOpenAIGroupPrivacyRequirement(ctx, &r.groupID)
		plan, err := s.a6EffectivePlan(ctx, r)
		reg.Enabled = err == nil && len(plan.weights) > 0
	}
	return reg, nil
}
