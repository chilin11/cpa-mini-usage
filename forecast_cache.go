package main

import (
	"reflect"
	"time"
)

// Only one active-cycle estimate per account/window; never store credentials.
type SavedForecast struct {
	ResetAt       time.Time      `json:"reset_at"`
	Seconds       int64          `json:"seconds"`
	Estimate      WindowEstimate `json:"estimate"`
	PricingPolicy string         `json:"pricing_policy,omitempty"`
}

func forecastValue(v *float64) bool { return v != nil && finite(*v) && *v >= 0 }

// Caller holds e.mu. Cache is separate from live usage and official percentages.
func (e *Engine) resolveForecastLocked(q AccountQuota, period string, now time.Time) (*WindowEstimate, bool) {
	win := q.Five
	if period == "7d" {
		win = q.Week
	}
	return e.resolveScopedForecastLocked(q, "", period, win, now)
}

// Antigravity groups share one account but have separate quotas, usage scopes and caches.
func (e *Engine) resolveGroupForecastLocked(q AccountQuota, g QuotaGroup, period string, now time.Time) (*WindowEstimate, bool) {
	win := g.Five
	if period == "7d" {
		win = g.Week
	}
	return e.resolveScopedForecastLocked(q, g.Key, period, win, now)
}

func (e *Engine) resolveScopedForecastLocked(q AccountQuota, group, period string, win *QuotaWindow, now time.Time) (*WindowEstimate, bool) {
	duration := forecastDuration(period)
	observation, _ := time.Parse(time.RFC3339Nano, q.FetchedAt)
	var since *time.Time
	if group == "" {
		since = q.FiveForecastSince
		if period == "7d" {
			since = q.WeekForecastSince
		}
	}
	awaitingRefresh := group == "" && q.awaitingResetQuota(observation)
	out := e.windowSummaryScoped(q.AuthID, group, now, observation, win, duration, since, awaitingRefresh)
	if awaitingRefresh {
		return out, false // Never recreate or retain an estimate from a stale read.
	}
	if e.forecasts == nil {
		e.forecasts = make(map[string]SavedForecast)
	}
	key := e.forecastKey(q, group, period)
	saved, exists := e.forecasts[key]
	if win == nil {
		return out, false
	}
	reset, err := time.Parse(time.RFC3339Nano, win.ResetAt)
	seconds := int64(duration / time.Second)
	if win.Seconds > 0 {
		seconds = win.Seconds
	}
	active := err == nil && now.Before(reset) && seconds > 0 && seconds <= int64((35*24*time.Hour)/time.Second) && !reset.Add(-time.Duration(seconds)*time.Second).After(now)
	changed := false
	policy := ""
	if p := normalizeProvider(q.Provider); p == "codex" || p == "antigravity" {
		policy = "api-standard-v1"
	}
	if exists && (!active || !saved.ResetAt.Equal(reset) || saved.Seconds != seconds || saved.PricingPolicy != policy) {
		delete(e.forecasts, key)
		exists = false
		changed = true
	}
	if !active || out == nil || out.EstimatedBasis == "unused" {
		return out, changed
	}
	if out.EstimatedBasis == "quota" {
		out.EstimateUsedPercent = floatPtr(win.Used)
	}
	validTokens, validCost := forecastValue(out.EstimatedTotalTokens), forecastValue(out.EstimatedTotalCost)
	if (validTokens || validCost) && (out.EstimatedBasis == "quota" || out.EstimatedBasis == "previous") && !(exists && (out.EstimatedBasis == "previous" || (!validCost && forecastValue(saved.Estimate.EstimatedTotalCost)))) {
		fresh := WindowEstimate{EstimatedTotalTokens: out.EstimatedTotalTokens, EstimatedTotalCost: out.EstimatedTotalCost, EstimatedBasis: out.EstimatedBasis, EstimatedAt: out.EstimatedAt, EstimateObservedTokens: out.EstimateObservedTokens, EstimateObservedCost: out.EstimateObservedCost, EstimateUsedPercent: out.EstimateUsedPercent}
		candidate := SavedForecast{ResetAt: reset, Seconds: seconds, Estimate: fresh, PricingPolicy: policy}
		if !exists || !reflect.DeepEqual(saved, candidate) {
			e.forecasts[key] = candidate
			changed = true
		}
	} else if exists {
		prior := saved.Estimate
		if forecastValue(prior.EstimatedTotalTokens) {
			out.EstimatedTotalTokens = floatPtr(*prior.EstimatedTotalTokens)
		}
		if forecastValue(prior.EstimatedTotalCost) {
			out.EstimatedTotalCost = floatPtr(*prior.EstimatedTotalCost)
		}
		out.EstimatedBasis = prior.EstimatedBasis
		out.EstimatedAt = prior.EstimatedAt
		out.EstimateObservedTokens = prior.EstimateObservedTokens
		out.EstimateObservedCost = prior.EstimateObservedCost
		out.EstimateUsedPercent = prior.EstimateUsedPercent
		out.EstimateRetained = true
	}
	// A retained total is an estimate, but cannot be less than known usage.
	if forecastValue(out.EstimatedTotalTokens) && *out.EstimatedTotalTokens < float64(out.ObservedTokens) {
		out.EstimatedTotalTokens = floatPtr(float64(out.ObservedTokens))
	}
	if forecastValue(out.EstimatedTotalCost) && forecastValue(out.ObservedCost) && *out.EstimatedTotalCost < *out.ObservedCost {
		out.EstimatedTotalCost = floatPtr(*out.ObservedCost)
	}
	return out, changed
}

