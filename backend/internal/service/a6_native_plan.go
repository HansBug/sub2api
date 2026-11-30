package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"time"
)

var errA6Plan = errors.New("native dispatch policy unavailable")
var a6Revision = regexp.MustCompile("^[0-9a-f]{16}$")

type a6Binding struct {
	Supplier int64 `json:"supplier_id"`
	Channel  int64 `json:"channel_id"`
	Listing  int64 `json:"listing_id"`
}
type a6Allocation struct {
	Share    *float64 `json:"share"`
	State    string   `json:"state"`
	Role     string   `json:"role"`
	Domain   string   `json:"domain"`
	Capacity float64  `json:"capacity_per_hour,omitempty"`
}
type a6CommittedMember struct {
	a6Binding
	a6Allocation
}
type a6Failure struct {
	Cap     float64            `json:"merchant_cap,omitempty"`
	Domain  string             `json:"domain"`
	Weights map[string]float64 `json:"weights"`
}
type a6Commit struct {
	Forecast        float64                      `json:"usable_forecast_per_hour,omitempty"`
	Continuity      bool                         `json:"continuity_first,omitempty"`
	ContinuityState string                       `json:"continuity_state,omitempty"`
	NormalCap       float64                      `json:"normal_merchant_cap,omitempty"`
	Group           int64                        `json:"group_id"`
	IDs             []int64                      `json:"account_ids"`
	Revision        string                       `json:"revision"`
	Observed        time.Time                    `json:"observed_at"`
	Expires         time.Time                    `json:"expires_at"`
	Feasible        bool                         `json:"feasible"`
	Cap             float64                      `json:"merchant_cap"`
	Members         map[string]a6CommittedMember `json:"members"`
	Failovers       map[string]a6Failure         `json:"failovers"`
	Down            []int64                      `json:"down,omitempty"`
}
type a6NativeMember struct {
	accountID int64
	owner     string
	a6CommittedMember
}
type a6Plan struct {
	revision string
	expires  time.Time
	allowed  map[string]bool
	weights  map[string]float64
	members  map[string]a6NativeMember
	accounts map[int64]a6NativeMember
}

func a6Decode(raw, dst any) bool {
	if raw == nil {
		return false
	}
	data, err := json.Marshal(raw)
	return err == nil && json.Unmarshal(data, dst) == nil
}
func (r *a6AccountRoute) readCommit(ctx context.Context, s *OpenAIGatewayService) (*Channel, a6Commit, error) {
	var commit a6Commit
	if s.channelService == nil || s.channelService.repo == nil {
		return nil, commit, errA6Plan
	}
	ch, err := s.channelService.GetByID(ctx, r.policyChannelID)
	if err != nil || ch == nil || ch.ID != r.policyChannelID || ch.Status != StatusActive || len(ch.GroupIDs) != 1 || ch.GroupIDs[0] != r.groupID ||
		ch.RestrictModels || len(ch.ModelMapping[PlatformOpenAI]) != 0 || ch.BillingModelSource != BillingModelSourceUpstream {
		return nil, commit, errA6Plan
	}
	var config struct {
		Version int                 `json:"version"`
		Models  map[string]a6Commit `json:"models"`
	}
	if !a6Decode(ch.FeaturesConfig["a6_dispatch"], &config) || config.Version != 1 || len(config.Models) != 1 {
		return nil, commit, errA6Plan
	}
	commit = config.Models[r.model]
	now := time.Now()
	if !commit.Feasible || commit.Group != r.groupID || !a6Revision.MatchString(commit.Revision) || commit.Observed.IsZero() || commit.Observed.After(now) || !commit.Expires.After(commit.Observed) || (!commit.Continuity && !commit.Expires.After(now)) ||
		len(commit.IDs) == 0 || len(commit.Members) != len(commit.IDs) || commit.Cap <= 0 || commit.Cap > 1 {
		return nil, commit, errA6Plan
	}
	return ch, commit, nil
}

