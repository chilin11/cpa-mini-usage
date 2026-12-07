package main

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestConsumeResetRefreshesWeeklyForecast(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("reset_date_moved_%t", moved), func(t *testing.T) {
			e, _, five := forecastFixture()
			e.dir = t.TempDir()
			now := time.Now().UTC()
			five.ResetAt = now.Add(time.Hour).Format(time.RFC3339Nano)
			oldEnd := now.Add(24 * time.Hour).Format(time.RFC3339Nano)
			count := int64(3)
			e.quotas["a"] = AccountQuota{AuthID: "a", Provider: "codex", FetchedAt: now.Format(time.RFC3339Nano), Five: five,
				Week: &QuotaWindow{Used: 75, ResetAt: oldEnd}, ManualResetRemaining: &count}
			e.events = []Event{
				forecastEvent(now.Add(-8*24*time.Hour), 90_000_000, 90_000_000), // Previous-cycle history.
				forecastEvent(now.Add(-time.Hour), 60_000_000, 60_000_000),      // Now refunded by the card.
			}
			if initial := e.snapshot().Quotas[0].Week; initial.EstimatedTotalTokens == nil || *initial.EstimatedTotalTokens != 80_000_000 {
				t.Fatalf("missing pre-reset forecast: %+v", initial)
			}
			rpc := actionRPC(t, []any{codexFile("a")})
			post := func(string, http.Header, []byte, func(string, any) (any, error)) (int, []byte, error) {
				return 200, []byte(`{"code":"reset","windows_reset":1}`), nil
			}
			status, result, failure := e.consumeResetWith("a", testRedeemKey, "", "", rpc, post)
			if status != 200 || result.Code != "reset" || failure != "" || result.CooldownCleared == nil || !*result.CooldownCleared {
				t.Fatalf("consume: %d %+v %s", status, result, failure)
			}
			assertNoForecast(t, e.snapshot().Quotas[0].Week)

			// The provider can preserve its reset time or start a new nominal week.
			resetDate := oldEnd
			if moved {
				resetDate = now.Add(7 * 24 * time.Hour).Format(time.RFC3339Nano)
			}
			read := func(used float64) func(AuthEntry) bool {
				return func(entry AuthEntry) bool {
					return e.refreshAccountQuotaWith(entry, rpc, func(_ string, _ http.Header) ([]byte, error) {
						return []byte(fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":25,"reset_at":%q},"secondary_window":{"used_percent":%g,"reset_at":%q}},"rate_limit_reset_credits":{"available_count":2}}`, five.ResetAt, used, resetDate)), nil
					})
				}
			}
			e.queueResetQuotaRefresh("a", rpc, read(0))
			if state := waitAccountRefresh(t, e, "a"); state.Error != "" {
				t.Fatalf("reset refresh: %+v", state)
			}
			fresh := e.snapshot().Quotas[0]
			if fresh.Week.UsedPercent != 0 || fresh.Week.ObservedTokens != 0 || fresh.Week.EstimateRetained || fresh.Week.ResetAt != resetDate {
				t.Fatalf("updated week mixed with pre-reset data: %+v", fresh.Week)
			}
			assertNoForecast(t, fresh.Week)
			if fresh.Five.EstimatedTotalTokens == nil || *fresh.Five.EstimatedTotalTokens != 240_000_000 {
				t.Fatalf("weekly reset affected the five-hour forecast: %+v", fresh.Five)
			}
			if _, saved := e.forecasts["codex/a/7d"]; saved {
				t.Fatal("invalidated weekly estimate survived the reset read")
			}

			// The first non-zero ratio must only extrapolate post-reset usage.
			e.events = append(e.events, forecastEvent(time.Now().UTC(), 10_000, 10_000))
			entry := AuthEntry{ID: "a", Index: "idx-a", Provider: "codex"}
			if !read(.1)(entry) {
				t.Fatal("post-reset usage read failed")
			}
			assertFreshEstimate := func(t *testing.T, win *WindowEstimate) {
				t.Helper()
				if win.EstimateRetained || win.EstimatedBasis != "quota" || win.ObservedTokens != 10_000 || win.EstimateObservedTokens == nil || *win.EstimateObservedTokens != 10_000 ||
					win.EstimatedTotalTokens == nil || *win.EstimatedTotalTokens != 10_000_000 || win.EstimatedTotalCost == nil || *win.EstimatedTotalCost != 10 {
					t.Fatalf("forecast should reflect the 10k post-reset tokens at 0.1%%: %+v", win)
				}
			}
			assertFreshEstimate(t, e.snapshot().Quotas[0].Week)
			if _, err := e.setPersistence(true); err != nil {
				t.Fatal(err)
			}
			restored := newEngine()
			restored.dir = e.dir
			restored.load()
			restored.prices = e.prices
			assertFreshEstimate(t, restored.snapshot().Quotas[0].Week)
		})
	}
}

