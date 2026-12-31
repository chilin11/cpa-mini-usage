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
	cfg := defaultWakeupConfig()
	cfg.Models["claude"] = "claude-custom-model"
	result := e.wakeupEntry(AuthEntry{ID: "a", Provider: "claude"}, cfg, "account", "", time.Now, wakeupSentRecord{}, nil, func(_ AuthEntry, model, _ string, _ func(string, any) (any, error)) (string, string) {
		check(true)
		return model, ""
	})
	if result.Status != "sent" {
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

func TestReserveOnlyAllowsPinnedWakeup(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, trigger := range []string{"account", "schedule"} {
			e := newEngine()
			e.dir = t.TempDir()
			entry := AuthEntry{ID: "a", Provider: provider}
			cfg := defaultWakeupConfig()
			cfg.Models[provider] = "custom-model"
			q := AccountQuota{AuthID: entry.ID, Provider: provider, FetchedAt: time.Now().UTC().Format(time.RFC3339Nano), Week: &QuotaWindow{Used: 80}}
			e.quotas[entry.ID] = q
			e.setReserve(entry.ID, quotaReserve{Provider: provider, Week: 30})
			check := func(scope, pinned string, blocked bool) {
				t.Helper()
				body, _ := json.Marshal(map[string]any{
					"Options":    map[string]any{"Metadata": map[string]string{"caller_scope": scope, "pinned_auth_id": pinned}},
					"Candidates": []map[string]string{{"ID": entry.ID, "Provider": provider}},
				})
				var env struct {
					OK     bool
					Result struct{ ExcludeCandidates []string }
				}
				raw := e.reservePick(body)
				if json.Unmarshal(raw, &env) != nil || !env.OK || (len(env.Result.ExcludeCandidates) != 0) != blocked {
					t.Fatalf("%s %s blocked=%t: %s", provider, trigger, blocked, raw)
				}
			}
			var scope string
			rpc := func(method string, arg any) (any, error) {
				req := arg.(map[string]any)
				if method != "host.model.execute" || req["auth_id"] != entry.ID {
					t.Fatal(method, req)
				}
				scope = req["caller_scope"].(string)
				check(scope, entry.ID, false)
				check(scope, "other", true)
				check("", entry.ID, true)
				check("unrelated", entry.ID, true)
				return map[string]any{"status_code": float64(200)}, nil
			}
			run := func() WakeupAccountResult {
				return e.wakeupEntry(entry, cfg, trigger, "slot", time.Now, wakeupSentRecord{}, rpc, executeWakeupModel)
			}
			if res := run(); res.Status != "sent" || scope == "" {
				t.Fatalf("%s %s: %+v", provider, trigger, res)
			}
			check(scope, entry.ID, true)
			q.Week = &QuotaWindow{Used: 100, ResetAt: time.Now().Add(time.Hour).Format(time.RFC3339)}
			e.quotas[entry.ID] = q
			if res := run(); res.Status != "exhausted" {
				t.Fatal(res)
			}
			e.setReserve(entry.ID, quotaReserve{Provider: provider, Five: 10, Week: 30})
			if res := run(); res.Reason != "quota_reserved" {
				t.Fatal(res)
			}
		}
	}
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
	check(restarted, false)
	r := restarted.reserveRule("a", "claude")
	expired := r.effective(now.Add(32 * time.Minute))
	if expired.WeekHold != "pending" {
		t.Fatal("backoff must not extend the last valid balance")
	}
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

func TestReserveActiveDeadlines(t *testing.T) {
	for _, tc := range []struct {
		provider string
		used     float64
		headers  string
		delay    time.Duration
	}{
		{"codex", 59, `null`, 5 * time.Minute},
		{"codex", 69.99, `null`, 3 * time.Minute},
		{"codex", 70, `null`, time.Minute},
		{"codex", 74.99, `null`, time.Minute},
		{"codex", 10, `{"X-Codex-Primary-Used-Percent":["70"],"X-Codex-Primary-Window-Minutes":["300"]}`, time.Minute},
		{"codex", 60, `null`, 3 * time.Minute},
		{"codex", 10, `{"X-Codex-Primary-Used-Percent":["61"],"X-Codex-Primary-Window-Minutes":["300"]}`, 3 * time.Minute},
		{"codex", 10, `{"X-Codex-Primary-Used-Percent":["12"],"X-Codex-Primary-Window-Minutes":["300"]}`, 17 * time.Minute},
		{"claude", 59, `{}`, 10 * time.Minute},
		{"claude", 60, `{}`, 5 * time.Minute},
		{"claude", 70, `{}`, 5 * time.Minute},
		{"claude", 10, `{"Anthropic-Ratelimit-Unified-5h-Utilization":["0.60"]}`, 5 * time.Minute},
	} {
		e := newEngine()
		e.dir = t.TempDir()
		e.persistence.Enabled = false
		at := time.Now().UTC()
		q := AccountQuota{AuthID: "a", Provider: tc.provider, Five: &QuotaWindow{Used: tc.used}, FetchedAt: at.Format(time.RFC3339Nano)}
		e.quotas["a"] = q
		e.aliases["idx"] = "a"
		e.setReserve("a", quotaReserve{Provider: tc.provider, Five: 25})
		if got := e.reserveFor("a", tc.provider).freshUntil.Sub(at); got != providerQuotaInterval(tc.provider)+2*time.Minute {
			t.Fatalf("idle deadline %s", got)
		}
		for i := 0; i < 3; i++ {
			e.capture([]byte(`{"AuthID":"","AuthIndex":"idx","Provider":"` + tc.provider + `","ResponseHeaders":` + tc.headers + `}`))
		}
		if got := e.reserveFor("a", tc.provider).recheckAt.Sub(at); got != tc.delay {
			t.Fatalf("%+v deadline %s", tc, got)
		}
		if got := e.reserveFor("a", tc.provider).freshUntil.Sub(at); got != providerQuotaInterval(tc.provider)+2*time.Minute {
			t.Fatalf("%+v changed routing cutoff to %s", tc, got)
		}
	}
}

func TestReserveRecheckKeepsRoutingUntilConfirmed(t *testing.T) {
	e := newEngine()
	e.dir = t.TempDir()
	e.persistence.Enabled = false
	now := time.Now().UTC()
	e.lastRefresh = now.Add(-3 * time.Minute)
	q := AccountQuota{AuthID: "a", Provider: "codex", Five: &QuotaWindow{Used: 64}, FetchedAt: e.lastRefresh.Format(time.RFC3339Nano)}
	e.quotas["a"] = q
	e.setReserve("a", quotaReserve{Provider: "codex", Five: 25})
	e.capture([]byte(`{"AuthID":"a","Provider":"codex"}`))
	if !e.reserveDueLocked("a", now) || e.reserveFor("a", "codex").held() {
		t.Fatal("recheck must be due without pausing wakeups")
	}
	e.quotaBackoff["a"] = quotaBackoffState{Until: now.Add(time.Hour)}
	e.checkReserveDeadlines(now, nil, nil)
	if e.accountRefresh["a"].Refreshing {
		t.Fatal("backoff ignored")
	}
	delete(e.quotaBackoff, "a")
	e.quiesce()
	e.checkReserveDeadlines(now, nil, nil)
	e.resume()
	if e.accountRefresh["a"].Refreshing {
		t.Fatal("quiesce ignored")
	}
	rpc := func(string, any) (any, error) {
		return map[string]any{"files": []any{map[string]any{"id": "a", "auth_index": "i", "provider": "codex"}}}, nil
	}
	started, release := make(chan struct{}), make(chan struct{})
	e.checkReserveDeadlines(now, rpc, func(entry AuthEntry) bool {
		close(started)
		<-release
		e.mu.Lock()
		defer e.mu.Unlock()
		q.Five = &QuotaWindow{Used: 82}
		q.FetchedAt = time.Now().UTC().Format(time.RFC3339Nano)
		e.quotas[entry.ID] = q
		e.observeReserveLocked(q)
		return true
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no targeted check")
	}
	e.checkReserveDeadlines(now, rpc, func(AuthEntry) bool { t.Error("duplicate read"); return false })
	raw := e.reservePick([]byte(`{"Candidates":[{"ID":"a","Provider":"codex"}]}`))
	close(release)
	if string(raw) != `{"ok":true,"result":{"Handled":false}}` {
		t.Fatal(string(raw))
	}
	if state := waitAccountRefresh(t, e, "a"); state.Error != "" {
		t.Fatal(state.Error)
	}
	if got := e.reserveFor("a", "codex").FiveHold; got != "unknown" {
		t.Fatalf("expected confirmed hold at 18%%, got %q", got)
	}
	raw = e.reservePick([]byte(`{"Candidates":[{"ID":"a","Provider":"codex"}]}`))
	if string(raw) != `{"ok":true,"result":{"Handled":false,"ExcludeCandidates":["a"]}}` {
		t.Fatal(string(raw))
	}
}

func TestReserveClosestWindowWins(t *testing.T) {
	e := newEngine()
	e.dir = t.TempDir()
	e.persistence.Enabled = false
	at := time.Now().UTC()
	e.quotas["a"] = AccountQuota{AuthID: "a", Provider: "codex", FetchedAt: at.Format(time.RFC3339Nano), Five: &QuotaWindow{Used: 60}, Week: &QuotaWindow{Used: 65}}
	e.setReserve("a", quotaReserve{Provider: "codex", Five: 25, Week: 30})
	e.capture([]byte(`{"AuthID":"a","Provider":"codex"}`))
	r := e.reserveRule("a", "codex")
	deadline := at.Add(time.Minute)
	due := r.effective(deadline)
	if e.reserveDueLocked("a", deadline.Add(-time.Nanosecond)) || !e.reserveDueLocked("a", deadline) || due.held() {
		t.Fatalf("weekly 5-point gap should win over five-hour 15-point gap: %+v", r)
	}
}

func TestReserveBackgroundReadSpacing(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		e := newEngine()
		e.dir = t.TempDir()
		e.persistence.Enabled = false
		entry := AuthEntry{ID: "a", Provider: provider}
		at := time.Now().UTC().Add(-reserveMinInterval(provider))
		e.quotas["a"] = AccountQuota{AuthID: "a", Provider: provider, FetchedAt: at.Format(time.RFC3339Nano), Five: &QuotaWindow{Used: 74}}
		e.setReserve("a", quotaReserve{Provider: provider, Five: 25})
		e.reserveUsageLocked("a", provider, time.Now(), nil)
		check := func(now time.Time, due bool) {
			t.Helper()
			if e.reserveDueLocked("a", now) != due || e.shouldSkipBackgroundQuotaRefreshLocked(entry, now) == due {
				t.Fatalf("%s: batch and targeted refresh should both be due=%v", provider, due)
			}
		}
		interval := time.Minute
		if provider == "claude" {
			interval = 5 * time.Minute
		}
		check(at.Add(interval-time.Nanosecond), false)
		check(at.Add(interval), true)
		e.recordQuotaError(entry, "temporary failure")
		e.reserveUsageLocked("a", provider, time.Now(), nil)
		check(time.Now().Add(time.Minute), false)
		check(time.Now().Add(reserveMinInterval(provider)), true)
		if e.reserveFor("a", provider).held() {
			t.Fatal("retry cooldown must not pause routing")
		}
	}
}
