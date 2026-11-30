package provider

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestQoderSSEBillingDetectionPreservesCompletion(t *testing.T) {
	for _, body := range []string{
		`{"choices":[{"delta":{"content":"insufficient evidence of arrears"}}]}`,
		`{"choices":[{"delta":{"reasoning_content":"check pricingUrl first"}}]}`,
		`{"choices":[{"delta":{"content":"func checkStatus() { if isQueued { return } }"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"code\":\"110\",\"pricingUrl\":\"test\"}"}}]}}]}`,
	} {
		t.Run(body, func(t *testing.T) {
			envelope, err := json.Marshal(map[string]any{"statusCodeValue": 200, "body": body})
			if err != nil {
				t.Fatal(err)
			}
			data, done := UnwrapQoderSSELine("data: "+string(envelope), "qoder/auto")
			if done || data != body {
				t.Fatalf("completion was changed: done=%t data=%s", done, data)
			}
		})
	}
}

func TestQoderSSEBillingErrorsAreTerminal(t *testing.T) {
	for _, body := range []string{
		`{"code":"110","message":"quota exhausted"}`,
		`{"code": 112, "message":"quota exhausted"}`,
		`{"error":{"message":"insufficient balance"}}`,
		`{"message":"account in arrears"}`,
		`{"pricingUrl":"https://example.com/pricing"}`,
	} {
		t.Run(body, func(t *testing.T) {
			envelope, err := json.Marshal(map[string]any{"statusCodeValue": 200, "body": body})
			if err != nil {
				t.Fatal(err)
			}
			data, done := UnwrapQoderSSELine("data: "+string(envelope), "qoder/auto")
			var result struct {
				Error struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(data), &result); err != nil || !done || result.Error.Code != 403 {
				t.Fatalf("expected terminal billing error: done=%t data=%s err=%v", done, data, err)
			}
		})
	}
}

func TestQoderSSEQueueingFramesAreSkipped(t *testing.T) {
	// Test various shapes of the upstream isQueued / 10605 queueing handshake frames
	cases := []struct {
		body      string
		wantRetry int
	}{
		{`{"code":"403","message":"{\"code\":\"10605\",\"message\":\"{\\\"isQueued\\\":true,\\\"modelKey\\\":\\\"dfmodel\\\",\\\"queueCount\\\":0,\\\"retryAfterSeconds\\\":7}\"}"}`, 7},
		{`{"isQueued":true,"modelKey":"dfmodel","queueCount":0}`, DefaultQoderQueueRetrySeconds},
		{`{"code":"10605","isQueued":true,"message":"queued"}`, DefaultQoderQueueRetrySeconds},
	}

	for _, tc := range cases {
		t.Run(tc.body, func(t *testing.T) {
			for _, status := range []int{200, 403} {
				envelope, err := json.Marshal(map[string]any{"statusCodeValue": status, "body": tc.body})
				if err != nil {
					t.Fatal(err)
				}
				line := "data: " + string(envelope)

				// UnwrapQoderSSELine must swallow the control frame.
				if data, done := UnwrapQoderSSELine(line, "qoder/auto"); done || data != "" {
					t.Fatalf("queueing frame should return done=false and data=\"\": got done=%t data=%s (status=%d)", done, data, status)
				}

				// The retry hint drives the transparent polling backoff.
				sig := ExtractQoderQueueSignalFromLine(line)
				if !sig.Queued {
					t.Fatalf("expected queue detection for status=%d", status)
				}
				if sig.RetryAfterSec != tc.wantRetry {
					t.Errorf("retryAfterSeconds = %d, want %d", sig.RetryAfterSec, tc.wantRetry)
				}
				if sig.PlanRefusal() {
					t.Errorf("envelope without serviceAvailable=false must not read as a plan refusal: %s", tc.body)
				}
			}
		})
	}
}

