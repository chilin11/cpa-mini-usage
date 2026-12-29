package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	eventDays            = 35
	quotaInterval        = 15 * time.Minute
	claudeQuotaInterval  = 30 * time.Minute
	pricingInterval      = 6 * time.Hour
	pricingRetryInterval = 5 * time.Minute
)

type Event struct {
	sequence              uint64    // Process-local pagination identity; never persisted.
	At                    time.Time `json:"at"`
	AuthID                string    `json:"auth_id"`
	Provider              string    `json:"provider"`
	Model                 string    `json:"model"`
	RequestedModel        string    `json:"requested_model,omitempty"`
	ResponseModel         string    `json:"response_model,omitempty"`
	ReasoningEffort       string    `json:"reasoning_effort,omitempty"`
	ReasoningEffortSource string    `json:"reasoning_effort_source,omitempty"`
	Input                 int64     `json:"input"`
	Output                int64     `json:"output"`
	CacheRead             int64     `json:"cache_read"`
	CacheWrite            int64     `json:"cache_write"`
	Reasoning             int64     `json:"reasoning,omitempty"` // Antigravity thoughts; not part of Output.
	Total                 int64     `json:"total"`
	Failed                bool      `json:"failed"`
	LatencyMS             *float64  `json:"latency_ms,omitempty"`
	TTFTMS                *float64  `json:"ttft_ms,omitempty"`
	// CPA execution UUID, persisted only to drop redelivered usage records.
	// Never exposed by the management API (see recentEventLocked).
	RequestID string `json:"request_id,omitempty"`
}

// RecentEvent adds snapshot-only valuation without changing stored usage records.
type RecentEvent struct {
	Event
	Cost           *float64 `json:"cost,omitempty"`
	MissingPrice   bool     `json:"missing_price"`
	ModelStatus    string   `json:"model_status"`
	UsageQuality   string   `json:"usage_quality"`
	CredentialName string   `json:"credential_name,omitempty"`
}

type PriceTier struct {
	Threshold  int64    `json:"threshold"`
	Input      float64  `json:"input"`
	Output     float64  `json:"output"`
	CacheRead  *float64 `json:"cache_read,omitempty"`
	CacheWrite *float64 `json:"cache_write,omitempty"`
}

type ModelPrice struct {
	Input        float64     `json:"input"`
	Output       float64     `json:"output"`
	CacheRead    *float64    `json:"cache_read,omitempty"`
	CacheWrite   *float64    `json:"cache_write,omitempty"`
	ContextTier  *PriceTier  `json:"context_tier,omitempty"` // Legacy price-cache compatibility.
	ContextTiers []PriceTier `json:"context_tiers,omitempty"`
}

type QuotaWindow struct {
	Used    float64 `json:"used"`
	ResetAt string  `json:"reset_at,omitempty"`
	Seconds int64   `json:"seconds,omitempty"`
}

type AccountQuota struct {
	Provider              string       `json:"provider"`
	AuthID                string       `json:"auth_id"`
	Name                  string       `json:"name"`
	Five                  *QuotaWindow `json:"five_hour,omitempty"`
	Week                  *QuotaWindow `json:"seven_day,omitempty"`
	FetchedAt             string       `json:"fetched_at"`
	Error                 string       `json:"error,omitempty"`
	ManualResetRemaining  *int64       `json:"manual_reset_remaining,omitempty"`
	ManualResetDiagnostic string       `json:"manual_reset_diagnostic,omitempty"`
	Disabled              bool         `json:"disabled,omitempty"`
	DisableReason         string       `json:"disable_reason,omitempty"`
	Groups                []QuotaGroup `json:"groups,omitempty"` // Antigravity shared-quota groups.
	// Forecast-only state persisted alongside the official windows, not exposed in QuotaView.
	LastResetCheckAt  *time.Time `json:"last_reset_check_at,omitempty"`
	FiveForecastSince *time.Time `json:"five_forecast_since,omitempty"`
	WeekForecastSince *time.Time `json:"week_forecast_since,omitempty"`
}

type WindowEstimate struct {
	UsedPercent            float64  `json:"used_percent"`
	ResetAt                string   `json:"reset_at,omitempty"`
	ObservedTokens         int64    `json:"observed_tokens"`
	ObservedCost           *float64 `json:"observed_cost,omitempty"`
	EstimatedTotalTokens   *float64 `json:"estimated_total_tokens,omitempty"`
	EstimatedTotalCost     *float64 `json:"estimated_total_cost,omitempty"`
	EstimatedBasis         string   `json:"estimated_basis,omitempty"`
	EstimatedAt            string   `json:"estimated_at,omitempty"`
	EstimateObservedTokens *int64   `json:"estimate_observed_tokens,omitempty"`
	EstimateObservedCost   *float64 `json:"estimate_observed_cost,omitempty"`
	EstimateUsedPercent    *float64 `json:"estimate_used_percent,omitempty"`
	EstimateRetained       bool     `json:"estimate_retained,omitempty"`
	MissingPrice           bool     `json:"missing_price"`
	PartialHistory         bool     `json:"partial_history"`
}

type routingCooldownState struct {
	Cooling        bool
	NextRetryAfter time.Time
}

type QuotaView struct {
	Reserve               *quotaReserve    `json:"reserve,omitempty"`
	Provider              string           `json:"provider"`
	AuthID                string           `json:"auth_id"`
	Name                  string           `json:"name"`
	Five                  *WindowEstimate  `json:"five_hour,omitempty"`
	Week                  *WindowEstimate  `json:"seven_day,omitempty"`
	FetchedAt             string           `json:"fetched_at,omitempty"`
	Error                 string           `json:"error,omitempty"`
	ManualResetRemaining  *int64           `json:"manual_reset_remaining,omitempty"`
	ManualResetDiagnostic string           `json:"manual_reset_diagnostic,omitempty"`
	Disabled              bool             `json:"disabled,omitempty"`
	DisableReason         string           `json:"disable_reason,omitempty"`
	RoutingCooling        bool             `json:"routing_cooling,omitempty"`
	NextRetryAfter        string           `json:"next_retry_after,omitempty"`
	Groups                []QuotaGroupView `json:"groups,omitempty"`
}

