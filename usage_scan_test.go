package main

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func scanTestEngine(t testing.TB, accounts, events int, shuffle bool) (*Engine, time.Time) {
	e := newEngine()
	e.dir = t.TempDir()
	e.persistence.Enabled = false
	now := time.Now().UTC()
	rng := rand.New(rand.NewSource(7))
	models := []string{"claude-sonnet-4-5", "gemini-2.5-pro", "gpt-5", "unknown-model"}
	for i := 0; i < accounts; i++ {
		id := fmt.Sprintf("auth-%d", i)
		p := []string{"claude", "codex", "antigravity"}[i%3]
		q := AccountQuota{Provider: p, AuthID: id, Name: id, FetchedAt: now.Add(-time.Minute).Format(time.RFC3339Nano),
			Five: &QuotaWindow{Used: 40, ResetAt: now.Add(2 * time.Hour).Format(time.RFC3339Nano)},
			Week: &QuotaWindow{Used: 30, ResetAt: now.Add(3 * 24 * time.Hour).Format(time.RFC3339Nano)}}
		if p == "antigravity" {
			q.Groups = []QuotaGroup{{Key: "gemini", Label: "Gemini", Five: q.Five, Week: q.Week}, {Key: "claude-gpt", Label: "Claude/GPT", Five: q.Five}}
		}
		e.quotas[id] = q
	}
	// One alias exercises canonicalAuth inside the index.
	e.aliases["alias-0"] = "auth-0"
	span := 15 * 24 * time.Hour
	for j := 0; j < events; j++ {
		i := j % accounts
		auth := fmt.Sprintf("auth-%d", i)
		if i == 0 && j%5 == 0 {
			auth = "alias-0"
		}
		at := now.Add(-span + time.Duration(j)*span/time.Duration(events))
		if shuffle && j%7 == 0 {
			at = at.Add(-time.Duration(rng.Intn(600)) * time.Minute) // Out-of-order RequestedAt.
		}
		e.eventSequence++
		e.events = append(e.events, Event{sequence: e.eventSequence, At: at, AuthID: auth, Provider: e.quotas[fmt.Sprintf("auth-%d", i)].Provider,
			Model: models[rng.Intn(len(models))], Input: int64(500 + rng.Intn(5000)), Output: int64(rng.Intn(900)), CacheRead: int64(rng.Intn(300)), Total: int64(1200 + rng.Intn(5000))})
	}
	e.prices["anthropic/claude-sonnet-4-5"] = ModelPrice{Input: 3, Output: 15, CacheRead: floatPtr(0.3), CacheWrite: floatPtr(3.75)}
	e.prices["openai/gpt-5"] = ModelPrice{Input: 1.25, Output: 10, CacheRead: floatPtr(0.125)}
	e.prices["google/gemini-2.5-pro"] = ModelPrice{Input: 1.25, Output: 10, CacheRead: floatPtr(0.31)}
	return e, now
}

// The index must return bit-identical sums to the linear scan, including
// floating-point summation order, for in-order and out-of-order logs.
func TestUsageScanMatchesLinearScan(t *testing.T) {
	for _, shuffle := range []bool{false, true} {
		e, now := scanTestEngine(t, 6, 6000, shuffle)
		e.mu.Lock()
		windows := []struct{ start, end, at time.Time }{
			{now.Add(-5 * time.Hour), now.Add(2 * time.Hour), now},
			{now.Add(-7 * 24 * time.Hour), now.Add(time.Hour), now.Add(-time.Hour)},
			{now.Add(-14 * 24 * time.Hour), now.Add(-7 * 24 * time.Hour), now},
			{now.Add(-30 * time.Minute), now.Add(-10 * time.Minute), now},
			{now.Add(time.Hour), now.Add(2 * time.Hour), now},
		}
		for _, auth := range []string{"auth-0", "auth-1", "auth-2", "auth-5", "alias-0", "missing"} {
			for _, scope := range []string{"", "gemini", "claude-gpt"} {
				for _, w := range windows {
					want := e.usageBetween(auth, scope, w.start, w.end, w.at)
					for _, only := range []string{"", auth} {
						e.withUsageScanLocked(only, func() {
							if got := e.usageBetween(auth, scope, w.start, w.end, w.at); !reflect.DeepEqual(got, want) {
								t.Fatalf("shuffle=%v only=%q auth=%s scope=%q window=%v: got %+v want %+v", shuffle, only, auth, scope, w, got, want)
							}
						})
					}
				}
			}
		}
		e.mu.Unlock()
	}
}