// Read all real members, including disabled accounts so a disabled merchant can trigger its N−1 plan.
// Re-reading the Channel commit detects publication overlapping this snapshot. Account rows are staged before commit.
func (s *OpenAIGatewayService) a6EffectivePlan(ctx context.Context, r *a6AccountRoute) (*a6Plan, error) {
	if s.accountRepo == nil {
		return nil, errA6Plan
	}
	for retry := 0; retry < 3; retry++ {
		ch, commit, err := r.readCommit(ctx, s)
		if err != nil {
			return nil, errA6Plan
		}
		rows, err := s.accountRepo.ListAllWithFilters(ctx, "", "", "", "", r.groupID, "")
		if err != nil {
			return nil, errA6Plan
		}
		plan, planErr := s.a6CompilePlan(ctx, r, commit, rows, time.Now())
		after, next, err := r.readCommit(ctx, s)
		if err != nil {
			return nil, errA6Plan
		}
		if !ch.UpdatedAt.Equal(after.UpdatedAt) || !reflect.DeepEqual(commit, next) {
			continue
		}
		return plan, planErr
	}
	return nil, errA6Plan
}

type a6Dispatch struct {
	a6Allocation
	Revision string `json:"revision"`
	Model    string `json:"model"`
}

func a6DispatchRow(raw any, model string) (a6Dispatch, bool) {
	var d a6Dispatch
	if !a6Decode(raw, &d) || d.Model != model || d.Domain == "" || d.Share == nil || *d.Share < 0 || *d.Share > 1 ||
		(d.Role != "standby" && d.Role != "primary") || (d.Role == "primary") != (*d.Share > 0) {
		return d, false
	}
	return d, true
}
func (d a6Dispatch) validPending() bool {
	switch d.State {
	case "managed_pending":
		return d.Revision == "" && *d.Share == 0
	case "selected":
		return a6Revision.MatchString(d.Revision)
	case "excluded", "halted", "draining":
		return a6Revision.MatchString(d.Revision) && *d.Share == 0
	}
	return false
}

func a6MatchesAllocation(a *Account, model, revision string, allocation a6Allocation) bool {
	current, ok := a6DispatchRow(a.Extra["a6_dispatch"], model)
	if !ok {
		return false
	}
	if current.Revision == revision {
		return reflect.DeepEqual(current.a6Allocation, allocation)
	}
	previous, ok := a6DispatchRow(a.Extra["a6_dispatch_previous"], model)
	return ok && previous.Revision == revision && reflect.DeepEqual(previous.a6Allocation, allocation)
}

func a6ManagedHealth(raw any, model string, b a6Binding, now time.Time) (bool, error) {
	if raw == nil {
		return false, nil
	}
	var h struct {
		a6Binding
		Version int       `json:"version"`
		Model   string    `json:"model"`
		Until   time.Time `json:"until"`
	}
	if !a6Decode(raw, &h) || h.Until.IsZero() {
		return false, errA6Plan
	}
	if !h.Until.After(now) {
		return false, nil
	}
	if h.Version != 1 || h.Model != model || h.a6Binding != b {
		return false, errA6Plan
	}
	return true, nil
}