func sanitizeDisableReason(disabled bool, raw string) string {
	if !disabled {
		return ""
	}
	lower := strings.ToLower(strings.TrimSpace(raw))
	if strings.Contains(lower, "tos_violation") || strings.Contains(lower, "terms of service") {
		return "tos_violation"
	}
	return ""
}

// Enforce the diagnostic allow-list at both persistence and API JSON boundaries,
// including older or externally edited caches. Never serialize a raw reason.
func (q AccountQuota) MarshalJSON() ([]byte, error) {
	type quotaJSON AccountQuota
	safe := quotaJSON(q)
	safe.ManualResetDiagnostic = sanitizeManualResetDiagnostic(q.Provider, q.ManualResetRemaining, q.ManualResetDiagnostic)
	safe.DisableReason = sanitizeDisableReason(q.Disabled, q.DisableReason)
	return json.Marshal(safe)
}

func (q QuotaView) MarshalJSON() ([]byte, error) {
	type quotaJSON QuotaView
	safe := quotaJSON(q)
	safe.ManualResetDiagnostic = sanitizeManualResetDiagnostic(q.Provider, q.ManualResetRemaining, q.ManualResetDiagnostic)
	safe.DisableReason = sanitizeDisableReason(q.Disabled, q.DisableReason)
	return json.Marshal(safe)
}

type ModelStat struct {
	Model    string   `json:"model"`
	Requests int64    `json:"requests"`
	Tokens   int64    `json:"tokens"`
	Cost     *float64 `json:"cost,omitempty"`
}

type CredentialView struct {
	AuthID        string      `json:"auth_id"`
	Name          string      `json:"name"`
	Provider      string      `json:"provider"`
	Requests      int64       `json:"requests"`
	Success       int64       `json:"success"`
	Failures      int64       `json:"failures"`
	Input         int64       `json:"input"`
	TotalInput    int64       `json:"total_input"`
	UncachedInput int64       `json:"uncached_input"`
	CacheWrite    int64       `json:"cache_write"`
	Output        int64       `json:"output"`
	Cached        int64       `json:"cached"`
	Total         int64       `json:"total"`
	Cost          *float64    `json:"cost,omitempty"`
	MissingPrice  bool        `json:"missing_price"`
	Models        []ModelStat `json:"models"`
}

type AccountRefreshState struct {
	Refreshing bool          `json:"refreshing"`
	FinishedAt string        `json:"finished_at,omitempty"`
	Error      string        `json:"error,omitempty"`
	done       chan struct{} // Completion of a regular per-account read; not exposed in JSON.
}

type Snapshot struct {
	Quotas                 []QuotaView                    `json:"quotas"`
	Credentials            []CredentialView               `json:"credentials"`
	Recent                 []RecentEvent                  `json:"recent"`
	TotalRequests          int                            `json:"total_requests"`
	HistoryAvailable       bool                           `json:"history_available"`
	PriceUpdatedAt         string                         `json:"price_updated_at,omitempty"`
	QuotaUpdatedAt         string                         `json:"quota_updated_at,omitempty"`
	QuotaRefreshing        bool                           `json:"quota_refreshing"`
	QuotaRefreshFinishedAt string                         `json:"quota_refresh_finished_at,omitempty"`
	AccountRefresh         map[string]AccountRefreshState `json:"account_refresh"`
	Persistence            PersistenceSettings            `json:"persistence"`
	Wakeup                 WakeupState                    `json:"wakeup"`
	StorageError           string                         `json:"storage_error,omitempty"`
	PriceError             string                         `json:"price_error,omitempty"`
	QuotaError             string                         `json:"quota_error,omitempty"`
	GeneratedAt            string                         `json:"generated_at"`
}

type Engine struct {
	reserves             atomic.Pointer[reserveRules]
	mu                   sync.RWMutex
	events               []Event
	eventSequence        uint64
	historyRevision      uint64
	historyKey           [32]byte
	historyKeyOnce       sync.Once
	historyKeyErr        error
	quotas               map[string]AccountQuota
	forecasts            map[string]SavedForecast
	names                map[string]string
	aliases              map[string]string
	prices               map[string]ModelPrice
	quotaUpdated         time.Time
	quotaRefreshing      bool
	authDiscoveryPending bool
	authListStarted      uint64 // Order sync/full list RPCs without serializing host calls.
	authListApplied      uint64
	quotaRefreshFinished time.Time
	accountRefresh       map[string]AccountRefreshState
	resetQuotaRefresh    map[string]time.Time // queued/running post-redemption reads
	priceUpdated         time.Time
	priceLastAttempt     time.Time
	priceError           string
	quotaError           string
	storageError         string
	storageReadFailed    bool
	persistence          PersistenceSettings
	dir                  string
	done                 chan struct{}
	stopOnce             sync.Once
	quiesced             atomic.Bool // Host hot replacement: background loops idle.
	scan                 *usageScan  // Read index scoped to one locked operation; see usage_scan.go.
	requestSeen          map[string]time.Time
	requestSeenPruneAt   int
	refreshMu            sync.RWMutex
	priceRefreshMu       sync.Mutex
	consuming            map[string]bool
	clearingCooldown     map[string]bool
	routingCooldown      map[string]routingCooldownState // Live CPA runtime cooldown; never persisted.
	resetBindings        map[string]resetBinding         // Indexed by random confirmation token; never persisted.

	lastRefresh                time.Time
	quotaBackoff               map[string]quotaBackoffState
	claudeCombinedBlockedUntil time.Time
	wakeupConfig               WakeupConfig

	wakeupPersisted       bool
	wakeupRunning         bool
	wakeupRunningAuths    map[string]bool
	wakeupLastRunAt       time.Time
	wakeupLastRunTrigger  string
	wakeupLastRunFinished time.Time
	wakeupLastError       string
	wakeupResults         map[string]WakeupAccountResult
	wakeupLastSent        map[string]wakeupSentRecord
	wakeupLastFail        map[string]time.Time
	wakeupFiredSlots      map[string]time.Time
}