func TestQoderSSEErrorIsProtocolErrorNotCompletion(t *testing.T) {
	for _, line := range []string{
		`data: {"statusCodeValue":429,"body":"rate limited"}`,
		`data: {"statusCodeValue":200,"body":"{\"error\":{\"message\":\"failed\"}}"}`,
		`data: {broken}`,
		`data: {"statusCodeValue":200,"body":"broken"}`,
	} {
		t.Run(line, func(t *testing.T) {
			data, done := UnwrapQoderSSELine(line, "qoder/auto")
			var result map[string]json.RawMessage
			if err := json.Unmarshal([]byte(data), &result); err != nil || !done || len(result["error"]) == 0 || result["choices"] != nil {
				t.Errorf("expected terminal protocol error, got done=%t data=%q err=%v", done, data, err)
			}
		})
	}
	for _, line := range []string{"data: [DONE]", `data: {"statusCodeValue":200,"body":"[DONE]"}`} {
		data, done := UnwrapQoderSSELine(line, "qoder/auto")
		if !done || data != "" {
			t.Errorf("normal DONE must not carry error data: done=%t data=%q", done, data)
		}
	}
}

// qoderNestedEnvelope reproduces the upstream triple nesting measured on
// production 2026-11-20: the queue object sits inside a stringified
// {"code":"10605",…,"subCode":…}, itself inside {"code":"403","message":…}.
func qoderNestedEnvelope(t *testing.T, inner map[string]any) string {
	t.Helper()
	innerJSON, err := json.Marshal(inner)
	if err != nil {
		t.Fatal(err)
	}
	mid, err := json.Marshal(map[string]any{"code": "10605", "message": string(innerJSON), "subCode": "RESOURCE_LIMIT"})
	if err != nil {
		t.Fatal(err)
	}
	outer, err := json.Marshal(map[string]any{"code": "403", "message": string(mid)})
	if err != nil {
		t.Fatal(err)
	}
	return string(outer)
}

func TestQoderQueueSignalSeparatesPlanRefusalFromCongestion(t *testing.T) {
	refusal := qoderNestedEnvelope(t, map[string]any{
		"isQueued": true, "modelKey": "qmodel_latest", "queueCount": 0, "queueType": "p2",
		"retryAfterSeconds": 26, "serviceAvailable": false, "subCode": "RESOURCE_LIMIT", "waitTime": 26,
	})
	congestion := qoderNestedEnvelope(t, map[string]any{
		"isQueued": true, "modelKey": "auto", "queueCount": 1, "queueType": "p4",
		"retryAfterSeconds": 60, "serviceAvailable": true, "subCode": "RESOURCE_LIMIT", "waitTime": 60,
	})

	sig := ExtractQoderQueueSignal(refusal)
	if !sig.Queued || !sig.PlanRefusal() {
		t.Fatalf("serviceAvailable=false must decode as queued plan refusal: %+v", sig)
	}
	if sig.RetryAfterSec != 26 || sig.SubCode != "RESOURCE_LIMIT" {
		t.Errorf("decoded fields = %d/%q, want 26/RESOURCE_LIMIT", sig.RetryAfterSec, sig.SubCode)
	}
	if sig.QueueType != "p2" || sig.QueueCount != 0 {
		t.Errorf("decoded queue metadata = %q/%d, want p2/0", sig.QueueType, sig.QueueCount)
	}

	sig = ExtractQoderQueueSignal(congestion)
	if !sig.Queued {
		t.Fatal("congestion frame must stay queued")
	}
	if sig.PlanRefusal() {
		t.Fatal("a moving lane (serviceAvailable=true) keeps wait semantics even under subCode RESOURCE_LIMIT")
	}
	if sig.QueueType != "p4" || sig.QueueCount != 1 {
		t.Errorf("decoded queue metadata = %q/%d, want p4/1", sig.QueueType, sig.QueueCount)
	}

	envelope, err := json.Marshal(map[string]any{"statusCodeValue": 403, "body": refusal})
	if err != nil {
		t.Fatal(err)
	}
	if sig := ExtractQoderQueueSignalFromLine("data: " + string(envelope)); !sig.PlanRefusal() {
		t.Fatalf("SSE line form must decode identically: %+v", sig)
	}
}

