package service

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"
)

func (r *a6AccountRoute) a6AccountBinding(a *Account) (a6Binding, bool) {
	var pool struct {
		a6Binding
		Version int    `json:"version"`
		Model   string `json:"model"`
	}
	ok := r.memberConfiguration(a) && a6Decode(a.Extra["a6_pool"], &pool) && pool.Version == 1 &&
		pool.Model == r.model && pool.Supplier > 0 && pool.Channel > 0 && pool.Listing > 0 &&
		a.Name == fmt.Sprintf("A6 S%d", pool.Supplier)
	return pool.a6Binding, ok
}

// The Channel contains the complete immutable account roster for this revision. Current account
// rows independently attest identity, committed allocation, actual health and group membership.
func (s *OpenAIGatewayService) a6CompileContinuity(ctx context.Context, r *a6AccountRoute, c a6Commit, rows []Account, now time.Time) (*a6Plan, error) {
	if len(c.IDs) == 0 || len(c.IDs) != len(c.Members) || c.Forecast <= 0 || c.NormalCap <= 0 || c.Cap+1e-8 < c.NormalCap || c.Cap > 1 ||
		(c.ContinuityState != "protected" && c.ContinuityState != "degraded") {
		return nil, errA6Plan
	}
	p := &a6Plan{revision: c.Revision, expires: c.Expires, allowed: map[string]bool{}, weights: map[string]float64{},
		members: map[string]a6NativeMember{}, accounts: map[int64]a6NativeMember{}}
	current := make(map[int64]*Account, len(rows))
	for i := range rows {
		id := rows[i].ID
		if _, duplicate := current[id]; duplicate {
			current[id] = nil
		} else {
			current[id] = &rows[i]
		}
	}
	held := make(map[int64]bool)
	for _, sid := range c.Down {
		held[sid] = true
	}
	domains := map[string]string{}
	baseline := map[string]float64{}
	available := map[string]a6NativeMember{}
	failedDomains := map[string]bool{}
	lostPrimary := false
	seenSuppliers := map[int64]bool{}
	for _, id := range c.IDs {
		m, ok := c.Members[strconv.FormatInt(id, 10)]
		if !ok || id <= 0 || m.Supplier <= 0 || m.Channel <= 0 || m.Listing <= 0 || seenSuppliers[m.Supplier] ||
			m.Domain == "" || m.Share == nil || *m.Share < 0 || *m.Share > 1 || (m.Role != "primary" && m.Role != "standby") ||
			(m.Role == "primary") != (*m.Share > 0) {
			return nil, errA6Plan
		}
		seenSuppliers[m.Supplier] = true
		sid := strconv.FormatInt(m.Supplier, 10)
		switch m.State {
		case "selected":
			if m.Capacity <= 0 || math.IsInf(m.Capacity, 0) || math.IsNaN(m.Capacity) {
				return nil, errA6Plan
			}
			domains[sid], baseline[sid] = m.Domain, *m.Share
		case "draining", "excluded":
			if *m.Share != 0 || m.Capacity != 0 {
				return nil, errA6Plan
			}
			if m.State == "excluded" {
				continue
			}
		default:
			return nil, errA6Plan
		}
		a := current[id]
		healthy := false
		if !held[m.Supplier] && a != nil {
			binding, bound := r.a6AccountBinding(a)
			if bound && binding == m.a6Binding && a6MatchesAllocation(a, r.model, c.Revision, m.a6Allocation) {
				marked, err := a6ManagedHealth(a.Extra["a6_dispatch_health"], r.model, binding, now)
				healthy = err == nil && !marked && s.a6Eligible(ctx, r, a)
			}
		}
		if !healthy {
			if m.State == "selected" {
				failedDomains[m.Domain] = true
				lostPrimary = lostPrimary || *m.Share > 0
			}
			continue
		}
		member := a6NativeMember{accountID: id, owner: fmt.Sprintf("%d/%d/%d/%d", id, m.Supplier, m.Channel, m.Listing), a6CommittedMember: m}
		p.members[member.owner], p.accounts[id], p.allowed[member.owner] = member, member, true
		if m.State == "selected" {
			available[sid] = member
		}
	}
	if !a6ValidVector(baseline, domains, "", c.Cap) || len(p.allowed) == 0 {
		return nil, errA6Plan
	}
	if !lostPrimary {
		for sid, member := range available {
			if w := baseline[sid]; w > 0 {
				p.weights[member.owner] = w
			}
		}
		return p, nil
	}
	if len(failedDomains) == 1 {
		for domain := range failedDomains {
			if weights := a6UsableContingency(c, domain, domains, available); weights != nil {
				for sid, w := range weights {
					if w > 0 {
						p.weights[available[sid].owner] = w
					}
				}
				return p, nil
			}
		}
	}
	p.a6DistributeSurvivingCapacity(c)
	// A healthy draining member can serve its own continuation even with no eligible first dispatch.
	return p, nil
}

// Redis keys include the complete effective vector. Traverse committed IDs in a fixed order
// so that identical snapshots always produce bit-identical weights and share one score key.
func (p *a6Plan) a6DistributeSurvivingCapacity(c a6Commit) {
	var primaries, reserve []a6NativeMember
	var capacity, reserveCapacity float64
	for _, id := range c.IDs {
		m, ok := p.accounts[id]
		if !ok || m.State != "selected" {
			continue
		}
		capacity += m.Capacity
		if *m.Share > 0 {
			primaries = append(primaries, m)
		} else {
			reserve = append(reserve, m)
			reserveCapacity += m.Capacity
		}
	}
	demand := math.Min(c.Forecast, capacity)
	if demand <= 0 {
		return
	}
	remaining := demand
	for len(primaries) > 0 {
		var shareSum float64
		for _, m := range primaries {
			shareSum += *m.Share
		}
		active := primaries[:0]
		var assigned float64
		for _, m := range primaries {
			if remaining*(*m.Share/shareSum) >= m.Capacity {
				p.weights[m.owner] = m.Capacity / demand
				assigned += m.Capacity
			} else {
				active = append(active, m)
			}
		}
		if len(active) == len(primaries) {
			for _, m := range active {
				p.weights[m.owner] = (remaining / demand) * (*m.Share / shareSum)
			}
			return
		}
		remaining = math.Max(0, remaining-assigned)
		primaries = active
	}
	if remaining > 0 {
		for _, m := range reserve {
			p.weights[m.owner] = (remaining / demand) * (m.Capacity / reserveCapacity)
		}
	}
}

func a6UsableContingency(c a6Commit, failed string, domains map[string]string, available map[string]a6NativeMember) map[string]float64 {
	var vector map[string]float64
	for sid, f := range c.Failovers {
		if domains[sid] != failed {
			continue
		}
		if f.Domain != failed || f.Cap <= 0 || f.Cap > 1 || !a6ValidVector(f.Weights, domains, failed, f.Cap) {
			return nil
		}
		for target, weight := range f.Weights {
			if _, ok := available[target]; weight > 0 && !ok {
				return nil
			}
		}
		if vector != nil && !a6SameVector(vector, f.Weights, domains) {
			return nil
		}
		vector = f.Weights
	}
	return vector
}
