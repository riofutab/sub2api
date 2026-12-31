package service

import (
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// adaptThinkingToClaude55 replaces a thinking mode that a Claude 5.5 model
// rejects with the nearest mode it accepts: enabled becomes adaptive without
// budget_tokens, and on Sonnet 5.5 disabled becomes between_tools. Other modes
// are left for validateClaude55Request to judge.
func adaptThinkingToClaude55(body []byte, model string) []byte {
	if !isClaude55SignedThinkingModel(model) {
		return body
	}
	switch gjson.GetBytes(body, "thinking.type").String() {
	case "enabled":
		body, _ = sjson.SetBytes(body, "thinking.type", "adaptive")
		body, _ = sjson.DeleteBytes(body, "thinking.budget_tokens")
	case "disabled":
		if claude.IsSonnet55(model) {
			body, _ = sjson.SetBytes(body, "thinking.type", "between_tools")
		}
	}
	return body
}

// NormalizeClaude55LegacyThinking converts legacy enabled thinking to adaptive
// and removes stale budget_tokens from adaptive requests for Claude Opus 5.5
// and Sonnet 5.5. Converting enabled thinking supplies medium only when effort
// is absent; existing adaptive requests retain their effort or its absence. The
// legacy budget is discarded, not translated into an equivalent token limit.
//
// This is deliberately limited to Opus/Sonnet 5.5 and enabled/adaptive thinking.
// Explicitly disabled thinking, between_tools, forced tool choices and other
// model families retain the existing validation behavior. Invalid JSON and
// rewrite failures are handled fail-safe.
func NormalizeClaude55LegacyThinking(body []byte, model string) ([]byte, bool) {
	if !claude.IsOpus55(model) && !claude.IsSonnet55(model) {
		return body, false
	}
	thinking := gjson.GetBytes(body, "thinking")
	thinkingType := thinking.Get("type").String()
	hasBudget := thinking.Get("budget_tokens").Exists()
	legacy := thinkingType == "enabled" || (thinkingType == "adaptive" && hasBudget)
	if !legacy || !gjson.ValidBytes(body) {
		return body, false
	}

	// Do not repair malformed output_config or explicit invalid efforts as a
	// side effect of legacy thinking compatibility.
	if output := gjson.GetBytes(body, "output_config"); output.Exists() && !output.IsObject() {
		return body, false
	}

	modified := body
	var err error
	if thinkingType == "enabled" {
		modified, err = sjson.SetBytes(modified, "thinking.type", "adaptive")
		if err != nil {
			return body, false
		}
		if !gjson.GetBytes(modified, "output_config.effort").Exists() {
			modified, err = sjson.SetBytes(modified, "output_config.effort", "medium")
			if err != nil {
				return body, false
			}
		}
	}
	if hasBudget {
		modified, err = sjson.DeleteBytes(modified, "thinking.budget_tokens")
		if err != nil {
			return body, false
		}
	}
	return modified, true
}

// prepareClaude55Request runs once per account attempt, before passthrough,
// OAuth defaults or the token-count request builder can change the payload.
func (s *GatewayService) prepareClaude55Request(account *Account, parsed *ParsedRequest, model string) error {
	// Vertex puts the date after @ instead of a dash. Only strip it for
	// capability checks, keeping the full model ID for the upstream URL.
	if account.IsVertexServiceAccount() && vertexAnthropicAlreadyDatedIDPattern.MatchString(model) {
		model = model[:len(model)-len("@20060102")]
	}
	if s.cfg != nil && s.cfg.Gateway.Claude55LegacyThinkingEnabled {
		if body, changed := NormalizeClaude55LegacyThinking(parsed.Body.Bytes(), model); changed {
			if err := parsed.ReplaceBody(body); err != nil {
				return fmt.Errorf("normalize Claude 5.5 thinking: %w", err)
			}
		}
	}
	return validateClaude55Request(parsed.Body.Bytes(), model)
}

// Validate the final mapped model on both Chat and Responses entry points.
// The bridge has already parsed the request, so carry across any normalized
// effort without overriding an explicit OpenAI reasoning setting.
func prepareAnthropicBridgeRequest(cfg *config.Config, body []byte, req *apicompat.ResponsesRequest) error {
	if cfg != nil && cfg.Gateway.Claude55LegacyThinkingEnabled {
		if normalized, changed := NormalizeClaude55LegacyThinking(body, req.Model); changed {
			body = normalized
			if effort := gjson.GetBytes(body, "output_config.effort").String(); effort != "" {
				if req.Reasoning == nil {
					req.Reasoning = &apicompat.ResponsesReasoning{}
				}
				if req.Reasoning.Effort == "" {
					req.Reasoning.Effort = effort
				}
			}
		}
	}
	return validateClaude55Request(body, req.Model)
}