func decodeQoderTestBody(t *testing.T, encoded []byte) map[string]any {
	t.Helper()
	rev := make(map[byte]byte, len(qoderCustomAlphabet)+1)
	for i := range len(qoderCustomAlphabet) {
		rev[qoderCustomAlphabet[i]] = qoderStdAlphabet[i]
	}
	rev['$'] = '='
	buf := make([]byte, len(encoded))
	for i, c := range encoded {
		if b, ok := rev[c]; ok {
			buf[i] = b
		} else {
			buf[i] = c
		}
	}
	s := string(buf)
	n := len(s)
	a := n / 3
	std := s[n-a:] + s[a:n-a] + s[:a]
	plain, err := base64.StdEncoding.DecodeString(std)
	if err != nil {
		t.Fatalf("base64 decode failed: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(plain, &out); err != nil {
		t.Fatalf("json unmarshal failed: %v", err)
	}
	return out
}

func TestBuildQoderRequestBodyPreservesSourceAndTracksRetry(t *testing.T) {
	SeedQoderCatalogForTest("user-preserve-source", map[string]map[string]any{
		"gmodel_latest": {
			"name":              "GLM-5.4",
			"source":            "system",
			"max_output_tokens": 16384,
			"is_reasoning":      true,
		},
	})
	creds := QoderCosyCreds{ProviderID: "qoder", UserID: "user-preserve-source", AuthToken: "dt-test"}
	reqBody := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}

	encoded, key, modelSource, err := BuildQoderRequestBody("qoder/gmodel_latest", reqBody, creds, nil, "req-fixed-123", true)
	if err != nil {
		t.Fatalf("BuildQoderRequestBody failed: %v", err)
	}
	if key != "gmodel_latest" || modelSource != "system" {
		t.Fatalf("got key=%q modelSource=%q, want gmodel_latest/system", key, modelSource)
	}

	payload := decodeQoderTestBody(t, encoded)
	if payload["request_id"] != "req-fixed-123" {
		t.Errorf("request_id = %v, want req-fixed-123", payload["request_id"])
	}
	if payload["is_retry"] != true {
		t.Errorf("is_retry = %v, want true", payload["is_retry"])
	}
	mc, ok := payload["model_config"].(map[string]any)
	if !ok {
		t.Fatalf("missing model_config in payload: %+v", payload)
	}
	if mc["source"] != "system" {
		t.Errorf("model_config.source = %v, want system", mc["source"])
	}
	if mc["key"] != "gmodel_latest" {
		t.Errorf("model_config.key = %v, want gmodel_latest", mc["key"])
	}
}

func TestBuildQoderRequestBodyRegionalSessionType(t *testing.T) {
	catalog := map[string]map[string]any{
		"qmodel_latest": {
			"name":              "qmodel_latest",
			"source":            "system",
			"max_output_tokens": 32768,
			"is_reasoning":      true,
		},
	}
	SeedQoderCatalogForProviderTest("qoder-cn", "user-cn-session", catalog)
	SeedQoderCatalogForProviderTest("qoder", "user-intl-session", catalog)

	reqBody := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "ping"}},
	}

	encodedCN, keyCN, _, err := BuildQoderRequestBody("qoder-cn/qmodel_latest", reqBody, QoderCosyCreds{
		ProviderID: "qoder-cn", UserID: "user-cn-session", AuthToken: "dt-cn",
	}, nil, "req-cn", false)
	if err != nil {
		t.Fatalf("qoder-cn BuildQoderRequestBody failed: %v", err)
	}
	if keyCN != "qmodel_latest" {
		t.Errorf("qoder-cn key = %q, want qmodel_latest", keyCN)
	}
	payloadCN := decodeQoderTestBody(t, encodedCN)
	if payloadCN["session_type"] != "qoderclicn" {
		t.Errorf("qoder-cn session_type = %v, want qoderclicn", payloadCN["session_type"])
	}

	encodedIntl, keyIntl, _, err := BuildQoderRequestBody("qoder/qmodel_latest", reqBody, QoderCosyCreds{
		ProviderID: "qoder", UserID: "user-intl-session", AuthToken: "dt-intl",
	}, nil, "req-intl", false)
	if err != nil {
		t.Fatalf("qoder BuildQoderRequestBody failed: %v", err)
	}
	if keyIntl != "qmodel_latest" {
		t.Errorf("qoder key = %q, want qmodel_latest", keyIntl)
	}
	payloadIntl := decodeQoderTestBody(t, encodedIntl)
	if payloadIntl["session_type"] != "qodercli" {
		t.Errorf("qoder session_type = %v, want qodercli", payloadIntl["session_type"])
	}
}

