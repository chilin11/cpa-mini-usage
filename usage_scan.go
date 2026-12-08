package main

import (
	"sort"
	"time"
)

// usageScan is a per-operation read index over e.events. It is built while
// e.mu is held exclusively (snapshot, per-account forecast refresh) and
// dropped before the lock is released, so it never outlives the events,
// aliases or prices it was derived from.
//
// Without it, every quota window re-scanned the entire event log up to three
// times and re-priced every event; with N accounts the snapshot was
// O(accounts × windows × events) under the write lock.
type usageScan struct {
	only    string           // When set, only this canonical auth is indexed.
	byAuth  map[string][]int // canonical auth -> event indices in log order
	sorted  map[string]bool  // per-auth list is non-decreasing by At
	costs   []float64
	priced  []uint8 // 0 = not yet computed, 1 = priced, 2 = no price
	groups  []string
	grouped []bool
}

func (e *Engine) newUsageScan(only string) *usageScan {
	s := &usageScan{only: only, byAuth: make(map[string][]int), sorted: make(map[string]bool)}
	for i := range e.events {
		auth := e.canonicalAuth(e.events[i].AuthID)
		if only != "" && auth != only {
			continue
		}
		list := s.byAuth[auth]
		if len(list) == 0 {
			s.sorted[auth] = true
		} else if e.events[i].At.Before(e.events[list[len(list)-1]].At) {
			s.sorted[auth] = false
		}
		s.byAuth[auth] = append(list, i)
	}
	s.costs = make([]float64, len(e.events))
	s.priced = make([]uint8, len(e.events))
	return s
}

// withUsageScanLocked runs fn with an index installed. Caller holds e.mu.
func (e *Engine) withUsageScanLocked(only string, fn func()) {
	if e.scan != nil {
		fn()
		return
	}
	e.scan = e.newUsageScan(only)
	defer func() { e.scan = nil }()
	fn()
}

func (s *usageScan) cost(e *Engine, i int) (float64, bool) {
	switch s.priced[i] {
	case 1:
		return s.costs[i], true
	case 2:
		return 0, false
	}
	cost, ok := e.eventCost(e.events[i])
	if ok {
		s.costs[i], s.priced[i] = cost, 1
	} else {
		s.priced[i] = 2
	}
	return cost, ok
}

func (s *usageScan) group(e *Engine, i int) string {
	if s.groups == nil {
		s.groups = make([]string, len(e.events))
		s.grouped = make([]bool, len(e.events))
	}
	if !s.grouped[i] {
		s.groups[i], s.grouped[i] = antigravityModelGroup(e.events[i].Model), true
	}
	return s.groups[i]
}

func (s *usageScan) covers(authID string) bool { return s.only == "" || s.only == authID }

// usageBetween mirrors Engine.usageBetween exactly, including summation order.
func (s *usageScan) usageBetween(e *Engine, authID, scope string, start, end, now time.Time) windowUsage {
	var usage windowUsage
	list := s.byAuth[authID]
	from := 0
	sorted := s.sorted[authID]
	if sorted {
		from = sort.Search(len(list), func(k int) bool { return !e.events[list[k]].At.Before(start) })
	}
	for _, i := range list[from:] {
		ev := &e.events[i]
		if !ev.At.Before(end) || ev.At.After(now) {
			if sorted {
				break // Every later event is at least as late.
			}
			continue
		}
		if ev.At.Before(start) {
			continue
		}
		if scope != "" && s.group(e, i) != scope {
			continue
		}
		usage.count++
		usage.tokens += ev.Total
		if usage.first.IsZero() || ev.At.Before(usage.first) {
			usage.first = ev.At
		}
		if ev.At.After(usage.last) {
			usage.last = ev.At
		}
		if cost, ok := s.cost(e, i); ok {
			usage.cost += cost
		} else {
			usage.missingPrice = true
		}
	}
	return usage
}
