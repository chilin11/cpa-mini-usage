package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestReserveRoutingAndRecovery(t *testing.T) {
	e := newEngine()
	e.dir = t.TempDir()
	e.persistence.Enabled = false
	prior := tracker
	tracker = e
	defer func() { tracker = prior }()
	now := time.Now().UTC()
	stamp := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339Nano) }
	q := AccountQuota{Provider: "claude", AuthID: "a", FetchedAt: stamp(0), Five: &QuotaWindow{Used: 87, ResetAt: stamp(time.Hour)}, Week: &QuotaWindow{Used: 69.99, ResetAt: stamp(48 * time.Hour)}}
	e.quotas["a"] = q
	set := func(body string, want int) {
		t.Helper()
		if status, _, response := managementCall(t, "POST", "/plugins/cpa-mini-usage/reserve", body); status != want {
			t.Fatalf("%d: %s", status, response)
		}
	}
	check := func(want bool) {
		t.Helper()
		var env struct {
			OK     bool
			Result struct {
				Handled           bool
				ExcludeCandidates []string
			}
		}
		raw := dispatch("scheduler.pick", []byte(`{"Candidates":[{"ID":"a","Provider":"claude"},{"ID":"b","Provider":"claude"},{"ID":"a","Provider":"codex"}]}`))
		if json.Unmarshal(raw, &env) != nil || !env.OK || env.Result.Handled {
			t.Fatalf("invalid response %s", raw)
		}
		ids := env.Result.ExcludeCandidates
		if want && (len(ids) != 1 || ids[0] != "a") || !want && len(ids) != 0 {
			t.Fatalf("want held=%v, got %s", want, raw)
		}
	}
	check(false)
	set(`{"auth_id":"a","provider":"claude","seven_day":30}`, 400)
	set(`{"auth_id":"a","provider":"claude","seven_day":100,"five_hour":0}`, 400)
	set(`{"auth_id":"a","provider":"claude","seven_day":30,"five_hour":0}`, 200)
	check(false)
	q.Week.Used = 70
	e.observeReserveLocked(q)
	check(true)
	e.recordQuotaError(AuthEntry{ID: "a", Provider: "claude"}, "unavailable")
	check(true)
	result := e.wakeupEntry(AuthEntry{ID: "a", Provider: "claude"}, defaultWakeupConfig(), "account", "", time.Now, wakeupSentRecord{}, nil, nil)
	if result.Status != "skipped" || result.Reason != "quota_reserved" {
		t.Fatal(result)
	}
	restart := newEngine()
	restart.dir = e.dir
	restart.loadPersistence()
	tracker = restart
	check(true)
	restart.quotas["a"] = q
	set(`{"auth_id":"a","provider":"claude","seven_day":30,"five_hour":15}`, 200)
	q.Week.Used = 55
	q.Five.Used = 0
	restart.observeReserveLocked(q)
	check(true)
	q.Week = nil
	restart.observeReserveLocked(q)
	check(true)
	q.FetchedAt = stamp(49 * time.Hour)
	q.Five.ResetAt = stamp(51 * time.Hour)
	q.Week = &QuotaWindow{Used: 3, ResetAt: stamp(216 * time.Hour)}
	restart.observeReserveLocked(q)
	check(false)
	q.Five.Used = 85
	restart.observeReserveLocked(q)
	check(true)
	q.Five.Used = 0
	restart.observeReserveLocked(q)
	check(false)
	restart.storageReadFailed = true
	set(`{"auth_id":"a","provider":"claude","seven_day":0,"five_hour":0}`, 500)
	if restart.reserveFor("a", "claude") == nil {
		t.Fatal("failed write removed rule")
	}
	restart.storageReadFailed = false
	set(`{"auth_id":"a","provider":"claude","seven_day":0,"five_hour":0}`, 200)
	check(false)
}

