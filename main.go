package main

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"sync"
)

const pluginID = "cpa-mini-usage"
const pluginVersion = "0.1.57"

var initOnce sync.Once
var tracker = newEngine()

func main() {}

func dispatch(method string, body []byte) []byte {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		initOnce.Do(func() { tracker.start() })
		// A host rollback re-registers a quiesced instance; resume its loops.
		tracker.resume()
		return okEnvelope(map[string]any{
			"schema_version": 2,
			"metadata": map[string]string{
				"Name": "CPA Mini Usage", "Version": pluginVersion, "Author": "CPA Mini Usage Contributors",
				"GitHubRepository": "https://github.com/chilin11/cpa-mini-usage",
			},
			"capabilities": map[string]bool{"scheduler": true, "scheduler_across_priorities": true, "usage_plugin": true, "management_api": true},
		})
	case "plugin.quiesce":
		// Hot replacement: stop background schedulers (quota polling, Cron
		// wakeups, compaction) so the outgoing instance cannot act alongside
		// its successor. Usage capture and management requests keep working.
		tracker.quiesce()
		return okEnvelope(map[string]any{})
	case "management.register":
		routes := make([]map[string]string, 0, len(managementRoutes))
		for _, r := range managementRoutes {
			routes = append(routes, map[string]string{"Method": r.method, "Path": "/plugins/" + pluginID + r.suffix})
		}
		return okEnvelope(map[string]any{
			"Routes": routes,
			"Resources": []map[string]string{
				{"Path": "/dashboard", "Menu": "Mini Usage", "Description": "Quotas and credential usage"},
			},
		})
	case "management.handle":
		var req managementRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return errorEnvelope("bad_request", "invalid request")
		}
		return okEnvelope(handleManagement(req))
	case "scheduler.pick":
		return tracker.reservePick(body)
	case "usage.handle":
		tracker.capture(body)
		return okEnvelope(map[string]any{})
	default:
		return errorEnvelope("unknown_method", "unsupported plugin method")
	}
}

type managementRequest struct {
	Method string
	Path   string
	Query  url.Values
	Body   []byte
}

type managementRoute struct {
	method string
	suffix string // Path after /plugins/<id>; the host prefixes /v0/management.
	handle func(managementRequest) map[string]any
}

// Registration order is the order advertised to CPA in management.register.
var managementRoutes = []managementRoute{
	{"GET", "/data", handleData},
	{"GET", "/history", handleHistory},
	{"POST", "/refresh", handleRefresh},
	{"POST", "/refresh-account", handleRefreshAccount},
	{"POST", "/settings", handleSettings},
	{"POST", "/reserve", handleReserve},
	{"POST", "/consume-reset", handleConsumeReset},
	{"POST", "/reset-credits", handleResetCredits},
	{"POST", "/clear-cooldown", handleClearCooldown},
	{"POST", "/wakeup/config", handleWakeupConfig},
	{"POST", "/wakeup/exclude", handleWakeupExclude},
	{"POST", "/wakeup/run", handleWakeupRun},
}

func handleManagement(req managementRequest) map[string]any {
	if req.Method == "GET" && strings.HasSuffix(req.Path, "/dashboard") && strings.Contains(req.Path, "/resource/plugins/") {
		return httpResponse(200, "text/html; charset=utf-8", []byte(dashboardHTML))
	}
	for _, r := range managementRoutes {
		if req.Method == r.method && strings.HasSuffix(req.Path, "/"+pluginID+r.suffix) {
			return r.handle(req)
		}
	}
	return staticError(404, "not_found")
}

const smallBodyLimit = 4096

// decodeBody accepts a bounded JSON body. allowEmpty treats a blank body as {}.
func decodeBody[T any](body []byte, limit int, allowEmpty bool) (T, bool) {
	var v T
	if len(body) > limit {
		return v, false
	}
	if allowEmpty && len(strings.TrimSpace(string(body))) == 0 {
		return v, true
	}
	return v, json.Unmarshal(body, &v) == nil
}

func staticError(status int, code string) map[string]any {
	return httpResponse(status, "application/json", []byte(`{"error":"`+code+`"}`))
}

func jsonResponse(status int, v any) map[string]any {
	body, _ := json.Marshal(v)
	return httpResponse(status, "application/json; charset=utf-8", body)
}

// resultResponse reports failure as {"error":failure}, otherwise the result.
func resultResponse(status int, failure string, result any) map[string]any {
	if failure != "" {
		return jsonResponse(status, map[string]any{"error": failure})
	}
	return jsonResponse(status, result)
}

type authIDInput struct {
	AuthID string `json:"auth_id"`
}

func handleData(managementRequest) map[string]any {
	if tracker.syncAuthStatus(hostRPC) {
		tracker.kickFullRefresh()
	}
	data, err := json.Marshal(tracker.snapshot())
	if err != nil {
		return staticError(500, "snapshot_encoding_failed")
	}
	return httpResponse(200, "application/json; charset=utf-8", data)
}

func handleHistory(req managementRequest) map[string]any {
	query, err := parseHistoryQuery(req.Query)
	if err != nil {
		return staticError(400, "invalid_history_query")
	}
	page, status, failure := tracker.history(query)
	if failure != "" {
		return jsonResponse(status, map[string]string{"error": failure})
	}
	data, err := json.Marshal(page)
	if err != nil {
		return httpResponse(500, "application/json; charset=utf-8", []byte(`{"error":"history_encoding_failed"}`))
	}
	return httpResponse(status, "application/json; charset=utf-8", data)
}

