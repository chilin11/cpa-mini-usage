package main

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type quotaReserve struct {
	// A restart must revalidate the balance before routing, even with history disabled.
	freshUntil time.Time
	recheckAt  time.Time // Usage may advance the next read, never the routing cutoff.
	retryAt    time.Time
	signalAt   time.Time
	Provider   string `json:"provider"`
	Five       int    `json:"five_hour"`
	Week       int    `json:"seven_day"`
	FiveHold   string `json:"five_hold,omitempty"`
	WeekHold   string `json:"week_hold,omitempty"`
}

type reserveRules map[string]quotaReserve

func (r *quotaReserve) held() bool { return r != nil && (r.FiveHold != "" || r.WeekHold != "") }
func (r quotaReserve) awaitingVerification() bool {
	return r.FiveHold == "pending" || r.WeekHold == "pending"
}

func (r quotaReserve) valid() bool {
	return (r.Provider == "codex" || r.Provider == "claude") && r.Five >= 0 && r.Five < 100 && r.Week >= 0 && r.Week < 100
}

// A clock crossing alone cannot release a hold. Chat may already have used
// some of the new cycle before the next successful provider sample.
func reserveHold(limit int, hold string, w *QuotaWindow, at time.Time) string {
	if limit == 0 {
		return ""
	}
	if w == nil {
		if hold == "" {
			return "pending"
		}
		return hold
	}
	reset, known := parseWindowResetTime(w.ResetAt)
	if known && !reset.After(at) {
		if hold == "" {
			return "pending"
		}
		return hold
	}
	if w.Used >= float64(100-limit) {
		if known {
			return w.ResetAt
		}
		return "unknown"
	}
	if hold == "pending" || w.Used == 0 {
		return ""
	}
	if old, ok := parseWindowResetTime(hold); ok && !at.Before(old) && known {
		return ""
	}
	return hold
}

func (r quotaReserve) observe(q AccountQuota) quotaReserve {
	at, ok := parseWindowResetTime(q.FetchedAt)
	r.freshUntil = at.Add(providerQuotaInterval(r.Provider) + 2*time.Minute)
	r.recheckAt = r.freshUntil
	r.retryAt = time.Time{}
	if !ok || q.Error != "" || q.awaitingResetQuota(at) {
		q.Five, q.Week = nil, nil
	}
	r.FiveHold = reserveHold(r.Five, r.FiveHold, q.Five, at)
	r.WeekHold = reserveHold(r.Week, r.WeekHold, q.Week, at)
	return r
}

func (e *Engine) loadReserves() {
	body, err := os.ReadFile(filepath.Join(e.dir, "reserves.json"))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var rules reserveRules
	if err != nil || json.Unmarshal(body, &rules) != nil || rules == nil {
		e.blockStorageWrites("Quota reserves could not be read")
		return
	}
	for id, r := range rules {
		if strings.TrimSpace(id) == "" || !r.valid() || r.Five+r.Week == 0 {
			e.blockStorageWrites("Invalid quota reserve")
			return
		}
	}
	e.reserves.Store(&rules)
}

func (r quotaReserve) effective(now time.Time) quotaReserve {
	if !now.Before(r.freshUntil) {
		if r.Five > 0 && r.FiveHold == "" {
			r.FiveHold = "pending"
		}
		if r.Week > 0 && r.WeekHold == "" {
			r.WeekHold = "pending"
		}
	}
	return r
}

func (e *Engine) reserveFor(id, provider string) *quotaReserve {
	if r := e.reserveRule(id, provider); r != nil {
		current := r.effective(time.Now())
		return &current
	}
	return nil
}

func (e *Engine) reserveRule(id, provider string) *quotaReserve {
	if rules := e.reserves.Load(); rules != nil {
		if r, ok := (*rules)[id]; ok && r.Provider == provider {
			return &r
		}
	}
	return nil
}

// Writers hold e.mu. Publish immutable maps so scheduler.pick never waits on
// history scans, provider I/O or fsync.
func (e *Engine) saveReserveLocked(id string, r quotaReserve, automatic bool) bool {
	rules := reserveRules{}
	if current := e.reserves.Load(); current != nil {
		rules = maps.Clone(*current)
	}
	old := rules[id]
	if r.Five+r.Week == 0 {
		delete(rules, id)
	} else {
		rules[id] = r
	}
	if automatic {
		e.reserves.Store(&rules)
		if old.FiveHold == r.FiveHold && old.WeekHold == r.WeekHold {
			return true
		}
	}
	if e.storageReadFailed {
		return false
	}
	body, err := json.Marshal(rules)
	if err != nil || writeAtomic(filepath.Join(e.dir, "reserves.json"), body) != nil {
		e.storageError = "Quota reserves could not be saved"
		return false
	}
	if !automatic {
		e.reserves.Store(&rules)
	}
	return true
}