func TestReserveMissingWindowAndCodex(t *testing.T) {
	e := newEngine()
	e.dir = t.TempDir()
	q := AccountQuota{AuthID: "c", Provider: "codex", FetchedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	e.quotas["c"] = q
	e.setReserve("c", quotaReserve{Provider: "codex", Week: 30})
	if !e.reserveFor("c", "codex").held() {
		t.Fatal("missing quota must wait")
	}
	q.Week = &QuotaWindow{Used: 12}
	e.observeReserveLocked(q)
	if e.reserveFor("c", "codex").held() {
		t.Fatal("valid balance did not release pending")
	}
	q.Week.Used = 72
	e.observeReserveLocked(q)
	if !e.reserveFor("c", "codex").held() {
		t.Fatal("threshold without reset timestamp")
	}
	q.Week.Used = 0
	e.observeReserveLocked(q)
	if e.reserveFor("c", "codex").held() {
		t.Fatal("full recovery")
	}
}

func TestReserveOfficialRefresh(t *testing.T) {
	e := newEngine()
	e.dir = t.TempDir()
	entry := AuthEntry{ID: "a", Index: "i", Provider: "codex"}
	e.quotas[entry.ID] = AccountQuota{Provider: entry.Provider, AuthID: entry.ID}
	e.setReserve(entry.ID, quotaReserve{Provider: entry.Provider, Week: 30})
	rpc := func(string, any) (any, error) { return map[string]any{"access_token": "test"}, nil }
	for _, used := range []string{"69", "70", "60", "0"} {
		ok := e.refreshAccountQuotaWith(entry, rpc, func(string, http.Header) ([]byte, error) {
			return []byte(`{"rate_limit":{"secondary_window":{"used_percent":` + used + `,"limit_window_seconds":604800}},"rate_limit_reset_credits":{"available_count":0}}`), nil
		})
		if !ok {
			t.Fatalf("refresh: %s", e.quotas[entry.ID].Error)
		}
		view := e.snapshot().Quotas[0]
		if view.Disabled || view.Reserve == nil || view.Reserve.held() != (used == "70" || used == "60") {
			t.Fatalf("used=%s: %+v", used, view.Reserve)
		}
	}
}

func TestReserveUsageSignals(t *testing.T) {
	for _, tc := range []struct{ provider, headers string }{
		{"codex", `{"X-Codex-Primary-Window-Minutes":["10080"],"X-Codex-Primary-Used-Percent":["70"]}`},
		{"claude", `{"anthropic-ratelimit-unified-7d-utilization":["0.7"]}`},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			e := newEngine()
			e.dir = t.TempDir()
			e.persistence.Enabled = false
			e.aliases["i"] = "a"
			q := AccountQuota{AuthID: "a", Provider: tc.provider, Week: &QuotaWindow{Used: 0, ResetAt: time.Now().Add(time.Hour).Format(time.RFC3339)}, FetchedAt: time.Now().UTC().Format(time.RFC3339Nano)}
			e.quotas["a"] = q
			rule := quotaReserve{Provider: tc.provider, Week: 30}
			e.setReserve("a", rule)
			send := func(headers string) {
				e.capture([]byte(`{"AuthIndex":"i","Provider":"` + tc.provider + `","ResponseHeaders":` + headers + `}`))
			}
			send(`{"X-Codex-Primary-Window-Minutes":["300"],"X-Codex-Primary-Used-Percent":["97"],"Anthropic-Ratelimit-Unified-5h-Utilization":["0.95"],"Anthropic-Ratelimit-Unified-7d-Utilization":["NaN"]}`)
			if e.reserveFor("a", tc.provider).held() {
				t.Fatal("wrong window or invalid value triggered")
			}
			send(tc.headers)
			send(`{"X-Codex-Primary-Window-Minutes":["10080"],"X-Codex-Primary-Used-Percent":["0"],"Anthropic-Ratelimit-Unified-7d-Utilization":["0"]}`)
			e.setReserve("a", rule)
			if got := e.reserveFor("a", tc.provider); got.WeekHold != q.Week.ResetAt || got.FiveHold != "" {
				t.Fatalf("usage signal lost: %+v", got)
			}
		})
	}
}

