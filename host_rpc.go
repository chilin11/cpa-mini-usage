package main

import (
	"encoding/json"
	"fmt"
)

type hostRPCError struct {
	Method     string
	Code       string
	Detail     string
	StatusCode int
}

func (e *hostRPCError) Error() string {
	return fmt.Sprintf("host callback %s rejected request", e.Method)
}

// hostRPC calls a host callback and unwraps the {ok,result,error} envelope.
func hostRPC(name string, arg any) (any, error) {
	data, err := json.Marshal(arg)
	if err != nil {
		return nil, err
	}
	raw, code, ok := hostCall(name, data)
	if !ok {
		return nil, fmt.Errorf("host callbacks unavailable")
	}
	if code != 0 {
		return nil, fmt.Errorf("host callback %s failed (code %d)", name, code)
	}
	return decodeHostResponse(name, raw)
}

func decodeHostResponse(name string, raw []byte) (any, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("invalid host response: %w", err)
	}
	if m, ok := v.(map[string]any); ok {
		if okv, present := m["ok"].(bool); present {
			if !okv {
				rpcErr := &hostRPCError{Method: name}
				if errObj, ok := m["error"].(map[string]any); ok {
					rpcErr.Code = str(errObj, "code", "Code")
					rpcErr.Detail = str(errObj, "message", "Message")
					rpcErr.StatusCode = int(number(errObj, "status_code", "StatusCode", "statusCode", "status"))
				}
				return nil, rpcErr
			}
			if name == "host.auth.list" && len(m) != 2 {
				// Only the official {ok:true,result:...} envelope vouches for
				// completeness. Do not lose an outer error or pagination marker.
				return discoveryOnlyAuthList{m["result"]}, nil
			}
			return m["result"], nil
		}
	}
	if name == "host.auth.list" {
		return discoveryOnlyAuthList{v}, nil
	}
	return v, nil
}