func TestBuildQoderRequestBodyThinkingAndEffortMapping(t *testing.T) {
	SeedQoderCatalogForProviderTest("qoder-cn", "user-thinking", map[string]map[string]any{
		"qmodel_latest": {
			"name":              "qmodel_latest",
			"source":            "system",
			"max_output_tokens": 32768,
			"is_reasoning":      true,
		},
		"dfmodel": {
			"name":              "dfmodel",
			"source":            "system",
			"max_output_tokens": 32768,
			"is_reasoning":      false,
			"thinking_config": map[string]any{
				"enabled": map[string]any{
					"is_default": true,
					"efforts": map[string]any{
						"high": map[string]any{"is_default": true},
						"max":  map[string]any{},
					},
				},
			},
		},
	})
	creds := QoderCosyCreds{ProviderID: "qoder-cn", UserID: "user-thinking", AuthToken: "dt-thinking"}

	tests := []struct {
		name            string
		model           string
		extraBody       map[string]any
		wantReasoning   bool
		wantEnableSet   bool
		wantEnableVal   bool
		wantEffortSet   bool
		wantEffortVal   string
		wantBudgetSet   bool
		wantBudgetVal   float64
		wantPreserveSet bool
		wantPreserveVal bool
		wantTemperature float64
	}{
		{
			name:          "reasoning_effort_low",
			model:         "qoder-cn/qmodel_latest",
			extraBody:     map[string]any{"reasoning_effort": "low"},
			wantReasoning: true,
			wantEnableSet: true,
			wantEnableVal: true,
			wantEffortSet: true,
			wantEffortVal: "low",
		},
		{
			name:          "reasoning_effort_medium",
			model:         "qoder-cn/qmodel_latest",
			extraBody:     map[string]any{"reasoning_effort": "medium"},
			wantReasoning: true,
			wantEnableSet: true,
			wantEnableVal: true,
			wantEffortSet: true,
			wantEffortVal: "medium",
		},
		{
			name:          "reasoning_effort_high",
			model:         "qoder-cn/qmodel_latest",
			extraBody:     map[string]any{"reasoning_effort": "high"},
			wantReasoning: true,
			wantEnableSet: true,
			wantEnableVal: true,
			wantEffortSet: true,
			wantEffortVal: "high",
		},
		{
			name:          "reasoning_effort_xhigh",
			model:         "qoder-cn/qmodel_latest",
			extraBody:     map[string]any{"reasoning_effort": "xhigh"},
			wantReasoning: true,
			wantEnableSet: true,
			wantEnableVal: true,
			wantEffortSet: true,
			wantEffortVal: "xhigh",
		},
		{
			name:          "reasoning_effort_none_disables",
			model:         "qoder-cn/qmodel_latest",
			extraBody:     map[string]any{"reasoning_effort": "none"},
			wantReasoning: false,
			wantEnableSet: true,
			wantEnableVal: false,
			wantEffortSet: true,
			wantEffortVal: "none",
		},
		{
			name:          "reasoning_effort_off_disables",
			model:         "qoder-cn/qmodel_latest",
			extraBody:     map[string]any{"reasoning_effort": "off"},
			wantReasoning: false,
			wantEnableSet: true,
			wantEnableVal: false,
			wantEffortSet: true,
			wantEffortVal: "none",
		},
		{
			name:          "reasoning_effort_adaptive_uses_catalog_default",
			model:         "qoder-cn/dfmodel",
			extraBody:     map[string]any{"reasoning_effort": "adaptive"},
			wantReasoning: true,
			wantEnableSet: true,
			wantEnableVal: true,
			wantEffortSet: true,
			wantEffortVal: "high",
		},
		{
			name:          "nested_reasoning_object",
			model:         "qoder-cn/qmodel_latest",
			extraBody:     map[string]any{"reasoning": map[string]any{"effort": "high"}},
			wantReasoning: true,
			wantEnableSet: true,
			wantEnableVal: true,
			wantEffortSet: true,
			wantEffortVal: "high",
		},
		{
			name:            "anthropic_thinking_enabled_budget_and_sampling",
			model:           "qoder-cn/qmodel_latest",
			extraBody:       map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": 32000}, "preserve_thinking": true, "temperature": 0.4},
			wantReasoning:   true,
			wantEnableSet:   true,
			wantEnableVal:   true,
			wantEffortSet:   true,
			wantEffortVal:   "xhigh",
			wantBudgetSet:   true,
			wantBudgetVal:   32000,
			wantPreserveSet: true,
			wantPreserveVal: true,
			wantTemperature: 0.4,
		},
		{
			name:          "anthropic_thinking_disabled",
			model:         "qoder-cn/qmodel_latest",
			extraBody:     map[string]any{"thinking": map[string]any{"type": "disabled"}},
			wantReasoning: false,
			wantEnableSet: true,
			wantEnableVal: false,
			wantEffortSet: true,
			wantEffortVal: "none",
		},
		{
			name:          "catalog_thinking_config_default_overrides_false_flag",
			model:         "qoder-cn/dfmodel",
			extraBody:     nil,
			wantReasoning: true,
			wantEnableSet: true,
			wantEnableVal: true,
			wantEffortSet: true,
			wantEffortVal: "high",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reqBody := map[string]any{
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			}
			for k, v := range tc.extraBody {
				reqBody[k] = v
			}

			encoded, _, _, err := BuildQoderRequestBody(tc.model, reqBody, creds, nil, "req-test", false)
			if err != nil {
				t.Fatalf("BuildQoderRequestBody failed: %v", err)
			}
			payload := decodeQoderTestBody(t, encoded)

			mc, ok := payload["model_config"].(map[string]any)
			if !ok {
				t.Fatalf("missing model_config: %+v", payload)
			}
			if mc["source"] != "system" {
				t.Errorf("model_config.source = %v, want system", mc["source"])
			}
			if mc["is_reasoning"] != tc.wantReasoning {
				t.Errorf("model_config.is_reasoning = %v, want %v", mc["is_reasoning"], tc.wantReasoning)
			}

			extraMC := payload["chat_context"].(map[string]any)["extra"].(map[string]any)["modelConfig"].(map[string]any)
			if extraMC["is_reasoning"] != tc.wantReasoning {
				t.Errorf("chat_context.extra.modelConfig.is_reasoning = %v, want %v", extraMC["is_reasoning"], tc.wantReasoning)
			}

			params, ok := payload["parameters"].(map[string]any)
			if !ok {
				t.Fatalf("missing parameters: %+v", payload)
			}
			if gotEn, hasEn := params["enable_thinking"]; hasEn != tc.wantEnableSet || (tc.wantEnableSet && gotEn != tc.wantEnableVal) {
				t.Errorf("parameters.enable_thinking = (%v, %v), want (%v, %v)", gotEn, hasEn, tc.wantEnableVal, tc.wantEnableSet)
			}
			if gotEff, hasEff := params["reasoning_effort"]; hasEff != tc.wantEffortSet || (tc.wantEffortSet && gotEff != tc.wantEffortVal) {
				t.Errorf("parameters.reasoning_effort = (%v, %v), want (%v, %v)", gotEff, hasEff, tc.wantEffortVal, tc.wantEffortSet)
			}
			if gotBud, hasBud := params["reasoning_budget_tokens"]; hasBud != tc.wantBudgetSet || (tc.wantBudgetSet && gotBud != tc.wantBudgetVal) {
				t.Errorf("parameters.reasoning_budget_tokens = (%v, %v), want (%v, %v)", gotBud, hasBud, tc.wantBudgetVal, tc.wantBudgetSet)
			}
			if tc.wantPreserveSet {
				if gotP, hasP := params["preserve_thinking"]; !hasP || gotP != tc.wantPreserveVal {
					t.Errorf("parameters.preserve_thinking = (%v, %v), want (%v, true)", gotP, hasP, tc.wantPreserveVal)
				}
			}
			if tc.wantTemperature > 0 && params["temperature"] != tc.wantTemperature {
				t.Errorf("parameters.temperature = %v, want %v", params["temperature"], tc.wantTemperature)
			}
		})
	}
}