func newEngine() *Engine {
	dir := os.Getenv("CPA_MINI_USAGE_DATA_DIR")
	if dir == "" {
		dir = filepath.Join("data", "cpa-mini-usage")
	}
	if absolute, err := filepath.Abs(dir); err == nil {
		dir = absolute
	}
	return &Engine{
		quotas:             make(map[string]AccountQuota),
		quotaBackoff:       make(map[string]quotaBackoffState),
		forecasts:          make(map[string]SavedForecast),
		accountRefresh:     make(map[string]AccountRefreshState),
		resetQuotaRefresh:  make(map[string]time.Time),
		consuming:          make(map[string]bool),
		clearingCooldown:   make(map[string]bool),
		routingCooldown:    make(map[string]routingCooldownState),
		resetBindings:      make(map[string]resetBinding),
		names:              make(map[string]string),
		aliases:            make(map[string]string),
		prices:             make(map[string]ModelPrice),
		requestSeen:        make(map[string]time.Time),
		dir:                dir,
		persistence:        PersistenceSettings{Enabled: true, Directory: dir},
		done:               make(chan struct{}),
		wakeupConfig:       defaultWakeupConfig(),
		wakeupRunningAuths: make(map[string]bool),
		wakeupResults:      make(map[string]WakeupAccountResult),
		wakeupLastSent:     make(map[string]wakeupSentRecord),
		wakeupLastFail:     make(map[string]time.Time),
		wakeupFiredSlots:   make(map[string]time.Time),
	}
}

func (e *Engine) start() {
	e.load()
	go func() {
		// Begin collecting immediately; there is no fixed startup delay.
		go e.refreshPrices(false)
		e.kickRefresh(false)
		// Check deadlines more often than their intervals so an attempt started
		// just after a tick does not cost a whole extra refresh interval.
		startupWakeup := time.NewTimer(5 * time.Second)
		refreshTick := time.NewTicker(time.Minute)
		reserveTick := time.NewTicker(5 * time.Second)
		wakeupTick := time.NewTicker(wakeupCheckInterval)
		tc := time.NewTicker(24 * time.Hour)
		defer startupWakeup.Stop()
		defer refreshTick.Stop()
		defer reserveTick.Stop()
		defer wakeupTick.Stop()
		defer tc.Stop()
		for {
			select {
			case <-e.done:
				return
			case <-startupWakeup.C:
				if !e.quiesced.Load() {
					e.checkWakeupSchedule()
				}
			case <-refreshTick.C:
				if !e.quiesced.Load() {
					e.kickRefresh(false)
					go e.refreshPrices(false)
				}
			case <-reserveTick.C:
				e.checkReserveDeadlines(time.Now(), hostRPC, e.refreshAccountQuota)
			case <-wakeupTick.C:
				if !e.quiesced.Load() {
					e.checkWakeupSchedule()
				}
			case <-tc.C:
				if !e.quiesced.Load() {
					e.mu.Lock()
					e.compact()
					e.mu.Unlock()
				}
			}
		}
	}()
}
func (e *Engine) shutdown() { e.stopOnce.Do(func() { close(e.done) }) }

// quiesce idles scheduled work during a CPA hot replacement; a later
// plugin.register/reconfigure (including a host rollback) resumes it.
func (e *Engine) quiesce() { e.quiesced.Store(true) }
func (e *Engine) resume()  { e.quiesced.Store(false) }
func (e *Engine) kickRefresh(force bool) {
	e.mu.RLock()
	recently := time.Since(e.lastRefresh) < quotaInterval
	e.mu.RUnlock()
	if !force && recently {
		return
	}
	go e.refreshQuota(force)
}

func (e *Engine) load() {
	if err := os.MkdirAll(e.dir, 0700); err != nil {
		e.blockStorageWrites("Unable to create the data directory")
		return
	}
	e.loadPersistence()
	path := filepath.Join(e.dir, "events.jsonl")
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
		cutoff := time.Now().Add(-eventDays * 24 * time.Hour)
		for scanner.Scan() {
			if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
				continue
			}
			var x Event
			if json.Unmarshal(scanner.Bytes(), &x) != nil || x.At.IsZero() {
				e.blockStorageWrites("Some historical records could not be read")
				continue
			}
			if !x.At.Before(cutoff) {
				if e.duplicateRequestLocked(x.RequestID, x.At) {
					continue
				}
				e.eventSequence++
				x.sequence = e.eventSequence
				e.events = append(e.events, x)
			}
		}
		if scanner.Err() != nil {
			e.blockStorageWrites("Some historical records could not be read")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		e.blockStorageWrites("Unable to read historical usage")
	}
	b, err := os.ReadFile(filepath.Join(e.dir, "prices.json"))
	if err == nil {
		var v struct {
			Updated time.Time             `json:"updated"`
			Prices  map[string]ModelPrice `json:"prices"`
		}
		if json.Unmarshal(b, &v) != nil || bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
			e.blockStorageWrites("Price history could not be read")
		} else if len(v.Prices) > 0 {
			e.prices = v.Prices
			e.priceUpdated = v.Updated
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		e.blockStorageWrites("Price history could not be read")
	}
	e.compact()
}

