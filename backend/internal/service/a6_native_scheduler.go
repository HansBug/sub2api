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

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/tidwall/gjson"
)

const a6PinTTL = 30 * 24 * time.Hour

// Resolve all requested bindings and advance smooth weighted round-robin in the same Redis operation.
// A waiting or continuing session never consumes a second first-dispatch turn.
var a6PickScript = redis.NewScript(`
local allowed=cjson.decode(ARGV[1])
local weights=cjson.decode(ARGV[2])
local owner=ARGV[3]
local modes=ARGV[4]
local ttl=tonumber(ARGV[5])
local pins=string.len(modes)
for i=2,1+pins do
  local value=redis.call('GET',KEYS[i])
  local imported=redis.call('GET',KEYS[i+pins])
  if value and imported and value~=imported then return {'conflict',''} end
  value=value or imported
  if value then
    if owner~='' and owner~=value then return {'conflict',''} end
    owner=value
  elseif string.sub(modes,i-1,i-1)=='r' then return {'unknown',''} end
end
local kind='affinity'
-- Native continuation records are authoritative. A computed session or stock
-- account is only a routing preference and must still be eligible in this plan.
local softKey=KEYS[2+2*pins]
if owner=='' and softKey then
  local candidate=redis.call('GET',softKey)
  if candidate and allowed[candidate] then owner=candidate end
end
if owner=='' and allowed[ARGV[6]] then owner=ARGV[6] end
if owner~='' then
  if not allowed[owner] then return {'unavailable',''} end
else
  kind='new'
  local total=0
  local best=nil
  for _,entry in ipairs(weights) do
    local candidate=entry[1]
    local weight=tonumber(entry[2])
    local score=tonumber(redis.call('HGET',KEYS[1],candidate) or '0')+weight
    total=total+weight
    redis.call('HSET',KEYS[1],candidate,string.format('%.17g',score))
    if best==nil or score>best then owner=candidate; best=score end
  end
  if owner=='' then return {'unavailable',''} end
  redis.call('HSET',KEYS[1],owner,string.format('%.17g',best-total))
  redis.call('EXPIRE',KEYS[1],86400)
end
for i=2,1+pins do
  if string.sub(modes,i-1,i-1)~='p' then redis.call('SET',KEYS[i],owner,'EX',ttl) end
end
if softKey then redis.call('SET',softKey,owner,'EX',ARGV[7]) end
return {kind,owner}
`)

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
			ascii.WriteRune(ch)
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
	return fmt.Sprintf("a6:native:{%d-%d}:", r.groupID, r.policyChannelID)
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
		pin, e := r.cache.Get(ctx, key).Result()
		if e == nil {
			if pin == "" || pin == "!" {
				return "", 0, errA6Continuity
			}
			return pin, 0, nil
		}
		if !errors.Is(e, redis.Nil) {
			return "", 0, errA6Plan
		}
	}
	// Preserve responses bound by the preceding native release. Require both trusted identities.
	store := s.getOpenAIWSStateStore()
	uid, kid, found, e := store.GetHTTPResponseOwner(ctx, r.groupID, previous)
	if errors.Is(e, ErrStickySessionNotFound) || errors.Is(e, redis.Nil) {
		return "", 0, errA6Continuity
	}
	if e != nil {
		return "", 0, errA6Plan
	}
	if !found || uid != r.userID || kid != r.apiKeyID {
		return "", 0, errA6Continuity
	}
	aid, e := store.GetResponseAccount(ctx, r.groupID, previous)
	if errors.Is(e, ErrStickySessionNotFound) || errors.Is(e, redis.Nil) {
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
	var out a6AffinityKeys
	session := ""
	for _, key := range explicitOpenAIHeaderSessionNames {
		values := c.Request.Header.Values(key)
		if len(values) > 1 {
			return out, errA6Continuity
		}
		if len(values) == 1 && strings.TrimSpace(values[0]) != "" {
			session = strings.TrimSpace(values[0])
			break
		}
	}
	hasHeader := session != ""
	if !hasHeader {
		pv := gjson.GetBytes(body, "prompt_cache_key")
		if pv.Exists() && pv.Type != gjson.String {
			return out, errA6Continuity
		}
		session = strings.TrimSpace(pv.String())
	}
	if len(session) > 1024 {
		return out, errA6Continuity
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
	redisKeys := append([]string{state}, keys.keys...)
	redisKeys = append(redisKeys, keys.legacy...)
	if keys.softKey != "" {
		redisKeys = append(redisKeys, keys.softKey)
	}
	reply, err := a6PickScript.Run(ctx, r.cache, redisKeys, string(allowed), string(rawWeights), owner, keys.modes,
		int64(a6PinTTL/time.Second), preferred, int64(keys.softTTL/time.Second)).StringSlice()
	if err != nil || len(reply) != 2 {
		return a6NativeMember{}, "", errA6Plan
	}
	switch reply[0] {
	case "new", "affinity":
		member, ok := p.members[reply[1]]
		if ok && p.allowed[reply[1]] {
			return member, reply[0], nil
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
	keys.softTTL = s.openAIWSSessionStickyTTL()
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
	if keys.useStock {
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

var a6RememberScript = redis.NewScript(`
for _,key in ipairs(KEYS) do
  local old=redis.call('GET',key)
  if old and old~=ARGV[1] then redis.call('SET',key,'!','EX',ARGV[2])
  else redis.call('SET',key,ARGV[1],'EX',ARGV[2]) end
end
return 1
`)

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
		_ = a6RememberScript.Run(save, r.cache, keys, r.owner, int64(a6PinTTL/time.Second)).Err()
	}
}