func TestUnwrapQoderSSELineControlFrames(t *testing.T) {
	tests := []struct {
		name     string
		line     string
		wantData string
		wantDone bool
	}{
		{name: "not_exceed_quota_bare", line: "data: [NOT_EXCEED_QUOTA]", wantData: "", wantDone: false},
		{name: "exceed_quota_bare", line: "data: [EXCEED_QUOTA]:1", wantData: "", wantDone: false},
		{name: "notifications_bare", line: `data: [NOTIFICATIONS]#{"notifications":[]}`, wantData: "", wantDone: false},
		{name: "not_exceed_quota_enveloped", line: `data: {"statusCodeValue":200,"body":"[NOT_EXCEED_QUOTA]"}`, wantData: "", wantDone: false},
		{name: "exceed_quota_enveloped", line: `data: {"statusCodeValue":200,"body":"[EXCEED_QUOTA]:1"}`, wantData: "", wantDone: false},
		{name: "notifications_enveloped", line: `data: {"statusCodeValue":200,"body":"[NOTIFICATIONS]#{\"notifications\":[]}"}`, wantData: "", wantDone: false},
		{name: "done", line: "data: [DONE]", wantData: "", wantDone: true},
		{name: "valid_enveloped_chunk", line: `data: {"statusCodeValue":200,"body":"{\"id\":\"1\",\"choices\":[]}"}`, wantData: `{"id":"1","choices":[]}`, wantDone: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, done := UnwrapQoderSSELine(tc.line, "")
			if data != tc.wantData || done != tc.wantDone {
				t.Errorf("UnwrapQoderSSELine(%q) = (%q, %v), want (%q, %v)", tc.line, data, done, tc.wantData, tc.wantDone)
			}
		})
	}
}

