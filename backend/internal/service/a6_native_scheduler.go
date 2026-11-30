package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Wei-Shaw/sub2api/internal/pkg/a6cache"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const a6PinTTL = 30 * 24 * time.Hour

func a6Digest(parts ...string) string {
	buf, _ := json.Marshal(parts)
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:])
}

// The previous sidecar saved SHA-256 over compact, ASCII-escaped Python JSON arrays.
func a6LegacyDigest(parts ...string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(parts)
	var ascii strings.Builder
	for _, ch := range strings.TrimSuffix(buf.String(), "\n") {
		if ch < 127 {
			_, _ = ascii.WriteRune(ch)
		} else {
			for _, u := range utf16.Encode([]rune{ch}) {
				fmt.Fprintf(&ascii, "\\u%04x", u)
			}
		}
	}
	hash := sha256.Sum256([]byte(ascii.String()))
	return hex.EncodeToString(hash[:])
}
func (r *a6AccountRoute) legacyKey(kind, id string) string {
	if r.legacyScope == "" {
		return r.pinKey(kind, id)
	}
	return r.prefix() + "legacy:" + a6LegacyDigest(r.legacyScope, kind, id)
}
func (r *a6AccountRoute) prefix() string {
	prefix := fmt.Sprintf("a6:native:{%d-%d}:", r.groupID, r.policyChannelID)
	if r.nativeProtocol() != A6ProtocolResponses {
		prefix += r.nativeProtocol() + ":"
	}
	return prefix
}
func (r *a6AccountRoute) pinKey(kind, id string) string {
	return r.prefix() + "pin:" + a6Digest(strconv.FormatInt(r.userID, 10), strconv.FormatInt(r.apiKeyID, 10), r.model, kind, id)
}

func (s *OpenAIGatewayService) a6Prior(ctx context.Context, r *a6AccountRoute, previous string) (owner string, legacyID int64, err error) {
	if previous == "" {
		return "", 0, nil
	}
	if len(previous) > 1024 || r.cache == nil {
		return "", 0, errA6Continuity
	}
	for _, key := range []string{r.pinKey("response", previous), r.legacyKey("response", previous)} {
		pin, found, err := r.cache.LookupOwner(ctx, key)
		if err != nil {
			return "", 0, errA6Plan
		}
		if found {
			if pin == "" || pin == "!" {
				return "", 0, errA6Continuity
			}
			return pin, 0, nil
		}
	}
	// Preserve responses bound by the preceding native release. Require both trusted identities.
	store := s.getOpenAIWSStateStore()
	uid, kid, found, e := store.GetHTTPResponseOwner(ctx, r.groupID, previous)
	if errors.Is(e, ErrStickySessionNotFound) || a6cache.IsMissing(e) {
		return "", 0, errA6Continuity
	}
	if e != nil {
		return "", 0, errA6Plan
	}
	if !found || uid != r.userID || kid != r.apiKeyID {
		return "", 0, errA6Continuity
	}
	aid, e := store.GetResponseAccount(ctx, r.groupID, previous)
	if errors.Is(e, ErrStickySessionNotFound) || a6cache.IsMissing(e) {
		return "", 0, errA6Continuity
	}
	if e != nil {
		return "", 0, errA6Plan
	}
	if aid <= 0 {
		return "", 0, errA6Continuity
	}
	return "", aid, nil
}

var errA6Continuity = errors.New("unknown or conflicting native continuation")

type a6AffinityKeys struct {
	legacy   []string
	keys     []string
	modes    string
	previous string
	softKey  string
	softTTL  time.Duration
	useStock bool
}