// A scan limited to one account must not answer for others.
func TestUsageScanOnlyFallsBackForOtherAccounts(t *testing.T) {
	e, now := scanTestEngine(t, 3, 900, false)
	e.mu.Lock()
	defer e.mu.Unlock()
	want := e.usageBetween("auth-1", "", now.Add(-24*time.Hour), now, now)
	e.withUsageScanLocked("auth-0", func() {
		if got := e.usageBetween("auth-1", "", now.Add(-24*time.Hour), now, now); !reflect.DeepEqual(got, want) || got.count == 0 {
			t.Fatalf("got %+v want %+v", got, want)
		}
	})
	if e.scan != nil {
		t.Fatal("scan leaked past its locked operation")
	}
}

func TestSnapshotMatchesUnindexedForecasts(t *testing.T) {
	e, now := scanTestEngine(t, 6, 6000, true)
	got := e.snapshot()
	e.mu.Lock()
	for _, view := range got.Quotas {
		q := e.quotas[view.AuthID]
		observation, _ := time.Parse(time.RFC3339Nano, q.FetchedAt)
		want := e.windowSummaryScoped(q.AuthID, "", now, observation, q.Five, 5*time.Hour, nil, false)
		if view.Five == nil || view.Five.ObservedTokens != want.ObservedTokens || !reflect.DeepEqual(view.Five.ObservedCost, want.ObservedCost) {
			t.Fatalf("%s five-hour mismatch: %+v vs %+v", view.AuthID, view.Five, want)
		}
	}
	e.mu.Unlock()
}

func TestCaptureDropsRedeliveredRequestID(t *testing.T) {
	e := newEngine()
	e.dir = t.TempDir()
	record := func(id string, tokens int) []byte {
		return []byte(fmt.Sprintf(`{"Record":{"RequestID":%q,"Provider":"claude","AuthID":"a1","Model":"claude-sonnet-4-5","Detail":{"InputTokens":%d,"OutputTokens":1}}}`, id, tokens))
	}
	e.capture(record("req-1", 10))
	e.capture(record("req-1", 10)) // Redelivery.
	e.capture(record("req-2", 20))
	e.capture(record("", 30)) // No ID: never deduplicated.
	e.capture(record("", 30))
	if len(e.events) != 4 {
		t.Fatalf("want 4 events, got %d", len(e.events))
	}
	// The ID survives a restart so a replay to a freshly loaded instance is dropped too.
	reloaded := newEngine()
	reloaded.dir = e.dir
	reloaded.load()
	reloaded.capture(record("req-2", 20))
	reloaded.capture(record("req-3", 5))
	if len(reloaded.events) != 5 {
		t.Fatalf("want 5 events after reload, got %d", len(reloaded.events))
	}
	raw, err := os.ReadFile(filepath.Join(e.dir, "events.jsonl"))
	if err != nil || !strings.Contains(string(raw), `"request_id":"req-1"`) {
		t.Fatalf("request id not persisted: %v %s", err, raw)
	}
	// The management API never exposes the internal key.
	snap := reloaded.snapshot()
	for _, ev := range snap.Recent {
		if ev.RequestID != "" {
			t.Fatalf("request id leaked into snapshot: %+v", ev)
		}
	}
}

func BenchmarkSnapshot(b *testing.B) {
	for _, c := range []struct{ accounts, events int }{{10, 20000}, {30, 200000}} {
		e, _ := scanTestEngine(b, c.accounts, c.events, false)
		b.Run(fmt.Sprintf("accounts%d_events%d", c.accounts, c.events), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_ = e.snapshot()
			}
		})
	}
}
