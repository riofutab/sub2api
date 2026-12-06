package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

var codexSelectedPageName = regexp.MustCompile(`^codex_apps_selected_page_part_([1-9][0-9]*)_of_([1-9][0-9]*)$`)

// codexContextTagName is the shape of the context names Codex derives from
// its context keys; only such names are safe to embed in a tag.
var codexContextTagName = regexp.MustCompile(`^[A-Za-z0-9_]{1,128}$`)

// mayContainCodexAgentContext is the cheap gate for agent context outputs.
// Names are not enumerated: Codex keeps adding context tools, and any agent
// namespace output without a call_id is injected context, not a tool result.
// The type and namespace are JSON strings, which appear literally unless a
// \u escape spells their letters; without either the body cannot match.
func mayContainCodexAgentContext(body []byte) bool {
	if !service.JSONMayEscapePlainASCII(body) &&
		(!bytes.Contains(body, []byte("function_call_output")) || !bytes.Contains(body, []byte("agent"))) {
		return false
	}
	return service.ResponsesInputHasAgentFunctionCallOutput(body)
}

// Codex injects external context as standalone outputs, without a model tool call.
// Use the legacy user-message representation for HTTP Responses interoperability.
func normalizeCodexUntrustedContext(body []byte) ([]byte, bool) {
	if (!mayContainCodexAgentContext(body) && !mayContainCodexUntrustedContext(body)) || !hasUniqueJSONMembers(body) {
		return body, false
	}
	var request map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil {
		return body, false
	}
	var input []json.RawMessage
	if json.Unmarshal(request["input"], &input) != nil {
		return body, false
	}
	changed := false
	for i, raw := range input {
		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		readString := func(key string) string {
			var value string
			_ = json.Unmarshal(item[key], &value)
			return value
		}
		namespace := readString("namespace")
		if readString("type") != "function_call_output" {
			continue
		}
		if callID, exists := item["call_id"]; exists {
			var value string
			if bytes.Equal(bytes.TrimSpace(callID), []byte("null")) || json.Unmarshal(callID, &value) != nil || strings.TrimSpace(value) != "" {
				continue
			}
		}
		name := readString("name")
		var rawOutput *string
		if json.Unmarshal(item["output"], &rawOutput) != nil || rawOutput == nil {
			continue
		}
		output := *rawOutput
		var text string
		switch {
		case namespace == "agent":
			agentText, ok := codexUntrustedContextText(name, output)
			if !ok {
				continue
			}
			text = agentText
		case namespace == "guardian" && validCodexGuardianContext(name, output):
			text = "<external_" + name + ">" + output + "</external_" + name + ">"
		case namespace == "cloud_threads" && name == "send_message" && validCodexCloudDelegationEnvelope(output):
			// 与 codex_app/codex_tui 委派 bootstrap 一致，信封原文作为 user 文本。
			text = output
		default:
			continue
		}
		message := map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]string{{
				"type": "input_text",
				"text": text,
			}},
		}
		encoded, err := json.Marshal(message)
		if err != nil {
			return body, false
		}
		input[i] = encoded
		changed = true
	}
	if !changed {
		return body, false
	}
	encodedInput, err := json.Marshal(input)
	if err != nil {
		return body, false
	}
	request["input"] = encodedInput
	encoded, err := json.Marshal(request)
	if err != nil {
		return body, false
	}
	return encoded, true
}

// codexUntrustedContextText renders an agent context output as user text.
// Known context names keep their existing tags and format checks. Any other
// name is still context when it comes from the agent namespace, so it is
// rendered the way Codex renders context when it does not send it as a tool
// output: <external_{name}>. The name is client supplied, so it is only used
// as a tag when it has the shape Codex derives names in; anything else falls
// back to a generic tag.
func codexUntrustedContextText(name, output string) (string, bool) {
	if !knownCodexUntrustedContextName(name) {
		tag := "agent_context"
		if codexContextTagName.MatchString(name) {
			tag = name
		}
		return "<external_" + tag + ">" + output + "</external_" + tag + ">", true
	}
	if !validCodexUntrustedContext(name, output) {
		return "", false
	}
	text := "<external_" + name + ">" + output + "</external_" + name + ">"
	if validCodexPageContext(name, output) {
		text = "<external_" + name + ">\n" + output + "\n</external_" + name + ">"
	}
	return text, true
}

func knownCodexUntrustedContextName(name string) bool {
	switch name {
	case "codex_apps_open_page", "browser_info", "browser_tabs", "terminal_info", "goal_objective", "untrusted_context", "untrusted_content", "ide_context", "proposed_plan":
		return true
	}
	return codexSelectedPageName.MatchString(name)
}

