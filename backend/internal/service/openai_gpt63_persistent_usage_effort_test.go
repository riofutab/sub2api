package service

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// Codex sends GPT-6.3 Persistent mode as reasoning.effort="disabled". Usage
// records label it "persistent" instead of dropping it.
func TestGPT63PersistentForwardedUsageEffort(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		candidates []string
		want       string
	}{
		{"nested effort", `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":"hi"}`, []string{"gpt-6.3-astra"}, "persistent"},
		{"body model when no candidate", `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`, nil, "persistent"},
		{"upstream model takes precedence", `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`, []string{"gpt-6.2-astra", "gpt-6.3-astra"}, ""},
		{"unknown update after persistent", `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"type":"configuration_update","reasoning":{"effort":"bogus"}}]}`, []string{"gpt-6.3-astra"}, "persistent"},
		{"flat effort", `{"model":"gpt-6.3-astra","reasoning_effort":"disabled","input":"hi"}`, []string{"gpt-6.3-astra"}, "persistent"},
		{"case and spaces", `{"model":"gpt-6.3-astra","reasoning":{"effort":" Disabled "},"input":"hi"}`, []string{"gpt-6.3-astra"}, "persistent"},
		{"mapped alias uses upstream model", `{"model":"public","reasoning":{"effort":"disabled"},"input":"hi"}`, []string{"gpt-6.3-astra", "public"}, "persistent"},
		{"dated snapshot", `{"model":"gpt-6.3-astra-2026-12-11","reasoning":{"effort":"disabled"},"input":"hi"}`, []string{"gpt-6.3-astra-2026-12-11"}, "persistent"},
		{"fixed effort unchanged", `{"model":"gpt-6.3-astra","reasoning":{"effort":"xhigh"},"input":"hi"}`, []string{"gpt-6.3-astra"}, "xhigh"},
		{"max unchanged", `{"model":"gpt-6.3-astra","reasoning":{"effort":"max"},"input":"hi"}`, []string{"gpt-6.3-astra"}, "max"},
		{"non GPT-6.3 disabled stays empty", `{"model":"gpt-6.2-astra","reasoning":{"effort":"disabled"},"input":"hi"}`, []string{"gpt-6.2-astra"}, ""},
		{"unknown effort stays empty", `{"model":"gpt-6.3-astra","reasoning":{"effort":"bogus"},"input":"hi"}`, []string{"gpt-6.3-astra"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			var parsed map[string]any
			require.NoError(t, json.Unmarshal(body, &parsed))
			for _, got := range []*string{
				extractOpenAIReasoningEffortFromBody(body, tc.candidates...),
				extractOpenAIReasoningEffort(parsed, tc.candidates...),
			} {
				if tc.want == "" {
					require.Nil(t, got)
					continue
				}
				require.NotNil(t, got)
				require.Equal(t, tc.want, *got)
			}
		})
	}
}

func TestGPT63PersistentRequestedUsageEffort(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		candidates []string
		want       string
	}{
		{"top-level persistent", `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":"hi"}`, []string{"gpt-6.3-astra"}, "persistent"},
		{"configuration update switches to persistent", `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"role":"user","content":"go"},{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`, []string{"gpt-6.3-astra"}, "persistent"},
		{"configuration update switches back", `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"type":"configuration_update","reasoning":{"effort":"high"}}]}`, []string{"gpt-6.3-astra"}, "high"},
		{"body model when no candidate", `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":"hi"}`, nil, "persistent"},
		{"non GPT-6.3 disabled stays empty", `{"model":"gpt-6.2-astra","reasoning":{"effort":"disabled"},"input":"hi"}`, []string{"gpt-6.2-astra"}, ""},
		{"fixed effort unchanged", `{"model":"gpt-6.3-astra","reasoning":{"effort":"max"},"input":"hi"}`, []string{"gpt-6.3-astra"}, "max"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			var parsed map[string]any
			require.NoError(t, json.Unmarshal(body, &parsed))
			for _, got := range []*string{
				CanonicalRequestedReasoningEffort(body, tc.candidates...),
				CanonicalRequestedReasoningEffortFromReqBody(parsed, tc.candidates...),
			} {
				if tc.want == "" {
					require.Nil(t, got)
					continue
				}
				require.NotNil(t, got)
				require.Equal(t, tc.want, *got)
			}
		})
	}
}

func TestGPT63PersistentUsageAfterPolicy(t *testing.T) {
	const model = "gpt-6.3-astra"
	for _, raw := range []string{
		`{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`,
		`{"model":"gpt-6.3-astra","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
		`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`,
	} {
		body := []byte(raw)
		var parsed map[string]any
		require.NoError(t, json.Unmarshal(body, &parsed))
		for _, value := range []*string{
			CanonicalRequestedReasoningEffort(body, model),
			CanonicalRequestedReasoningEffortFromReqBody(parsed, model),
			extractOpenAIReasoningEffortFromBody(body, model),
			extractOpenAIReasoningEffort(parsed, model),
		} {
			require.Equal(t, "persistent", optionalStringValue(value))
		}
		require.Equal(t, raw, string(body))
		limited, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "high", nil, ReasoningEffortOverLimitDowngrade)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, "high", optionalStringValue(extractOpenAIReasoningEffortFromBody(limited, model)))
	}
}

func TestGPT63PersistentUsageEffortKeepsTimeoutAndBilling(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	svc.cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 30
	svc.cfg.Gateway.OpenAIHighEffortFirstOutputTimeoutSeconds = 300

	require.Equal(t, 30*time.Second, svc.openAIFirstOutputTimeout(""))
	require.Equal(t, svc.openAIFirstOutputTimeout(""), svc.openAIFirstOutputTimeout("persistent"))
	require.Equal(t, 300*time.Second, svc.openAIFirstOutputTimeout("xhigh"))

	multipliers := map[string]float64{"high": 2, "xhigh": 3, "max": 4}
	require.Equal(t, 1.0, reasoningEffortBillingMultiplier("persistent", multipliers))
	require.Equal(t, reasoningEffortBillingMultiplier("", multipliers), reasoningEffortBillingMultiplier("persistent", multipliers))
}