func (e *Engine) forecastKey(q AccountQuota, group, period string) string {
	key := q.Provider + "/" + e.canonicalAuth(q.AuthID) + "/"
	if group != "" {
		key += group + "/"
	}
	return key + period
}

func forecastDuration(period string) time.Duration {
	if period == "7d" {
		return 7 * 24 * time.Hour
	}
	return 5 * time.Hour
}

func (q AccountQuota) awaitingResetQuota(observation time.Time) bool {
	return q.LastResetCheckAt != nil && observation.Before(*q.LastResetCheckAt)
}

// A confirmed redemption is a forecast epoch boundary even when the provider
// does not move the official reset date. Unknown windows (including replays)
// are reconciled on read, not rebased on the strength of an acknowledgement.
func (e *Engine) markResetForecastsLocked(authID, provider string, at time.Time, five, week bool) {
	q, ok := e.quotas[authID]
	if !ok || q.Provider != provider {
		return
	}
	q.LastResetCheckAt = &at
	if five {
		q.FiveForecastSince = &at
		delete(e.forecasts, e.forecastKey(q, "", "5h"))
	}
	if week {
		q.WeekForecastSince = &at
		delete(e.forecasts, e.forecastKey(q, "", "7d"))
	}
	e.quotas[authID] = q
	e.persistQuotasLocked()
}

// A single Codex reset gives only a window count, and a Claude grant can refund
// weekly usage without naming the weekly window in its list of cleared limits.
func resetWindowChanged(prior, fresh *QuotaWindow, resetAt, observedAt time.Time, duration time.Duration, awaiting bool) bool {
	if prior == nil {
		return awaiting && fresh != nil
	}
	oldEnd, ok := parseWindowResetTime(prior.ResetAt)
	if prior.Seconds > 0 && prior.Seconds <= int64((35*24*time.Hour)/time.Second) {
		duration = time.Duration(prior.Seconds) * time.Second
	}
	if !ok || !oldEnd.After(observedAt) || resetAt.Before(oldEnd.Add(-duration)) {
		return false // The change must be inside the cycle where the card was spent.
	}
	if fresh == nil {
		return true // Some providers omit a freshly cleared window until first use.
	}
	newEnd, valid := parseWindowResetTime(fresh.ResetAt)
	// Relative timestamps can drift slightly between reads without a reset.
	return fresh.Used < prior.Used || (valid && (newEnd.Sub(oldEnd) > time.Minute || oldEnd.Sub(newEnd) > time.Minute))
}

func (e *Engine) carryResetForecastsLocked(prior AccountQuota, fresh *AccountQuota, observedAt time.Time) {
	if prior.Provider != fresh.Provider {
		return
	}
	fresh.LastResetCheckAt = prior.LastResetCheckAt
	fresh.FiveForecastSince, fresh.WeekForecastSince = prior.FiveForecastSince, prior.WeekForecastSince
	at := prior.LastResetCheckAt
	observation, _ := time.Parse(time.RFC3339Nano, prior.FetchedAt)
	awaiting := prior.awaitingResetQuota(observation)
	if !awaiting && prior.ManualResetRemaining != nil && fresh.ManualResetRemaining != nil && *fresh.ManualResetRemaining < *prior.ManualResetRemaining {
		// A decreased official balance can also reveal a card spent outside the
		// dashboard. Its time is unknown, so don't pair the new ratio with old events.
		at = &observedAt
	}
	if at == nil {
		return
	}
	if (fresh.FiveForecastSince == nil || fresh.FiveForecastSince.Before(*at)) && resetWindowChanged(prior.Five, fresh.Five, *at, observedAt, forecastDuration("5h"), awaiting) {
		fresh.FiveForecastSince = at
		delete(e.forecasts, e.forecastKey(*fresh, "", "5h"))
	}
	if (fresh.WeekForecastSince == nil || fresh.WeekForecastSince.Before(*at)) && resetWindowChanged(prior.Week, fresh.Week, *at, observedAt, forecastDuration("7d"), awaiting) {
		fresh.WeekForecastSince = at
		delete(e.forecasts, e.forecastKey(*fresh, "", "7d"))
	}
}

func (e *Engine) pruneForecastsLocked(now time.Time) bool {
	changed := false
	for key, saved := range e.forecasts {
		if !now.Before(saved.ResetAt) {
			delete(e.forecasts, key)
			changed = true
		}
	}
	return changed
}

func (e *Engine) rememberQuotaForecastsLocked(q AccountQuota, now time.Time) {
	if q.AuthID == "" {
		return
	}
	e.withUsageScanLocked(e.canonicalAuth(q.AuthID), func() {
		e.resolveForecastLocked(q, "5h", now)
		e.resolveForecastLocked(q, "7d", now)
		for _, g := range q.Groups {
			e.resolveGroupForecastLocked(q, g, "5h", now)
			e.resolveGroupForecastLocked(q, g, "7d", now)
		}
	})
}
