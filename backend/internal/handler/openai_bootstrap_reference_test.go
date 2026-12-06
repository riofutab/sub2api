package handler

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Frozen implementation from upstream 5fc0e486c, kept only as a differential
// oracle and allocation benchmark baseline.
func referenceCodexCallOutputBootstrap(body []byte, isCandidate func(map[string]any) bool, allowHistoricalContext bool) ([]byte, bool) {
	if !hasUniqueJSONMembers(body) {
		return body, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var request map[string]any
	if err := decoder.Decode(&request); err != nil {
		return body, false
	}
	if previousResponseID, exists := request["previous_response_id"]; exists {
		value, ok := previousResponseID.(string)
		if !ok || (!allowHistoricalContext && strings.TrimSpace(value) != "") {
			return body, false
		}
	}
	input, ok := request["input"].([]any)
	if !ok {
		return body, false
	}

	// Responses built-ins follow the *_call / *_call_output naming convention,
	// so classify by the wire type shape instead of maintaining an incomplete
	// allowlist. Delegation and automation may coexist with historical anchors
	// only when their IDs make them unambiguous.
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ := stringField(item, "type")
		if isCandidate(item) {
			if !hasMissingOrBlankCallID(item) {
				return body, false
			}
			continue
		}
		if allowHistoricalContext && isCodexCoexistingStandaloneOutput(item) {
			continue
		}
		if typ == "item_reference" {
			if allowHistoricalContext && strings.TrimSpace(stringField(item, "id")) != "" {
				continue
			}
			return body, false
		}
		if isResponsesServerSideCallType(typ) {
			if allowHistoricalContext {
				continue
			}
			return body, false
		}
		if typ == "tool_search_call" {
			if allowHistoricalContext && (strings.TrimSpace(stringField(item, "call_id")) != "" || strings.TrimSpace(stringField(item, "id")) != "") {
				continue
			}
			return body, false
		}
		if strings.HasSuffix(typ, "_call") || isResponsesCallOutputType(typ) {
			if allowHistoricalContext && strings.TrimSpace(stringField(item, "call_id")) != "" {
				continue
			}
			return body, false
		}
	}

	changed := false
	for i, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok || !isCandidate(item) {
			continue
		}
		output, ok := item["output"].(string)
		if !ok {
			continue
		}
		input[i] = map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{map[string]any{
				"type": "input_text",
				"text": output,
			}},
		}
		changed = true
	}
	if !changed {
		return body, false
	}
	normalized, err := json.Marshal(request)
	if err != nil {
		return body, false
	}
	return normalized, true
}

func isCodexDelegationCandidate(item map[string]any) bool {
	if stringField(item, "type") != "function_call_output" ||
		!isCodexDelegationTool(stringField(item, "namespace"), stringField(item, "name")) {
		return false
	}
	output, ok := item["output"].(string)
	return ok && validCodexDelegationEnvelope(output)
}

func isCodexAutomationCandidate(item map[string]any) bool {
	if stringField(item, "type") != "function_call_output" ||
		stringField(item, "namespace") != "codex_app" ||
		stringField(item, "name") != "automation_update" {
		return false
	}
	output, ok := item["output"].(string)
	return ok && (validCodexAutomationBootstrap(output) || validCodexAutomationHeartbeat(output))
}

func stringField(item map[string]any, key string) string {
	value, _ := item[key].(string)
	return value
}

func hasMissingOrBlankCallID(item map[string]any) bool {
	callIDValue, exists := item["call_id"]
	if !exists {
		return true
	}
	callID, isString := callIDValue.(string)
	return isString && strings.TrimSpace(callID) == ""
}

// isCodexCoexistingStandaloneOutput 是上游 #9033 的参考语义：automation 与 delegation
// 候选、以及 agent 命名空间的独立上下文可与另一类候选共存。
func isCodexCoexistingStandaloneOutput(item map[string]any) bool {
	if !hasMissingOrBlankCallID(item) {
		return false
	}
	if isCodexAutomationCandidate(item) || isCodexDelegationCandidate(item) {
		return true
	}
	if stringField(item, "type") != "function_call_output" ||
		stringField(item, "namespace") != "agent" ||
		strings.TrimSpace(stringField(item, "name")) == "" {
		return false
	}
	_, ok := item["output"].(string)
	return ok
}