func (e *Engine) observeReserveLocked(q AccountQuota) {
	// A failed read neither invalidates a usable sample nor renews its lifetime.
	if r := e.reserveRule(q.AuthID, q.Provider); r != nil {
		if q.Error != "" {
			r.retryAt = time.Now().Add(reserveMinInterval(q.Provider))
			e.saveReserveLocked(q.AuthID, *r, true)
			return
		}
		if next := r.observe(q); next != *r {
			e.saveReserveLocked(q.AuthID, next, true)
		}
	}
}

func handleReserve(req managementRequest) map[string]any {
	input, ok := decodeBody[struct {
		AuthID   string `json:"auth_id"`
		Provider string `json:"provider"`
		Five     *int   `json:"five_hour"`
		Week     *int   `json:"seven_day"`
	}](req.Body, smallBodyLimit, false)
	if !ok || input.Five == nil || input.Week == nil || strings.TrimSpace(input.AuthID) == "" || len(input.AuthID) > 1024 {
		return staticError(400, "invalid_reserve")
	}
	return tracker.setReserve(input.AuthID, quotaReserve{Provider: input.Provider, Five: *input.Five, Week: *input.Week})
}

func (e *Engine) setReserve(id string, r quotaReserve) map[string]any {
	if !r.valid() {
		return staticError(400, "invalid_reserve")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.quotas[id]
	if !ok || q.Provider != r.Provider {
		return staticError(404, "account_not_found")
	}
	r = r.observe(q)
	if old := e.reserveRule(id, r.Provider); old != nil {
		r.signalAt = old.signalAt
		r.freshUntil = old.freshUntil
		r.recheckAt = old.recheckAt
		r.retryAt = old.retryAt
		if old.Five == r.Five {
			r.FiveHold = old.FiveHold
		}
		if old.Week == r.Week {
			r.WeekHold = old.WeekHold
		}
	}
	if !e.saveReserveLocked(id, r, false) {
		return staticError(500, "storage_write_failed")
	}
	return jsonResponse(200, map[string]any{"reserve": e.reserveFor(id, r.Provider)})
}

func (e *Engine) reservePick(body []byte) []byte {
	var result struct {
		Handled           bool
		ExcludeCandidates []string `json:",omitempty"`
	}
	rules := e.reserves.Load()
	if rules == nil || len(*rules) == 0 {
		return okEnvelope(result)
	}
	var req struct {
		Candidates []struct{ ID, Provider string }
		Options    struct {
			Metadata struct {
				Scope  string `json:"caller_scope"`
				Pinned string `json:"pinned_auth_id"`
			}
		}
	}
	if json.Unmarshal(body, &req) != nil {
		return errorEnvelope("bad_request", "invalid scheduler request")
	}
	meta := req.Options.Metadata
	wakeupID := ""
	if meta.Scope != "" && meta.Pinned != "" {
		if id, ok := wakeupScopes.Load(meta.Scope); ok && id == meta.Pinned {
			wakeupID = meta.Pinned
		}
	}
	now := time.Now()
	for _, c := range req.Candidates {
		if r, ok := (*rules)[c.ID]; ok && (r.held() || !now.Before(r.freshUntil)) && r.Provider == normalizeProvider(c.Provider) {
			if c.ID == wakeupID && !r.effective(now).awaitingVerification() {
				continue
			}
			result.ExcludeCandidates = append(result.ExcludeCandidates, c.ID)
		}
	}
	return okEnvelope(result)
}

// A usage callback can arrive late or out of order. It can tighten a rule,
// never reopen it or extend the lifetime of a successful quota read.
func (e *Engine) reserveUsageLocked(id, provider string, requested time.Time, raw any) {
	headers, _ := raw.(map[string]any)
	rule := e.reserveRule(id, provider)
	if rule == nil {
		return
	}
	q := e.quotas[id]
	now := time.Now().UTC()
	if requested.Before(now.Add(-providerQuotaInterval(provider))) {
		return
	}
	value := func(key string) string {
		for k, v := range headers {
			if strings.EqualFold(k, key) {
				if items, ok := v.([]any); ok && len(items) == 1 {
					v = items[0]
				}
				str, _ := v.(string)
				return strings.TrimSpace(str)
			}
		}
		return ""
	}
	next := *rule
	var delay time.Duration
	consider := func(limit int, used, scale float64) {
		if limit == 0 || used < float64(100-limit-15)/scale {
			return
		}
		interval := reserveMinInterval(provider)
		if provider == "codex" {
			interval = 3 * time.Minute
			if used >= float64(100-limit-5)/scale {
				interval = time.Minute
			}
		}
		if delay == 0 || interval < delay {
			delay = interval
		}
	}
	if q.Five != nil {
		consider(rule.Five, q.Five.Used, 1)
	}
	if q.Week != nil {
		consider(rule.Week, q.Week.Used, 1)
	}
	fiveSeen, weekSeen := rule.Five == 0, rule.Week == 0
	apply := func(week bool, used, reset string, scale float64) {
		limit, hold, window := next.Five, &next.FiveHold, q.Five
		if week {
			limit, hold, window = next.Week, &next.WeekHold, q.Week
		}
		if limit == 0 || (*hold != "" && *hold != "pending") {
			return
		}
		n, err := strconv.ParseFloat(used, 64)
		if err != nil || !(n >= 0 && n <= 100/scale) {
			return
		}
		var end time.Time
		if epoch, err := strconv.ParseInt(reset, 10, 64); err == nil && epoch > 0 && epoch < 253402300800 {
			end = time.Unix(epoch, 0).UTC()
			if !end.After(now) {
				return
			}
		}
		if week {
			weekSeen = true
		} else {
			fiveSeen = true
		}
		consider(limit, n, scale)
		if n < float64(100-limit)/scale {
			return
		}
		if !end.IsZero() {
			*hold = end.Format(time.RFC3339)
			return
		}
		*hold = "unknown"
		if window != nil {
			if end, ok := parseWindowResetTime(window.ResetAt); ok && end.After(now) {
				*hold = window.ResetAt
			}
		}
	}
	switch provider {
	case "claude":
		for _, key := range []string{"5h", "7d"} {
			prefix := "anthropic-ratelimit-unified-" + key + "-"
			apply(key == "7d", value(prefix+"utilization"), value(prefix+"reset"), 100)
		}
	case "codex":
		for _, key := range []string{"primary", "secondary"} {
			prefix := "x-codex-" + key + "-"
			minutes := value(prefix + "window-minutes")
			if minutes == "300" || minutes == "10080" {
				apply(minutes == "10080", value(prefix+"used-percent"), value(prefix+"reset-at"), 1)
			}
		}
	}
	if next.held() && (next.FiveHold != rule.FiveHold || next.WeekHold != rule.WeekHold) {
		next.signalAt = now
	}
	// Count from the last provider read, not the latest request: a busy account
	// must never push its own deadline further into the future.
	if delay == 0 && (!fiveSeen || !weekSeen) {
		delay = 5 * time.Minute
		if provider == "claude" {
			delay = 10 * time.Minute
		}
	}
	if !next.held() && delay > 0 {
		if at, ok := parseWindowResetTime(q.FetchedAt); ok {
			if deadline := at.Add(delay); deadline.Before(next.recheckAt) {
				next.recheckAt = deadline
			}
		}
	}
	if next != *rule {
		e.saveReserveLocked(id, next, true)
	}
}

func reserveMinInterval(provider string) time.Duration {
	if provider == "claude" {
		return 5 * time.Minute
	}
	return 2 * time.Minute
}

func (r quotaReserve) coolingDown(now time.Time, state AccountRefreshState) bool {
	if now.Before(r.retryAt) {
		return true
	}
	if state.Error != "" {
		last, ok := parseWindowResetTime(state.FinishedAt)
		return ok && now.Sub(last) < reserveMinInterval(r.Provider)
	}
	return false
}

func (e *Engine) reserveDueLocked(id string, now time.Time) bool {
	q, ok := e.quotas[id]
	if !ok || q.Disabled || now.Before(e.quotaBackoff[id].Until) {
		return false
	}
	r := e.reserveRule(id, q.Provider)
	return r != nil && !r.held() && !now.Before(r.recheckAt) && !r.coolingDown(now, e.accountRefresh[id])
}

func (e *Engine) checkReserveDeadlines(now time.Time, rpc func(string, any) (any, error), read func(AuthEntry) bool) {
	rules := e.reserves.Load()
	if rules == nil || len(*rules) == 0 || e.quiesced.Load() {
		return
	}
	e.mu.RLock()
	// Give the regular all-account batch first access to refreshMu.
	if e.quotaRefreshing || now.Sub(e.lastRefresh) >= quotaInterval {
		e.mu.RUnlock()
		return
	}
	slots := 4
	for _, state := range e.accountRefresh {
		if state.Refreshing {
			slots--
		}
	}
	var due []string
	for id := range *rules {
		if len(due) >= slots {
			break
		}
		state := e.accountRefresh[id]
		if !state.Refreshing && e.reserveDueLocked(id, now) {
			due = append(due, id)
		}
	}
	e.mu.RUnlock()
	for _, id := range due {
		e.beginAccountRefresh(id, rpc, func(entry AuthEntry) bool {
			e.mu.RLock()
			valid := !e.quiesced.Load() && !entry.Disabled && entry.Provider == e.quotas[id].Provider && e.reserveDueLocked(id, now)
			e.mu.RUnlock()
			if !valid {
				return true
			}
			return read(entry)
		})
	}
}