func a6Continuity(c *gin.Context, r *a6AccountRoute, body []byte, sessionHash string) (a6AffinityKeys, error) {
	switch r.nativeProtocol() {
	case A6ProtocolChatCompletions:
		return a6ChatContinuity(c, r, body, sessionHash)
	case A6ProtocolMessages:
		return a6MessagesContinuity(c, r, body)
	}
	var out a6AffinityKeys
	session, hasHeader, err := a6OpenAIExplicitSession(c, body)
	if err != nil {
		return out, err
	}
	prior := gjson.GetBytes(body, "previous_response_id")
	if prior.Exists() && (prior.Type != gjson.String || len(prior.String()) > 1024 || strings.TrimSpace(prior.String()) == "") {
		return out, errA6Continuity
	}
	out.previous = strings.TrimSpace(prior.String())
	cv := gjson.GetBytes(body, "conversation")
	if cv.Exists() {
		if cv.IsObject() {
			cv = cv.Get("id")
		}
		if cv.Type != gjson.String || len(cv.String()) > 1024 || strings.TrimSpace(cv.String()) == "" {
			return out, errA6Continuity
		}
		out.keys = append(out.keys, r.pinKey("conversation", strings.TrimSpace(cv.String())))
		out.legacy = append(out.legacy, r.legacyKey("conversation", strings.TrimSpace(cv.String())))
		out.modes += "r"
	}
	hasContinuation := len(out.keys) != 0 || out.previous != ""
	// Independent conversations can share a prompt cache key or first prompt.
	// Their response/conversation IDs prove ownership without linking those hints.
	if hasContinuation && !hasHeader {
		return out, nil
	}
	stateful := c.GetHeader("x-codex-turn-state") != "" || gjson.GetBytes(body, `input.#(type=="item_reference")`).Exists()
	requireSession := stateful && !hasContinuation
	if requireSession && session == "" {
		return out, errA6Continuity
	}
	out.useStock = sessionHash != "" && !hasContinuation && !requireSession
	if session != "" {
		out.keys = append(out.keys, r.pinKey("session", session))
		out.legacy = append(out.legacy, r.legacyKey("session", session))
		if requireSession {
			out.modes += "r"
		} else if out.useStock && preserveOpenAIGuardianParentBinding(c.Request.Context(), sessionHash) {
			// A review using its parent's own session ID may read the pin, but
			// a fallback account serving the review must not claim the parent.
			out.modes += "p"
		} else {
			out.modes += "s"
		}
	} else if out.useStock {
		out.softKey = r.pinKey("openai_session_hash", sessionHash)
	}
	return out, nil
}

func (p *a6Plan) pick(ctx context.Context, r *a6AccountRoute, keys a6AffinityKeys, owner, preferred string) (a6NativeMember, string, error) {
	order := make([]string, 0, len(p.weights))
	for key := range p.weights {
		order = append(order, key)
	}
	sort.Slice(order, func(i, j int) bool { return p.members[order[i]].Supplier < p.members[order[j]].Supplier })
	weights := make([][2]string, 0, len(order))
	for _, o := range order {
		weights = append(weights, [2]string{o, strconv.FormatFloat(p.weights[o], 'g', -1, 64)})
	}
	rawWeights, _ := json.Marshal(weights)
	allowed, _ := json.Marshal(p.allowed)
	state := r.prefix() + "scores:" + a6Digest(r.model, p.revision, string(rawWeights))
	kind, selected, err := r.cache.Pick(ctx, a6cache.PickRequest{
		ScoreKey: state, Pins: keys.keys, LegacyPins: keys.legacy, SoftKey: keys.softKey,
		AllowedJSON: string(allowed), WeightsJSON: string(rawWeights),
		Owner: owner, Modes: keys.modes, PinTTL: a6PinTTL, Preferred: preferred, SoftTTL: keys.softTTL,
	})
	if err != nil {
		return a6NativeMember{}, "", errA6Plan
	}
	switch kind {
	case "new", "affinity":
		member, ok := p.members[selected]
		if ok && p.allowed[selected] {
			return member, kind, nil
		}
	case "unknown", "conflict":
		return a6NativeMember{}, "", errA6Continuity
	}
	return a6NativeMember{}, "", errA6Plan
}