func TestConsumeResetClaudeRebasesWeeklyGiveback(t *testing.T) {
	e := newEngine()
	now := time.Now().UTC()
	end := now.Add(time.Hour).Format(time.RFC3339Nano)
	e.quotas["c"] = AccountQuota{AuthID: "c", Provider: "claude", FetchedAt: now.Format(time.RFC3339Nano),
		Five: &QuotaWindow{Used: 75, ResetAt: end}, Week: &QuotaWindow{Used: 50, ResetAt: end}}
	e.events = []Event{{AuthID: "c", Provider: "claude", Model: "test", At: now.Add(-time.Minute), Total: 1_000_000, Input: 1_000_000}}
	e.snapshot()
	seedResetBinding(e, "c")
	status, result, failure := e.consumeResetWith("c", testRedeemKey, "chosen", testConfirmation, claudeRPC(t,
		claudeStep{claudeProfileURL, 200, `{"organization":{"uuid":"` + testOrg + `"}}`, ""},
		claudeStep{"https://api.anthropic.com/api/organizations/" + testOrg + "/reset_rate_limits", 200, `{"result":"reset","cleared":["five_hour"]}`, ""},
	), providerPOST)
	if status != 200 || result.WindowsReset != 1 || failure != "" {
		t.Fatalf("consume: %d %+v %s", status, result, failure)
	}
	if _, saved := e.forecasts["claude/c/5h"]; saved {
		t.Fatal("the explicitly cleared five-hour cache was not invalidated")
	}
	e.events = append(e.events, Event{AuthID: "c", Provider: "claude", Model: "test", At: time.Now().UTC(), Total: 1_000, Input: 1_000})
	file := codexFile("c")
	file["provider"] = "claude"
	if !e.refreshAccountQuotaWith(AuthEntry{ID: "c", Index: "idx-c", Provider: "claude"}, actionRPC(t, []any{file}), func(_ string, _ http.Header) ([]byte, error) {
		return []byte(fmt.Sprintf(`{"five_hour":{"utilization":1,"resets_at":%q},"seven_day":{"utilization":1,"resets_at":%q}}`, end, end)), nil
	}) {
		t.Fatal("post-reset Claude read failed")
	}
	week := e.snapshot().Quotas[0].Week
	if week.ObservedTokens != 1_000 || week.EstimatedTotalTokens == nil || *week.EstimatedTotalTokens != 100_000 || week.EstimateRetained {
		t.Fatalf("weekly giveback used old samples: %+v", week)
	}
}

func TestResetQuotaRefreshSupersedesPreResetRead(t *testing.T) {
	e := newEngine()
	now := time.Now().UTC()
	end := now.Add(time.Hour).Format(time.RFC3339Nano)
	e.quotas["a"] = AccountQuota{AuthID: "a", Provider: "codex", FetchedAt: now.Format(time.RFC3339Nano), Week: &QuotaWindow{Used: 100, ResetAt: end}}
	rpc := actionRPC(t, []any{codexFile("a")})
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	readResult := make(chan bool, 1)
	read := func(entry AuthEntry) bool {
		ok := e.refreshAccountQuotaWith(entry, rpc, func(_ string, _ http.Header) ([]byte, error) {
			close(started)
			<-release
			return []byte(fmt.Sprintf(`{"rate_limit":{"secondary_window":{"used_percent":100,"reset_at":%q}},"rate_limit_reset_credits":{"available_count":3}}`, end)), nil
		})
		readResult <- ok
		return ok
	}
	if status, _, failure := e.beginAccountRefresh("a", rpc, read); status != 202 || failure != "" {
		t.Fatalf("pre-reset refresh was not accepted: %d %s", status, failure)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("pre-reset read did not start")
	}
	status, _, failure := e.consumeResetWith("a", testRedeemKey, "", "", rpc, func(string, http.Header, []byte, func(string, any) (any, error)) (int, []byte, error) {
		return 200, []byte(`{"code":"reset","windows_reset":2}`), nil
	})
	if status != 200 || failure != "" {
		t.Fatalf("consume: %d %s", status, failure)
	}
	e.queueResetQuotaRefresh("a", rpc, func(entry AuthEntry) bool {
		return e.refreshAccountQuotaWith(entry, rpc, func(_ string, _ http.Header) ([]byte, error) {
			return []byte(fmt.Sprintf(`{"rate_limit":{"secondary_window":{"used_percent":0,"reset_at":%q}},"rate_limit_reset_credits":{"available_count":2}}`, end)), nil
		})
	})
	if status, _, failure := e.beginAccountRefresh("a", rpc, nil); status != 202 || failure != "" || !e.snapshot().AccountRefresh["a"].Refreshing {
		t.Fatalf("dashboard could not join queued refresh: %d %s", status, failure)
	}
	unblock()
	select {
	case ok := <-readResult:
		if ok {
			t.Fatal("a read started before redemption must not publish its stale result")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pre-reset read did not finish")
	}
	if state := waitAccountRefresh(t, e, "a"); state.Error != "" || e.snapshot().Quotas[0].Week.UsedPercent != 0 {
		t.Fatalf("the queued refresh did not publish the post-reset window: %+v", state)
	}
}
