//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGatewayCCResumeOAuthHistory(t *testing.T) {
	const signed = `{"type":"thinking","thinking":"","signature":"signed"}`
	const redacted = `{"type":"redacted_thinking","data":"ZW5jcnlwdGVk"}`
	const tool = `{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}`
	for _, model := range []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-opus-5-5"} {
		for _, tc := range []struct{ name, blocks string }{
			{"signed", `[` + signed + `,` + tool + `]`},
			{"redacted", `[` + signed + `,` + redacted + `,` + tool + `]`},
		} {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				c.Request.Header.Set("User-Agent", "claude-cli/2.1.346 (external, sdk-cli)")
				body := []byte(`{
					"model":"` + model + `",
					"metadata":{"user_id":"{\"device_id\":\"mock\",\"account_uuid\":\"\",\"session_id\":\"test-id\",\"cc_entrypoint\":\"sdk-cli\"}"},
					"thinking":{"type":"adaptive","display":"omitted"},
					"messages":[
						{"role":"user","content":"Hi"},
						{"role":"assistant","content":` + tc.blocks + `},
						{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok","cache_control":{"type":"ephemeral"}}]}
					]
				}`)
				parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
				require.NoError(t, err)
				upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"msg_test","type":"message","role":"assistant","model":"` + model + `","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
				}}
				svc := newForwardPartialUsageServiceForTest(upstream)
				_, err = svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
				require.NoError(t, err)
				require.Equal(t, model, gjson.GetBytes(upstream.lastBody, "model").String())
				require.Equal(t, "ephemeral", gjson.GetBytes(upstream.lastBody, "messages.2.content.0.cache_control.type").String())
				require.JSONEq(t, tc.blocks, gjson.GetBytes(upstream.lastBody, "messages.1.content").Raw)
			})
		}
	}
}

func TestClaudeCodeOAuthRedactedThinkingFilter(t *testing.T) {
	const model = "claude-opus-4-6"
	const redacted = `{"type":"redacted_thinking","data":"opaque"}`
	const text = `{"type":"text","text":"answer"}`
	const prefix = `{"thinking":{"type":"enabled"},"messages":[{"role":"assistant","content":[`
	const suffix = `,` + text + `]}]}`
	body := []byte(prefix + redacted + suffix)
	require.Equal(t, body, filterThinkingBlocks(body, model, true))
	// Standard filtering outside the Claude Code OAuth path must not change.
	require.JSONEq(t, `[`+text+`]`, gjson.GetBytes(FilterThinkingBlocks(body, model), "messages.0.content").Raw)
	// Force the decoded path. Only the encrypted block and text may survive.
	mixed := []byte(prefix + redacted + `,{"type":"thinking","thinking":"unsigned"},{"type":"redacted_thinking","data":""}` + suffix)
	require.JSONEq(t, string(body), string(filterThinkingBlocks(mixed, model, true)))
	for _, invalid := range []string{
		strings.Replace(string(body), `"enabled"`, `"disabled"`, 1),
		strings.Replace(string(body), `"assistant"`, `"user"`, 1),
	} {
		require.NotContains(t, string(filterThinkingBlocks([]byte(invalid), model, true)), "redacted_thinking")
	}
}