func (e *Engine) compact() {
	cutoff := time.Now().Add(-eventDays * 24 * time.Hour)
	kept := make([]Event, 0, len(e.events))
	for _, x := range e.events {
		if !x.At.Before(cutoff) {
			kept = append(kept, x)
		}
	}
	// Limit in-memory storage for a long-lived, very busy CPA instance.
	if len(kept) > maxHistoryRecords {
		kept = kept[len(kept)-maxHistoryRecords:]
	}
	if len(kept) != len(e.events) {
		e.historyRevision++
	}
	e.events = kept
	if !e.persistence.Enabled || e.storageReadFailed {
		return
	}
	var buf bytes.Buffer
	for _, x := range kept {
		b, _ := json.Marshal(x)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := writeAtomic(filepath.Join(e.dir, "events.jsonl"), buf.Bytes()); err != nil {
		e.storageError = "Unable to persist request statistics"
	}
}
func writeAtomic(path string, body []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(body); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func normalizeProvider(provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	switch {
	case strings.Contains(p, "codex") || p == "openai":
		return "codex"
	case strings.Contains(p, "claude") || strings.Contains(p, "anthropic"):
		return "claude"
	case strings.Contains(p, "antigravity"):
		return "antigravity"
	default:
		return p
	}
}
func (e *Engine) capture(data []byte) {
	var m map[string]any
	if json.Unmarshal(data, &m) != nil {
		return
	}
	for _, k := range []string{"Record", "record", "Usage", "usage"} {
		if v, ok := m[k].(map[string]any); ok {
			m = v
			break
		}
	}
	when := time.Now().UTC()
	if s := str(m, "RequestedAt", "requested_at"); s != "" {
		if v, err := time.Parse(time.RFC3339Nano, s); err == nil {
			when = v
		}
	}
	if when.Before(time.Now().Add(-eventDays * 24 * time.Hour)) {
		return
	}
	detail, _ := getAny(m, "Detail", "detail").(map[string]any)
	provider := normalizeProvider(str(m, "Provider", "provider", "ExecutorType", "executor_type"))
	authID := str(m, "AuthID", "auth_id")
	if authID == "" {
		authID = str(m, "AuthIndex", "auth_index")
	}
	if authID == "" {
		authID = "unattributed"
	}
	input := number(detail, "InputTokens", "input_tokens")
	output := number(detail, "OutputTokens", "output_tokens")
	cached := number(detail, "CacheReadTokens", "cache_read_tokens")
	if getAny(detail, "CacheReadTokens", "cache_read_tokens") == nil {
		cached = number(detail, "CachedTokens", "cached_tokens")
	}
	write := number(detail, "CacheCreationTokens", "cache_creation_tokens", "CacheWriteTokens", "cache_write_tokens")
	total := number(detail, "TotalTokens", "total_tokens")
	// Only Antigravity (Gemini usageMetadata) reports thoughts outside OutputTokens;
	// Codex reasoning is already part of output and must not be added twice.
	var reasoning int64
	if provider == "antigravity" {
		reasoning = number(detail, "ReasoningTokens", "reasoning_tokens")
	}
	if total <= 0 {
		total = input + output + reasoning
		if provider == "claude" {
			total += cached + write
		}
	}
	if input < 0 || output < 0 || cached < 0 || write < 0 || reasoning < 0 || total < 0 {
		return
	}
	evt := Event{At: when, AuthID: authID, Provider: provider, Model: str(m, "Model", "model", "Alias", "alias"), Input: input, Output: output, CacheRead: cached, CacheWrite: write, Reasoning: reasoning, Total: total, Failed: getAny(m, "Failed", "failed") == true}
	if id := strings.TrimSpace(str(m, "RequestID", "request_id")); len(id) <= 128 {
		evt.RequestID = id
	}
	// Keep the existing usage model for pricing; observation names are diagnostic only.
	evt.RequestedModel = observedModelName(str(m, "Alias", "alias"))
	evt.ResponseModel = observedModelName(str(m, "ResponseModel", "response_model"))
	// CPA UsageRecord.ReasoningEffort is host-reported translated request metadata,
	// not reasoning token usage or proof of the upstream's actual execution.
	evt.ReasoningEffort = observedReasoningEffort(str(m, "ReasoningEffort", "reasoning_effort"))
	if evt.ReasoningEffort != "" {
		evt.ReasoningEffortSource = "host_usage"
	}
	evt.LatencyMS = durationMilliseconds(m, "Latency", "latency")
	// CPA sends zero TTFT for requests without a measured streaming first token.
	if streamed, present := getAny(m, "Stream", "stream").(bool); !present || streamed {
		evt.TTFTMS = durationMilliseconds(m, "TTFT", "ttft")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// CPA may deliver one execution again (e.g. retry after another consumer
	// failed, or replay around a plugin reload); count it once.
	if e.duplicateRequestLocked(evt.RequestID, time.Now()) {
		return
	}
	if e.reserves.Load() != nil {
		e.reserveUsageLocked(e.canonicalAuth(authID), provider, when, getAny(m, "ResponseHeaders", "response_headers"))
	}
	e.eventSequence++
	evt.sequence = e.eventSequence
	e.events = append(e.events, evt)
	if len(e.events) > maxHistoryRecords {
		e.events = e.events[len(e.events)-maxHistoryRecords:]
		e.historyRevision++
	}
	if !e.persistence.Enabled || e.storageReadFailed {
		return
	}
	b, _ := json.Marshal(evt)
	f, err := os.OpenFile(filepath.Join(e.dir, "events.jsonl"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		e.storageError = "Usage could not be written to disk"
		return
	}
	if _, err = f.Write(append(b, '\n')); err != nil {
		e.storageError = "Usage could not be written to disk"
	}
	if err = f.Close(); err != nil {
		e.storageError = "Usage could not be written to disk"
	}
}

// requestDedupeWindow bounds memory; redeliveries arrive within minutes.
const requestDedupeWindow = 6 * time.Hour

// duplicateRequestLocked reports whether id was already recorded, otherwise
// remembers it. Records without a CPA request ID are never deduplicated.
func (e *Engine) duplicateRequestLocked(id string, at time.Time) bool {
	if id == "" {
		return false
	}
	if e.requestSeen == nil {
		e.requestSeen = make(map[string]time.Time)
	}
	if _, ok := e.requestSeen[id]; ok {
		return true
	}
	e.requestSeen[id] = at
	if len(e.requestSeen) >= e.requestSeenPruneAt {
		cutoff := time.Now().Add(-requestDedupeWindow)
		for key, seen := range e.requestSeen {
			if seen.Before(cutoff) {
				delete(e.requestSeen, key)
			}
		}
		e.requestSeenPruneAt = max(2*len(e.requestSeen), 1024)
	}
	return false
}

func getAny(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v
		}
	}
	return nil
}
func str(m map[string]any, keys ...string) string {
	if x, ok := getAny(m, keys...).(string); ok {
		return x
	}
	return ""
}
func number(m map[string]any, keys ...string) int64 {
	switch v := getAny(m, keys...).(type) {
	case float64:
		if finite(v) && v >= math.MinInt64 && v < math.MaxInt64 {
			return int64(v)
		}
	case json.Number:
		n, _ := v.Int64()
		return n
	case int64:
		return v
	}
	return 0
}
func f64(v any) (float64, bool)   { x, ok := v.(float64); return x, ok }
func floatPtr(v float64) *float64 { return &v }

func (e *Engine) eventCost(ev Event) (float64, bool) {
	if usageQuality(ev) != "complete" {
		return 0, false
	}
	p, ok := e.priceFor(ev)
	if !ok {
		return 0, false
	}
	contextSize := ev.Input
	if normalizeProvider(ev.Provider) == "claude" {
		contextSize += ev.CacheRead + ev.CacheWrite
	}
	var selected *PriceTier
	if tier := p.ContextTier; tier != nil && contextSize > tier.Threshold {
		selected = tier
	}
	for i := range p.ContextTiers {
		tier := &p.ContextTiers[i]
		if contextSize > tier.Threshold && (selected == nil || tier.Threshold >= selected.Threshold) {
			selected = tier
		}
	}
	if tier := selected; tier != nil {
		p.Input, p.Output = tier.Input, tier.Output
		if tier.CacheRead != nil {
			p.CacheRead = tier.CacheRead
		}
		if tier.CacheWrite != nil {
			p.CacheWrite = tier.CacheWrite
		}
	}
	cached, write, baseInput := ev.CacheRead, ev.CacheWrite, ev.Input
	switch normalizeProvider(ev.Provider) {
	case "claude":
	case "antigravity":
		// sub2api: Gemini promptTokenCount includes cachedContentTokenCount; a blocked
		// prompt may report only the cached count, so the difference floors at 0.
		baseInput = max(ev.Input-cached-write, 0)
	default:
		// OpenAI prompt totals include cache reads AND cache writes.
		baseInput = ev.Input - cached - write
	}
	cost := float64(baseInput)*p.Input/1e6 + float64(billableOutput(ev))*p.Output/1e6
	// A missing cache price is unknown, not a guessed discount or a free rate.
	if cached > 0 {
		if p.CacheRead == nil {
			return 0, false
		}
		cost += float64(cached) * *p.CacheRead / 1e6
	}
	if write > 0 {
		if p.CacheWrite == nil {
			return 0, false
		}
		cost += float64(write) * *p.CacheWrite / 1e6
	}
	if !finite(cost) || cost < 0 {
		return 0, false
	}
	return cost, true
}
func (e *Engine) priceFor(ev Event) (ModelPrice, bool) {
	if normalizeProvider(ev.Provider) == "antigravity" {
		for _, key := range antigravityPriceKeys(ev.Model) {
			if p, ok := e.prices[key]; ok {
				return p, true
			}
		}
		return ModelPrice{}, false
	}
	p, ok := e.prices[priceProvider(ev.Provider)+"/"+normalizeModel(ev.Model)]
	return p, ok
}

func priceProvider(p string) string {
	if normalizeProvider(p) == "claude" {
		return "anthropic"
	}
	if normalizeProvider(p) == "codex" {
		return "openai"
	}
	return strings.ToLower(p)
}
func normalizeModel(m string) string {
	m = strings.ToLower(strings.TrimSpace(m))
	if idx := strings.IndexByte(m, '/'); idx >= 0 {
		m = m[idx+1:]
	}
	return m
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func roundForecastCost(v float64) float64 {
	if scaled := v * 100; finite(scaled) {
		return math.Round(scaled) / 100
	}
	return v
}

type windowUsage struct {
	tokens       int64
	cost         float64
	count        int
	missingPrice bool
	first, last  time.Time
}

// scope "" counts every request; an Antigravity group key counts only its model family.
func (e *Engine) usageBetween(authID, scope string, start, end, now time.Time) windowUsage {
	if s := e.scan; s != nil && s.covers(authID) {
		return s.usageBetween(e, authID, scope, start, end, now)
	}
	var usage windowUsage
	for _, ev := range e.events {
		if e.canonicalAuth(ev.AuthID) != authID || ev.At.Before(start) || !ev.At.Before(end) || ev.At.After(now) {
			continue
		}
		if scope != "" && antigravityModelGroup(ev.Model) != scope {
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
		if cost, ok := e.eventCost(ev); ok {
			usage.cost += cost
		} else {
			usage.missingPrice = true
		}
	}
	return usage
}

// Direct callers assume a quota observed now; snapshots supply the real fetch time.
func (e *Engine) windowSummary(authID string, now time.Time, win *QuotaWindow, duration time.Duration) *WindowEstimate {
	return e.windowSummaryObserved(authID, now, now, win, duration)
}

func (e *Engine) windowSummaryObserved(authID string, now, observation time.Time, win *QuotaWindow, duration time.Duration) *WindowEstimate {
	return e.windowSummaryScoped(authID, "", now, observation, win, duration, nil, false)
}

func (e *Engine) windowSummaryScoped(authID, scope string, now, observation time.Time, win *QuotaWindow, duration time.Duration, since *time.Time, awaitingRefresh bool) *WindowEstimate {
	if win == nil {
		return nil
	}
	fiveHour := duration == 5*time.Hour
	out := &WindowEstimate{UsedPercent: win.Used, ResetAt: win.ResetAt}
	if !finite(out.UsedPercent) {
		out.UsedPercent = 0 // Keep the snapshot JSON encodable for invalid quota data.
	}
	reset, err := time.Parse(time.RFC3339Nano, win.ResetAt)
	if err != nil {
		return out
	}
	if win.Seconds > 0 {
		if win.Seconds > math.MaxInt64/int64(time.Second) {
			return out
		}
		duration = time.Duration(win.Seconds) * time.Second
	}
	if duration <= 0 {
		return out
	}
	nominalStart := reset.Add(-duration)
	start := nominalStart
	if since != nil && since.After(start) {
		start = *since
	}
	if !start.Before(reset) || start.After(now) || reset.Before(now.Add(-5*time.Minute)) {
		return out
	}
	current := e.usageBetween(e.canonicalAuth(authID), scope, start, reset, now)
	out.ObservedTokens, out.MissingPrice = current.tokens, current.missingPrice
	if current.count > 0 {
		out.PartialHistory = current.first.After(start.Add(10 * time.Minute))
	}
	if !current.missingPrice && finite(current.cost) {
		out.ObservedCost = floatPtr(current.cost)
	}
	if awaitingRefresh {
		return out // Do not estimate against a pre-redemption provider snapshot.
	}
	// An unused five-hour window displays zero, not adjacent history or a cap.
	if fiveHour && now.Before(reset) && win.Used == 0 && current.count == 0 {
		out.EstimatedTotalTokens, out.EstimatedTotalCost = floatPtr(0), floatPtr(0)
		out.EstimatedBasis = "unused"
		return out
	}
	// Keep actuals live, but pair the percentage only with usage observed at
	// the same quota timestamp. Later requests must not erase that estimate.
	if !now.Before(reset) || (!observation.IsZero() && (observation.Before(start) || observation.After(now))) {
		return out
	}
	basis := current
	if !observation.IsZero() {
		basis = e.usageBetween(e.canonicalAuth(authID), scope, start, reset, observation)
	}
	if !observation.IsZero() && basis.count > 0 && finite(win.Used) && win.Used > 0 && win.Used <= 100 {
		multiplier := 100 / win.Used
		tokens := math.Max(float64(current.tokens), math.Round(float64(basis.tokens)*multiplier))
		cost := math.Max(basis.cost, roundForecastCost(basis.cost*multiplier))
		if !current.missingPrice && finite(current.cost) {
			cost = math.Max(current.cost, cost)
		}
		if finite(multiplier) && finite(tokens) && (basis.missingPrice || finite(cost)) {
			out.EstimatedTotalTokens, out.EstimatedBasis = floatPtr(tokens), "quota"
			out.EstimatedAt = observation.Format(time.RFC3339Nano)
			out.EstimateObservedTokens = &basis.tokens
			if !basis.missingPrice {
				out.EstimatedTotalCost = floatPtr(cost)
				out.EstimateObservedCost = floatPtr(basis.cost)
			}
			return out
		}
	}
	previousStart := nominalStart.Add(-duration)
	// A reset truncates the active cycle. Neither the partial cycle nor a
	// nominal previous interval overlapping the reset is a comparable sample.
	if since != nil && since.After(previousStart) {
		return out
	}
	previous := e.usageBetween(e.canonicalAuth(authID), scope, previousStart, nominalStart, now)
	// Only recorded adjacent history is evidence. Reject the entire fallback
	// if any known component is already below current actual usage.
	if previous.count == 0 || previous.tokens < current.tokens || (!previous.missingPrice && !current.missingPrice && previous.cost+1e-9 < current.cost) {
		return out
	}
	out.EstimatedTotalTokens, out.EstimatedBasis = floatPtr(float64(previous.tokens)), "previous"
	out.MissingPrice = out.MissingPrice || previous.missingPrice
	if !out.MissingPrice && finite(previous.cost) {
		out.EstimatedTotalCost = floatPtr(previous.cost)
	}
	return out
}

func (e *Engine) snapshot() (result Snapshot) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.withUsageScanLocked("", func() { result = e.snapshotLocked() })
	return result
}

func (e *Engine) snapshotLocked() Snapshot {
	now := time.Now().UTC()
	result := Snapshot{HistoryAvailable: true, Quotas: make([]QuotaView, 0, len(e.quotas)), Credentials: []CredentialView{}, Recent: []RecentEvent{}, PriceUpdatedAt: e.priceUpdated.Format(time.RFC3339), QuotaUpdatedAt: e.quotaUpdated.Format(time.RFC3339), PriceError: e.priceError, QuotaError: e.quotaError, StorageError: e.storageError, GeneratedAt: now.Format(time.RFC3339)}
	result.QuotaRefreshing = e.quotaRefreshing
	result.Persistence = e.persistence
	result.Wakeup = e.wakeupStateLocked(now)
	if !e.quotaRefreshFinished.IsZero() {
		result.QuotaRefreshFinishedAt = e.quotaRefreshFinished.Format(time.RFC3339Nano)
	}
	result.AccountRefresh = make(map[string]AccountRefreshState, len(e.accountRefresh))
	for id, state := range e.accountRefresh {
		result.AccountRefresh[id] = state
	}
	for id := range e.resetQuotaRefresh {
		state := result.AccountRefresh[id]
		state.Refreshing = true
		state.Error = ""
		result.AccountRefresh[id] = state
	}
	if e.priceUpdated.IsZero() {
		result.PriceUpdatedAt = ""
	}
	if e.quotaUpdated.IsZero() {
		result.QuotaUpdatedAt = ""
	}
	forecastsChanged := e.pruneForecastsLocked(now)
	for _, q := range e.quotas {
		five, changedFive := e.resolveForecastLocked(q, "5h", now)
		week, changedWeek := e.resolveForecastLocked(q, "7d", now)
		forecastsChanged = forecastsChanged || changedFive || changedWeek
		view := QuotaView{Reserve: e.reserveFor(q.AuthID, q.Provider), Provider: q.Provider, AuthID: q.AuthID, Name: q.Name, Five: five, Week: week, FetchedAt: q.FetchedAt, Error: q.Error, ManualResetRemaining: q.ManualResetRemaining, ManualResetDiagnostic: sanitizeManualResetDiagnostic(q.Provider, q.ManualResetRemaining, q.ManualResetDiagnostic), Disabled: q.Disabled, DisableReason: sanitizeDisableReason(q.Disabled, q.DisableReason)}
		if !q.Disabled {
			if rc, ok := e.routingCooldown[q.AuthID]; ok && rc.Cooling {
				if rc.NextRetryAfter.IsZero() || rc.NextRetryAfter.After(now) {
					view.RoutingCooling = true
					if !rc.NextRetryAfter.IsZero() {
						view.NextRetryAfter = rc.NextRetryAfter.UTC().Format(time.RFC3339)
					}
				}
			}
		}
		for _, g := range q.Groups {
			gFive, c1 := e.resolveGroupForecastLocked(q, g, "5h", now)
			gWeek, c2 := e.resolveGroupForecastLocked(q, g, "7d", now)
			forecastsChanged = forecastsChanged || c1 || c2
			view.Groups = append(view.Groups, QuotaGroupView{Key: g.Key, Label: g.Label, Five: gFive, Week: gWeek})
		}
		result.Quotas = append(result.Quotas, view)
	}
	if forecastsChanged {
		e.persistQuotasLocked()
	}
	sort.Slice(result.Quotas, func(i, j int) bool {
		if result.Quotas[i].Provider != result.Quotas[j].Provider {
			return result.Quotas[i].Provider < result.Quotas[j].Provider
		}
		if result.Quotas[i].Name != result.Quotas[j].Name {
			return result.Quotas[i].Name < result.Quotas[j].Name
		}
		return result.Quotas[i].AuthID < result.Quotas[j].AuthID
	})
	stats := make(map[string]*CredentialView)
	modelStats := make(map[string]map[string]*ModelStat)
	cutoff := now.Add(-7 * 24 * time.Hour)
	for i := len(e.events) - 1; i >= 0; i-- {
		ev := e.events[i]
		if ev.At.Before(cutoff) || ev.At.After(now.Add(2*time.Minute)) {
			continue
		}
		result.TotalRequests++
		cost, ok := e.scan.cost(e, i)
		if len(result.Recent) < 60 {
			result.Recent = append(result.Recent, e.recentEventLocked(ev, cost, ok))
		}
		canonical := e.canonicalAuth(ev.AuthID)
		s := stats[canonical]
		if s == nil {
			s = &CredentialView{AuthID: canonical, Provider: ev.Provider, Name: e.names[canonical], Models: []ModelStat{}}
			if s.Name == "" {
				s.Name = shortID(ev.AuthID)
			}
			stats[canonical] = s
			modelStats[canonical] = make(map[string]*ModelStat)
		}
		s.Requests++
		if ev.Failed {
			s.Failures++
		} else {
			s.Success++
		}
		s.Input += ev.Input
		totalInput, uncachedInput := inputBreakdown(ev)
		s.TotalInput += totalInput
		s.UncachedInput += uncachedInput
		s.CacheWrite += ev.CacheWrite
		s.Output += billableOutput(ev)
		s.Cached += ev.CacheRead
		s.Total += ev.Total
		ms := modelStats[canonical][ev.Model]
		if ms == nil {
			ms = &ModelStat{Model: ev.Model}
			modelStats[canonical][ev.Model] = ms
		}
		ms.Requests++
		ms.Tokens += ev.Total
		if !ok {
			s.MissingPrice = true
			ms.Cost = nil
		} else {
			if ms.Cost != nil {
				*ms.Cost += cost
			} else if ms.Requests == 1 {
				ms.Cost = floatPtr(cost)
			}
			// Do not display partial sum as a complete amount.
			if s.Cost != nil {
				*s.Cost += cost
			} else if s.Requests == 1 {
				s.Cost = floatPtr(cost)
			}
		}
	}
	for _, s := range stats {
		if s.MissingPrice {
			s.Cost = nil
		}
		for _, m := range modelStats[s.AuthID] {
			s.Models = append(s.Models, *m)
		}
		sort.Slice(s.Models, func(i, j int) bool {
			if s.Models[i].Tokens != s.Models[j].Tokens {
				return s.Models[i].Tokens > s.Models[j].Tokens
			}
			return s.Models[i].Model < s.Models[j].Model
		})
		result.Credentials = append(result.Credentials, *s)
	}
	sort.Slice(result.Credentials, func(i, j int) bool {
		if result.Credentials[i].Total != result.Credentials[j].Total {
			return result.Credentials[i].Total > result.Credentials[j].Total
		}
		return result.Credentials[i].AuthID < result.Credentials[j].AuthID
	})
	return result
}

func shortID(id string) string {
	if len(id) <= 14 {
		return id
	}
	return id[:7] + "..." + id[len(id)-4:]
}

func (e *Engine) refreshPrices(retryFailed bool) {
	client := &http.Client{Timeout: 20 * time.Second}
	e.refreshPricesWith(retryFailed, client.Do)
}

func (e *Engine) refreshPricesWith(retryFailed bool, get func(*http.Request) (*http.Response, error)) {
	// Manual and scheduled retries cannot overlap or overwrite a newer result.
	if !e.priceRefreshMu.TryLock() {
		return
	}
	defer e.priceRefreshMu.Unlock()

	e.mu.Lock()
	if e.priceError != "" {
		if !retryFailed && time.Since(e.priceLastAttempt) < pricingRetryInterval {
			e.mu.Unlock()
			return
		}
	} else if !e.priceUpdated.IsZero() && time.Since(e.priceUpdated) < pricingInterval {
		e.mu.Unlock()
		return
	}
	e.priceLastAttempt = time.Now()
	e.mu.Unlock()

	req, _ := http.NewRequest("GET", "https://models.dev/api.json", nil)
	req.Header.Set("User-Agent", "cpa-mini-usage/0.1")
	resp, err := get(req)
	if err != nil {
		e.setPriceError("Price catalog fetch failed")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		e.setPriceError(fmt.Sprintf("Price catalog HTTP %d", resp.StatusCode))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil || len(raw) >= 32<<20 {
		e.setPriceError("Price catalog is too large or unreadable")
		return
	}
	prices, err := decodePrices(raw)
	if err != nil || len(prices) == 0 {
		e.setPriceError("Price catalog format was not recognized")
		return
	}
	now := time.Now().UTC()
	e.mu.Lock()
	e.prices = prices
	e.priceUpdated = now
	e.priceError = ""
	if e.persistence.Enabled && !e.storageReadFailed {
		b, _ := json.Marshal(map[string]any{"updated": now, "prices": prices})
		if err := writeAtomic(filepath.Join(e.dir, "prices.json"), b); err != nil {
			e.storageError = "Price catalog could not be persisted"
		}
	}
	e.mu.Unlock()
}
func (e *Engine) setPriceError(msg string) { e.mu.Lock(); e.priceError = msg; e.mu.Unlock() }
func decodePrices(raw []byte) (map[string]ModelPrice, error) {
	var data map[string]struct {
		Models map[string]struct {
			Cost struct {
				Input      *float64 `json:"input"`
				Output     *float64 `json:"output"`
				CacheRead  *float64 `json:"cache_read"`
				CacheWrite *float64 `json:"cache_write"`
				Tiers      []struct {
					Input      *float64 `json:"input"`
					Output     *float64 `json:"output"`
					CacheRead  *float64 `json:"cache_read"`
					CacheWrite *float64 `json:"cache_write"`
					Tier       struct {
						Type string `json:"type"`
						Size int64  `json:"size"`
					} `json:"tier"`
				} `json:"tiers"`
			} `json:"cost"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	output := make(map[string]ModelPrice)
	for _, provider := range []string{"openai", "anthropic", "google"} {
		for id, m := range data[provider].Models {
			if m.Cost.Input == nil || m.Cost.Output == nil {
				continue
			}
			price := ModelPrice{Input: *m.Cost.Input, Output: *m.Cost.Output, CacheRead: m.Cost.CacheRead, CacheWrite: m.Cost.CacheWrite}
			for _, tier := range m.Cost.Tiers {
				if tier.Tier.Type != "context" || tier.Tier.Size <= 0 {
					continue
				}
				resolved := PriceTier{Threshold: tier.Tier.Size, Input: price.Input, Output: price.Output, CacheRead: price.CacheRead, CacheWrite: price.CacheWrite}
				if tier.Input != nil {
					resolved.Input = *tier.Input
				}
				if tier.Output != nil {
					resolved.Output = *tier.Output
				}
				if tier.CacheRead != nil {
					resolved.CacheRead = tier.CacheRead
				}
				if tier.CacheWrite != nil {
					resolved.CacheWrite = tier.CacheWrite
				}
				price.ContextTiers = append(price.ContextTiers, resolved)
			}
			sort.SliceStable(price.ContextTiers, func(i, j int) bool { return price.ContextTiers[i].Threshold < price.ContextTiers[j].Threshold })
			if len(price.ContextTiers) > 0 {
				price.ContextTier = &price.ContextTiers[0]
			}
			output[provider+"/"+normalizeModel(id)] = price
		}
	}
	if len(output) == 0 {
		return nil, errors.New("no supported models")
	}
	return output, nil
}

func (e *Engine) canonicalAuth(id string) string {
	if target, ok := e.aliases[id]; ok {
		return target
	}
	return id
}

// Keep provider-native input fields untouched for billing and old stored events.
func inputBreakdown(ev Event) (total, uncached int64) {
	if normalizeProvider(ev.Provider) == "claude" {
		return ev.Input + ev.CacheRead + ev.CacheWrite, ev.Input
	}
	read := min(ev.CacheRead, ev.Input)
	write := min(ev.CacheWrite, ev.Input-read)
	return ev.Input, ev.Input - read - write
}