func (s *OpenAIGatewayService) a6CompilePlan(ctx context.Context, r *a6AccountRoute, c a6Commit, rows []Account, now time.Time) (*a6Plan, error) {
	if c.Continuity {
		return s.a6CompileContinuity(ctx, r, c, rows, now)
	}
	if len(rows) < len(c.IDs) || len(c.Members) != len(c.IDs) {
		return nil, errA6Plan
	}
	ids := make(map[int64]bool, len(c.IDs))
	for _, id := range c.IDs {
		if id < 1 || ids[id] {
			return nil, errA6Plan
		}
		ids[id] = true
	}
	p := &a6Plan{revision: c.Revision, expires: c.Expires, allowed: map[string]bool{}, weights: map[string]float64{}, members: map[string]a6NativeMember{}, accounts: map[int64]a6NativeMember{}}
	domains := map[string]string{}
	down := map[string]bool{}
	baseline := map[string]float64{}
	seenSuppliers := map[int64]bool{}
	for i := range rows {
		a := &rows[i]
		pool, validBinding := r.a6AccountBinding(a)
		if !validBinding {
			return nil, errA6Plan
		}
		m, ok := c.Members[strconv.FormatInt(a.ID, 10)]
		if !ok {
			d, valid := a6DispatchRow(a.Extra["a6_dispatch"], r.model)
			if ids[a.ID] || a.Extra["a6_dispatch_pending"] != true || !valid || !d.validPending() {
				return nil, errA6Plan
			}
			continue
		}
		if !ids[a.ID] || seenSuppliers[pool.Supplier] || pool != m.a6Binding || !a6MatchesAllocation(a, r.model, c.Revision, m.a6Allocation) {
			return nil, errA6Plan
		}
		seenSuppliers[pool.Supplier] = true
		delete(ids, a.ID)
		if m.State == "excluded" && *m.Share == 0 {
			continue
		}
		if m.State != "selected" {
			return nil, errA6Plan
		}
		supplier := strconv.FormatInt(m.Supplier, 10)
		owner := fmt.Sprintf("%d/%d/%d/%d", a.ID, m.Supplier, m.Channel, m.Listing)
		member := a6NativeMember{accountID: a.ID, owner: owner, a6CommittedMember: m}
		p.members[owner] = member
		p.accounts[a.ID] = member
		baseline[supplier] = *m.Share
		domains[supplier] = m.Domain
		marked, err := a6ManagedHealth(a.Extra["a6_dispatch_health"], r.model, m.a6Binding, now)
		if err != nil {
			return nil, err
		}
		if marked || !s.a6Eligible(ctx, r, a) {
			down[m.Domain] = true
		}
	}
	if len(ids) != 0 || !a6ValidVector(baseline, domains, "", c.Cap) {
		return nil, errA6Plan
	}
	for _, sid := range c.Down {
		domain, ok := domains[strconv.FormatInt(sid, 10)]
		if !ok {
			return nil, errA6Plan
		}
		down[domain] = true
	}
	if len(down) > 1 {
		return nil, errA6Plan
	}
	cases := map[string]map[string]float64{}
	for sid, f := range c.Failovers {
		domain, valid := domains[sid]
		if !valid || f.Domain != domain || !a6ValidVector(f.Weights, domains, domain, c.Cap) {
			return nil, errA6Plan
		}
		if baseline[sid] == 0 {
			continue
		}
		if other, exists := cases[domain]; exists && !a6SameVector(f.Weights, other, domains) {
			return nil, errA6Plan
		}
		cases[domain] = f.Weights
	}
	for sid, w := range baseline {
		if _, ok := c.Failovers[sid]; w > 0 && !ok {
			return nil, errA6Plan
		}
	}
	effective := baseline
	for domain := range down {
		if vector, exists := cases[domain]; exists {
			effective = vector
		}
	}
	for owner, m := range p.members {
		if down[m.Domain] {
			continue
		}
		p.allowed[owner] = true
		if w := effective[strconv.FormatInt(m.Supplier, 10)]; w > 0 {
			p.weights[owner] = w
		}
	}
	if len(p.weights) == 0 {
		return nil, errA6Plan
	}
	return p, nil
}

func a6ValidVector(weights map[string]float64, domains map[string]string, failed string, cap float64) bool {
	sum := 0.0
	totals := map[string]float64{}
	for sid, value := range weights {
		domain, ok := domains[sid]
		if !ok || math.IsNaN(value) || value < 0 || value > 1 || (value > 0 && domain == failed) {
			return false
		}
		sum += value
		totals[domain] += value
	}
	if math.Abs(sum-1) > 1e-6 {
		return false
	}
	for _, total := range totals {
		if total/sum > cap+1e-8 {
			return false
		}
	}
	return true
}
func a6SameVector(a, b map[string]float64, domains map[string]string) bool {
	for sid := range domains {
		if a[sid] != b[sid] {
			return false
		}
	}
	return true
}