func TestReserveFailsClosedOnlyForConfiguredAccounts(t *testing.T) {
	e := newEngine()
	e.dir = t.TempDir()
	e.persistence.Enabled = false
	now := time.Now().UTC()
	q := AccountQuota{Provider: "claude", AuthID: "a", Week: &QuotaWindow{Used: 1}, FetchedAt: now.Format(time.RFC3339Nano)}
	e.quotas["a"] = q
	e.setReserve("a", quotaReserve{Provider: "claude", Week: 30})
	check := func(engine *Engine, held bool) {
		t.Helper()
		raw := engine.reservePick([]byte(`{"Candidates":[{"Provider":"claude","ID":"a"},{"Provider":"claude","ID":"other"}]}`))
		var env struct {
			Result struct{ ExcludeCandidates []string }
		}
		if json.Unmarshal(raw, &env) != nil {
			t.Fatal(string(raw))
		}
		ids := env.Result.ExcludeCandidates
		if held && (len(ids) != 1 || ids[0] != "a") || !held && len(ids) != 0 {
			t.Fatalf("held=%t: %s", held, raw)
		}
	}
	check(e, false)
	restarted := newEngine()
	restarted.dir = e.dir
	restarted.loadPersistence()
	check(restarted, true)
	entry := AuthEntry{ID: "a", Provider: "claude"}
	restarted.quotas["a"] = q
	if restarted.shouldSkipBackgroundQuotaRefreshLocked(entry, now) {
		t.Fatal("must revalidate on restart")
	}
	restarted.observeReserveLocked(q)
	check(restarted, false)
	restarted.persistence.Enabled = false
	restarted.recordQuotaRateLimit(entry, time.Hour, now)
	check(restarted, true)
	if !restarted.shouldSkipBackgroundQuotaRefreshLocked(entry, now) {
		t.Fatal("must respect backoff")
	}
	restarted.observeReserveLocked(q)
	check(restarted, false)
	q.FetchedAt = now.Add(-33 * time.Minute).Format(time.RFC3339Nano)
	restarted.observeReserveLocked(q)
	check(restarted, true)
}

func TestReserveUsageDuringRead(t *testing.T) {
	e := newEngine()
	e.dir = t.TempDir()
	e.persistence.Enabled = false
	entry := AuthEntry{ID: "a", Index: "i", Provider: "codex"}
	e.quotas["a"] = AccountQuota{AuthID: "a", Provider: "codex", FetchedAt: time.Now().UTC().Format(time.RFC3339Nano), Week: &QuotaWindow{Used: 0}}
	e.setReserve("a", quotaReserve{Provider: "codex", Week: 30})
	rpc := func(string, any) (any, error) { return map[string]any{"access_token": "test"}, nil }
	if !e.refreshAccountQuotaWith(entry, rpc, func(string, http.Header) ([]byte, error) {
		e.capture([]byte(`{"AuthID":"a","Provider":"codex","ResponseHeaders":{"x-codex-secondary-window-minutes":["10080"],"x-codex-secondary-used-percent":["77"]}}`))
		return []byte(`{"rate_limit":{"secondary_window":{"used_percent":0,"limit_window_seconds":604800}},"rate_limit_reset_credits":{"available_count":0}}`), nil
	}) {
		t.Fatal("refresh failed")
	}
	if !e.reserveFor("a", "codex").held() {
		t.Fatal("older read lifted newer hold")
	}
	raw := e.reservePick([]byte(`{"Candidates":[{"Provider":"codex","ID":"a"}]}`))
	if string(raw) != `{"ok":true,"result":{"Handled":false,"ExcludeCandidates":["a"]}}` {
		t.Fatal(string(raw))
	}
}