func TestQoderCatalogModelsDetectsThinkingConfig(t *testing.T) {
	SeedQoderCatalogForProviderTest("qoder-cn", "user-cat-tc", map[string]map[string]any{
		"dfmodel": {
			"name":              "dfmodel",
			"source":            "system",
			"max_output_tokens": 32768,
			"is_reasoning":      false,
			"thinking_config": map[string]any{
				"enabled": map[string]any{"is_default": true},
			},
		},
		"plain_model": {
			"name":              "PlainModel",
			"source":            "system",
			"max_output_tokens": 8192,
			"is_reasoning":      false,
		},
	})

	models := QoderCatalogModels(QoderCosyCreds{ProviderID: "qoder-cn", UserID: "user-cat-tc"}, nil, false)
	if len(models) != 2 {
		t.Fatalf("got %d models, want 2", len(models))
	}
	byID := make(map[string][]string, len(models))
	for _, m := range models {
		byID[m.ID] = m.Capabilities
	}

	hasReasoning := func(caps []string) bool {
		for _, c := range caps {
			if c == "reasoning" {
				return true
			}
		}
		return false
	}

	if !hasReasoning(byID["dfmodel"]) {
		t.Errorf("dfmodel capabilities = %v, want reasoning included", byID["dfmodel"])
	}
	if hasReasoning(byID["plain_model"]) {
		t.Errorf("plain_model capabilities = %v, must not include reasoning", byID["plain_model"])
	}
}

func TestQoderNormalizeMessages_HoistsDeveloperRole(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "Base rule"},
			map[string]any{"role": "developer", "content": "Dev rule"},
			map[string]any{"role": "user", "content": "Hello"},
		},
	}
	msgs, sys := qoderNormalizeMessages(body)
	if sys != "Base rule\n\nDev rule" {
		t.Fatalf("expected system+developer hoisted into systemText, got %q", sys)
	}
	if len(msgs) != 1 || msgs[0]["role"] != "user" {
		t.Fatalf("expected only user message remaining, got %+v", msgs)
	}
}