// validCodexUntrustedContext 覆盖 agent 命名空间的独立上下文。#8769 观察到的 browser_info、
// goal_objective、untrusted_context 之外，openai/codex（e58bf8f5233b）的 session/approved_plan
// 与 context-fragments 还会产出 proposed_plan、untrusted_content。
func validCodexUntrustedContext(name, output string) bool {
	switch name {
	case "browser_info", "browser_tabs", "terminal_info", "goal_objective", "untrusted_context", "ide_context":
		return strings.TrimSpace(output) != ""
	case "untrusted_content":
		// Codex's fallback for an unnamed context source can carry any text, including an empty value.
		return true
	case "proposed_plan":
		// Codex splits an approved plan by byte length, so a chunk can be all whitespace.
		return output != ""
	default:
		return validCodexPageContext(name, output)
	}
}

// validCodexGuardianContext 覆盖 ext/guardian-v3/sampling 注入的 guardian 输入，输出是 JSON 对象。
func validCodexGuardianContext(name, output string) bool {
	switch name {
	case "guardian_housekeeper_input", "guardian_channel_selection_input", "guardian_original_evidence":
		return json.Valid([]byte(output)) && hasUniqueJSONMembers([]byte(output))
	}
	return false
}

// validCodexCloudDelegationEnvelope 识别 cloud_threads/send_message 投递的委派信封；
// 云端投递可能在常规信封里加 Dot 归属（source_orbit_id）。
func validCodexCloudDelegationEnvelope(output string) bool {
	const open, close = "<source_orbit_id>", "</source_orbit_id>"
	if before, rest, found := strings.Cut(output, open); found {
		orbit, after, ok := strings.Cut(rest, close)
		if !ok || strings.TrimSpace(orbit) == "" || strings.ContainsAny(orbit, "<>") ||
			!strings.HasSuffix(strings.TrimSpace(before), "</source_thread_id>") ||
			!strings.HasPrefix(strings.TrimSpace(after), "<input>") {
			return false
		}
		output = before + after
	}
	return validCodexDelegationEnvelope(output)
}

func validCodexPageContext(name, output string) bool {
	if name == "codex_apps_open_page" {
		return validCodexPageSnapshot(output)
	}
	parts := codexSelectedPageName.FindStringSubmatch(name)
	if len(parts) != 3 {
		return false
	}
	part, err := strconv.Atoi(parts[1])
	if err != nil {
		return false
	}
	total, err := strconv.Atoi(parts[2])
	if err != nil || part > total {
		return false
	}
	header, snapshot, ok := strings.Cut(output, "\n")
	if !ok || strings.TrimSuffix(header, "\r") != fmt.Sprintf("Companion Page snapshot part %d of %d:", part, total) || strings.TrimSpace(snapshot) == "" {
		return false
	}
	// A multi-part snapshot may split inside a JSON string; preserve each chunk verbatim.
	return total > 1 || validCodexPageSnapshot(snapshot)
}

func validCodexPageSnapshot(text string) bool {
	if !hasUniqueJSONMembers([]byte(text)) {
		return false
	}
	var snapshot map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &snapshot) != nil {
		return false
	}
	id, exists := snapshot["page_id"]
	if !exists {
		return false
	}
	if bytes.Equal(bytes.TrimSpace(id), []byte("null")) {
		return true
	}
	var value string
	return json.Unmarshal(id, &value) == nil && strings.TrimSpace(value) != ""
}

var (
	codexFunctionCallOutputMarker = []byte("function_call_output")
	codexUntrustedContextMarkers  = [][]byte{
		[]byte("guardian_"),
		[]byte("cloud_threads"),
	}
)

// mayContainCodexUntrustedContext is the byte precheck for the guardian and
// cloud_threads namespaces; agent outputs go through mayContainCodexAgentContext.
// Without the literal markers, only escaped letters could spell them.
func mayContainCodexUntrustedContext(body []byte) bool {
	if service.JSONMayEscapePlainASCII(body) {
		return true
	}
	if !bytes.Contains(body, codexFunctionCallOutputMarker) {
		return false
	}
	for _, marker := range codexUntrustedContextMarkers {
		if bytes.Contains(body, marker) {
			return true
		}
	}
	return false
}

// hasUniqueJSONMembers reports whether body is a single JSON value without
// duplicate object keys at any depth. Decoders disagree on duplicate keys, so
// such bodies are left unchanged.
func hasUniqueJSONMembers(body []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if !consumeUniqueJSONValue(decoder) {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

func consumeUniqueJSONValue(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return true
	}

	switch delim {
	case '{':
		members := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return false
			}
			key, ok := keyToken.(string)
			if !ok {
				return false
			}
			if _, duplicate := members[key]; duplicate {
				return false
			}
			members[key] = struct{}{}
			if !consumeUniqueJSONValue(decoder) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim('}')
	case '[':
		for decoder.More() {
			if !consumeUniqueJSONValue(decoder) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim(']')
	default:
		return false
	}
}