// Choose exactly once, after native authentication, billing eligibility and per-user slot admission.
func (s *OpenAIGatewayService) PrepareA6NativeRoute(ctx context.Context, c *gin.Context, model string, body []byte, sessionHash string) (int, error) {
	route := a6RouteFromContext(ctx)
	if route == nil {
		return 0, nil
	}
	if route.cache == nil {
		return http.StatusServiceUnavailable, errA6Plan
	}
	if model != route.model {
		return http.StatusNotFound, errors.New("model is unavailable for this group")
	}
	keys, err := a6Continuity(c, route, body, sessionHash)
	if err != nil {
		return http.StatusConflict, errA6Continuity
	}
	if keys.softTTL <= 0 {
		keys.softTTL = s.openAIWSSessionStickyTTL()
	}
	owner, oldID, err := s.a6Prior(ctx, route, keys.previous)
	if errors.Is(err, errA6Continuity) {
		return http.StatusConflict, errA6Continuity
	}
	if err != nil {
		return http.StatusServiceUnavailable, errA6Plan
	}
	ctx = s.withOpenAIQuotaAutoPauseContext(ctx)
	ctx = s.withOpenAIGroupPrivacyRequirement(ctx, &route.groupID)
	p, err := s.a6EffectivePlan(ctx, route)
	if err != nil {
		return http.StatusServiceUnavailable, errA6Plan
	}
	if oldID > 0 {
		member, ok := p.accounts[oldID]
		if !ok {
			return http.StatusServiceUnavailable, errA6Plan
		}
		owner = member.owner
	}
	if keys.previous != "" {
		keys.keys = append(keys.keys, route.pinKey("response", keys.previous))
		keys.legacy = append(keys.legacy, route.legacyKey("response", keys.previous))
		keys.modes += "s"
	}
	var preferred string
	if keys.useStock && !route.registered && route.nativeProtocol() == A6ProtocolResponses {
		// The stock cache is group scoped. Resolve it through the ordinary hash
		// migration/Guardian path and offer only an account from the current plan.
		parentID := s.resolveOpenAIGuardianParentAccountID(ctx, &route.groupID)
		if m, ok := p.accounts[parentID]; ok && p.allowed[m.owner] {
			preferred = m.owner
		} else if !preserveOpenAIGuardianParentBinding(ctx, sessionHash) {
			if accountID, err := s.getStickySessionAccountID(ctx, &route.groupID, sessionHash); err == nil {
				preferred = p.accounts[accountID].owner
			}
		}
	}
	member, kind, err := p.pick(ctx, route, keys, owner, preferred)
	if errors.Is(err, errA6Continuity) {
		return http.StatusConflict, err
	}
	if err != nil {
		return http.StatusServiceUnavailable, errA6Plan
	}
	route.accountID, route.revision, route.kind, route.owner = member.accountID, p.revision, kind, member.owner
	route.expected = &member.a6CommittedMember
	c.Set("a6_native_model", route.model)
	c.Set("a6_native_protocol", route.nativeProtocol())
	c.Set("a6_native_supplier_id", member.Supplier)
	c.Set("a6_native_channel_id", member.Channel)
	c.Set("a6_native_listing_id", member.Listing)
	c.Set("a6_native_account_id", member.accountID)
	c.Set("a6_native_group_id", route.groupID)
	c.Set("a6_native_policy_channel_id", route.policyChannelID)
	c.Set("a6_native_policy_revision", p.revision)
	c.Set("a6_native_route_kind", kind)
	return 0, nil
}

// Capture only supplier-issued conversation identifiers from successful response envelopes.
func observeA6Conversation(ctx context.Context, body []byte) {
	r := a6RouteFromContext(ctx)
	if r == nil || r.cache == nil || r.conversation != "" {
		return
	}
	for _, path := range []string{"response.conversation", "conversation"} {
		v := gjson.GetBytes(body, path)
		if v.IsObject() {
			v = v.Get("id")
		}
		if v.Type == gjson.String && len(v.String()) <= 1024 && strings.TrimSpace(v.String()) != "" {
			r.conversation = strings.TrimSpace(v.String())
			return
		}
	}
}

func rememberA6Response(ctx context.Context, responseID string) {
	r := a6RouteFromContext(ctx)
	if r == nil || r.cache == nil || r.owner == "" {
		return
	}
	keys := []string{}
	if responseID != "" && len(responseID) <= 1024 {
		keys = append(keys, r.pinKey("response", responseID))
	}
	if r.conversation != "" {
		keys = append(keys, r.pinKey("conversation", r.conversation))
	}
	if len(keys) > 0 {
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = r.cache.RememberOwner(save, keys, r.owner, a6PinTTL)
	}
}
