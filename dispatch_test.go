package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func managementCall(t *testing.T, method, path, body string) (int, string, string) {
	t.Helper()
	req, _ := json.Marshal(map[string]any{"Method": method, "Path": path, "Body": []byte(body)})
	var env struct {
		OK     bool `json:"ok"`
		Result struct {
			StatusCode int
			Headers    map[string][]string
			Body       string
		} `json:"result"`
	}
	if err := json.Unmarshal(dispatch("management.handle", req), &env); err != nil || !env.OK {
		t.Fatalf("bad envelope: %v %+v", err, env)
	}
	raw, _ := base64.StdEncoding.DecodeString(env.Result.Body)
	return env.Result.StatusCode, env.Result.Headers["Content-Type"][0], string(raw)
}

// The route table must advertise exactly the routes CPA was given before.
func TestManagementRegisterRouteList(t *testing.T) {
	var reg struct {
		Result struct {
			Routes    []map[string]string
			Resources []map[string]string
		} `json:"result"`
	}
	if err := json.Unmarshal(dispatch("management.register", nil), &reg); err != nil {
		t.Fatal(err)
	}
	want := [][2]string{{"GET", "/data"}, {"GET", "/history"}, {"POST", "/refresh"}, {"POST", "/refresh-account"}, {"POST", "/settings"}, {"POST", "/reserve"}, {"POST", "/consume-reset"}, {"POST", "/reset-credits"}, {"POST", "/clear-cooldown"}, {"POST", "/wakeup/config"}, {"POST", "/wakeup/exclude"}, {"POST", "/wakeup/run"}}
	if len(reg.Result.Routes) != len(want) {
		t.Fatalf("routes: %+v", reg.Result.Routes)
	}
	for i, r := range reg.Result.Routes {
		if r["Method"] != want[i][0] || r["Path"] != "/plugins/"+pluginID+want[i][1] {
			t.Fatalf("route %d = %+v, want %v", i, r, want[i])
		}
	}
	if len(reg.Result.Resources) != 1 || reg.Result.Resources[0]["Path"] != "/dashboard" {
		t.Fatalf("resources: %+v", reg.Result.Resources)
	}
}

func TestManagementValidationResponsesUnchanged(t *testing.T) {
	prefix := "/v0/management/plugins/" + pluginID
	cases := []struct {
		method, path, body string
		status             int
		contentType, want  string
	}{
		{"GET", prefix + "/nope", "", 404, "application/json", `{"error":"not_found"}`},
		{"POST", prefix + "/data", "", 404, "application/json", `{"error":"not_found"}`},
		{"POST", prefix + "/refresh-account", "{", 400, "application/json", `{"error":"invalid_auth_id"}`},
		{"POST", prefix + "/reset-credits", "[]", 400, "application/json", `{"error":"invalid_auth_id"}`},
		{"POST", prefix + "/consume-reset", "x", 400, "application/json", `{"error":"invalid_auth_id"}`},
		{"POST", prefix + "/clear-cooldown", "", 400, "application/json", `{"error":"invalid_auth_id"}`},
		{"POST", prefix + "/settings", `{}`, 400, "application/json", `{"error":"invalid_settings"}`},
		{"POST", prefix + "/wakeup/config", "{", 400, "application/json", `{"error":"invalid_wakeup_config"}`},
		{"POST", prefix + "/wakeup/exclude", `{"auth_id":"a"}`, 400, "application/json", `{"error":"invalid_wakeup_config"}`},
		{"POST", prefix + "/wakeup/run", "nope", 400, "application/json", `{"error":"invalid_wakeup_config"}`},
		{"POST", prefix + "/refresh-account", `{"auth_id":"` + strings.Repeat("a", 4100) + `"}`, 400, "application/json", `{"error":"invalid_auth_id"}`},
	}
	for _, c := range cases {
		status, contentType, body := managementCall(t, c.method, c.path, c.body)
		if status != c.status || contentType != c.contentType || body != c.want {
			t.Fatalf("%s %s %q: got %d %s %s", c.method, c.path, c.body, status, contentType, body)
		}
	}
	if status, contentType, _ := managementCall(t, "GET", "/v0/management/resource/plugins/"+pluginID+"/dashboard", ""); status != 200 || contentType != "text/html; charset=utf-8" {
		t.Fatalf("dashboard: %d %s", status, contentType)
	}
}

func TestQuiesceIdlesUntilReregistered(t *testing.T) {
	initOnce.Do(func() {})
	var env struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(dispatch("plugin.quiesce", nil), &env); err != nil || !env.OK {
		t.Fatalf("quiesce must succeed (CPA otherwise treats it as unsupported): %v", err)
	}
	if !tracker.quiesced.Load() {
		t.Fatal("tracker not quiesced")
	}
	dispatch("plugin.register", []byte(`{}`)) // Host rollback re-registers the old instance.
	if tracker.quiesced.Load() {
		t.Fatal("register must resume background work")
	}
}

func TestDecodeHostResponseEnvelope(t *testing.T) {
	if v, err := decodeHostResponse("host.auth.get", []byte(`{"ok":true,"result":{"id":"a"}}`)); err != nil || v.(map[string]any)["id"] != "a" {
		t.Fatalf("ok envelope: %v %v", v, err)
	}
	_, err := decodeHostResponse("host.model.execute", []byte(`{"ok":false,"error":{"code":"x","message":"boom","status_code":429}}`))
	rpcErr, ok := err.(*hostRPCError)
	if !ok || rpcErr.Code != "x" || rpcErr.Detail != "boom" || rpcErr.StatusCode != 429 {
		t.Fatalf("error envelope: %#v", err)
	}
	if v, err := decodeHostResponse("host.auth.list", []byte(`{"ok":true,"result":[],"next":"p2"}`)); err != nil {
		t.Fatal(err)
	} else if _, partial := v.(discoveryOnlyAuthList); !partial {
		t.Fatalf("non-canonical auth list must be discovery-only: %#v", v)
	}
	if _, err := hostRPC("host.auth.list", map[string]any{}); err == nil {
		t.Fatal("no host in tests: call must fail")
	}
}