func handleRefresh(managementRequest) map[string]any {
	previous, accepted := tracker.kickFullRefresh()
	if !accepted {
		return staticError(409, "refresh_busy")
	}
	// The toolbar refresh also lets a failed price fetch recover immediately,
	// without reloading a healthy catalog or blocking the quota refresh.
	go tracker.refreshPrices(true)
	return jsonResponse(202, map[string]any{"status": "refreshing", "quota_refresh_finished_at": previous})
}

func handleRefreshAccount(req managementRequest) map[string]any {
	input, ok := decodeBody[authIDInput](req.Body, smallBodyLimit, false)
	if !ok {
		return staticError(400, "invalid_auth_id")
	}
	status, previous, failure := tracker.kickAccountRefresh(input.AuthID)
	return resultResponse(status, failure, map[string]any{"status": "refreshing", "auth_id": input.AuthID, "refresh_finished_at": previous})
}

func handleResetCredits(req managementRequest) map[string]any {
	input, ok := decodeBody[authIDInput](req.Body, smallBodyLimit, false)
	if !ok {
		return staticError(400, "invalid_auth_id")
	}
	status, list, failure := tracker.listResetCredits(input.AuthID)
	return resultResponse(status, failure, list)
}

func handleConsumeReset(req managementRequest) map[string]any {
	input, ok := decodeBody[struct {
		AuthID            string `json:"auth_id"`
		RedeemRequestID   string `json:"redeem_request_id"`
		CreditID          string `json:"credit_id"`
		ConfirmationToken string `json:"confirmation_token"`
	}](req.Body, smallBodyLimit, false)
	if !ok {
		return staticError(400, "invalid_auth_id")
	}
	status, result, failure := tracker.consumeReset(input.AuthID, input.RedeemRequestID, input.CreditID, input.ConfirmationToken)
	return resultResponse(status, failure, result)
}

func handleClearCooldown(req managementRequest) map[string]any {
	input, ok := decodeBody[authIDInput](req.Body, smallBodyLimit, false)
	if !ok {
		return staticError(400, "invalid_auth_id")
	}
	status, result, failure := tracker.clearAccountCooldown(input.AuthID)
	return resultResponse(status, failure, result)
}

func handleSettings(req managementRequest) map[string]any {
	input, ok := decodeBody[struct {
		PersistenceEnabled *bool `json:"persistence_enabled"`
	}](req.Body, smallBodyLimit, false)
	if !ok || input.PersistenceEnabled == nil {
		return staticError(400, "invalid_settings")
	}
	settings, err := tracker.setPersistence(*input.PersistenceEnabled)
	if err != nil {
		return staticError(500, "storage_write_failed")
	}
	return jsonResponse(200, map[string]any{"persistence": settings})
}

func handleWakeupConfig(req managementRequest) map[string]any {
	input, ok := decodeBody[WakeupConfig](req.Body, 128*1024, false)
	if !ok {
		return staticError(400, "invalid_wakeup_config")
	}
	state, status, failure := tracker.setWakeupConfig(input)
	return resultResponse(status, failure, map[string]any{"wakeup": state})
}

func handleWakeupExclude(req managementRequest) map[string]any {
	input, ok := decodeBody[struct {
		AuthID   string `json:"auth_id"`
		Excluded *bool  `json:"excluded"`
	}](req.Body, smallBodyLimit, false)
	if !ok || input.Excluded == nil {
		return staticError(400, "invalid_wakeup_config")
	}
	state, status, failure := tracker.setWakeupExcluded(input.AuthID, *input.Excluded)
	return resultResponse(status, failure, map[string]any{"wakeup": state})
}

func handleWakeupRun(req managementRequest) map[string]any {
	input, ok := decodeBody[struct {
		AuthID string `json:"auth_id"`
		Force  bool   `json:"force"`
	}](req.Body, smallBodyLimit, true)
	if !ok {
		return staticError(400, "invalid_wakeup_config")
	}
	status, accepted, failure := tracker.kickWakeupRun(input.AuthID, input.Force)
	result := map[string]any{"status": "running", "last_run_finished_at": accepted.LastRunFinished}
	if input.AuthID != "" {
		result["auth_id"] = input.AuthID
		result["account_result_at"] = accepted.AccountResultAt
	}
	return resultResponse(status, failure, result)
}

func httpResponse(status int, contentType string, body []byte) map[string]any {
	return map[string]any{
		"StatusCode": status,
		"Headers": map[string][]string{
			"Content-Type": {contentType}, "Cache-Control": {"no-store"},
			"X-Content-Type-Options":  {"nosniff"},
			"Content-Security-Policy": {"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"},
		},
		"Body": base64.StdEncoding.EncodeToString(body),
	}
}

func okEnvelope(v any) []byte {
	b, _ := json.Marshal(map[string]any{"ok": true, "result": v})
	return b
}
func errorEnvelope(code, msg string) []byte {
	b, _ := json.Marshal(map[string]any{"ok": false, "error": map[string]string{"code": code, "message": msg}})
	return b
}
