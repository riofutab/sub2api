package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type signatureSessionTestCache struct {
	GatewayCache
	values            map[string]string
	ttl               time.Duration
	reads             int
	readErr, writeErr error
}

func (c *signatureSessionTestCache) GetRejectedThinkingBlock(_ context.Context, key string) (string, error) {
	c.reads++
	return c.values[key], c.readErr
}

func (c *signatureSessionTestCache) SetRejectedThinkingBlock(_ context.Context, key, value string, ttl time.Duration) error {
	if c.writeErr != nil {
		return c.writeErr
	}
	c.values[key] = value
	c.ttl = ttl
	return nil
}

func TestForwardRemembersRejectedThinking(t *testing.T) {
	const model = "claude-sonnet-4-6"
	const bodyTemplate = `{"model":"claude-sonnet-4-6","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"thinking","signature":"same-signature","thinking":"%s"},{"type":"text","text":"hello"}]},{"role":"user","content":"%s"}]}`
	const invalid = "{\"error\":{\"message\":\"messages.1.content.0: Invalid `signature` in `thinking` block\"}}"
	const success = `{"id":"msg_ok","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":2,"output_tokens":1}}`
	account := newAnthropicAPIKeyAccountForTest()
	account.Extra["anthropic_passthrough"] = false
	svc := newForwardPartialUsageServiceForTest(nil)
	cache := &signatureSessionTestCache{values: map[string]string{}}
	svc.cache = cache
	settings := &gatewayTTLSettingRepo{data: map[string]string{SettingKeyRectifierSettings: `{"enabled":true,"apikey_signature_enabled":true}`}}
	svc.settingService = &SettingService{settingRepo: settings}

	var sent []string
	rejectNext := true
	svc.httpUpstream = &systemOneHTTPUpstream{do: func(req *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		sent = append(sent, gjson.GetBytes(b, "messages.1.content.0.type").Str)
		status, reply := http.StatusOK, success
		if rejectNext {
			rejectNext = false
			status, reply = http.StatusBadRequest, invalid
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	}}
	forward := func(session, thought, question string, key int64, expected ...string) {
		t.Helper()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		c.Request.Header.Set("X-Claude-Code-Session-Id", session)
		parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(fmt.Sprintf(bodyTemplate, thought, question))), PlatformAnthropic)
		require.NoError(t, err)
		parsed.SessionContext = &SessionContext{APIKeyID: key}
		sent = nil
		_, err = svc.Forward(context.Background(), c, account, parsed)
		require.NoError(t, err)
		require.Equal(t, expected, sent)
		require.Equal(t, sent[len(sent)-1], gjson.GetBytes(parsed.Body.Bytes(), "messages.1.content.0.type").Str)
	}
	require.False(t, DefaultRectifierSettings().ThinkingSessionEnabled)
	forward("session-a", "bad", "legacy config", 1, "thinking", "text")
	require.Zero(t, cache.reads)
	require.Empty(t, cache.values)
	cfg := &RectifierSettings{Enabled: true, ThinkingSessionEnabled: true, APIKeySignatureEnabled: true}
	require.NoError(t, svc.settingService.SetRectifierSettings(t.Context(), cfg))
	rejectNext = true
	forward("session-a", "bad", "first", 1, "thinking", "text")
	require.Len(t, cache.values, 1)
	require.Equal(t, time.Hour, cache.ttl)
	forward("session-a", "bad", "follow-up", 1, "text")
	forward("session-a", "restored", "follow-up", 1, "thinking")
	forward("session-b", "bad", "follow-up", 1, "thinking")
	forward("session-a", "bad", "follow-up", 2, "thinking")
	forward("", "bad", "follow-up", 1, "thinking")
	cache.readErr = context.DeadlineExceeded
	forward("session-a", "bad", "cache down", 1, "thinking")
	cache.readErr, cache.writeErr = nil, context.DeadlineExceeded
	rejectNext = true
	forward("session-a", "new", "write failed", 1, "thinking", "text")
	forward("session-a", "new", "next", 1, "thinking")
	cache.writeErr = nil
	reads := cache.reads
	cfg.ThinkingSessionEnabled = false
	require.NoError(t, svc.settingService.SetRectifierSettings(t.Context(), cfg))
	forward("session-a", "bad", "disabled", 1, "thinking")
	require.Equal(t, reads, cache.reads)
	cfg.ThinkingSessionEnabled, cfg.ThinkingSignatureEnabled, cfg.APIKeySignatureEnabled = true, true, false
	require.NoError(t, svc.settingService.SetRectifierSettings(t.Context(), cfg))
	forward("session-a", "bad", "follow-up", 1, "thinking")

	metadata := `{"device_id":"d","session_id":"session-a"}`
	key := claudeSignatureSessionKey(nil, metadata, &SessionContext{APIKeyID: 1}, account, model)
	require.Contains(t, cache.values, key)
	require.Regexp(t, "^[0-9a-f]{64}$", key)
	require.Regexp(t, "^[0-9a-f]{64}$", cache.values[key])
	account.ID++
	require.NotEqual(t, key, claudeSignatureSessionKey(nil, metadata, &SessionContext{APIKeyID: 1}, account, model))
	account.ID--
	require.Empty(t, claudeSignatureSessionKey(nil, metadata, nil, account, model))
	require.Empty(t, claudeSignatureSessionKey(nil, metadata, &SessionContext{APIKeyID: 1}, account, "deepseek-v4"))
	require.NotContains(t, cache.values, claudeSignatureSessionKey(nil, metadata, &SessionContext{APIKeyID: 1}, account, "claude-opus-4-6"))
}

func TestRejectedThinkingFingerprintStrictPath(t *testing.T) {
	const bad = `{"type":"thinking","signature":"rejected","thinking":"bad\"thought"}`
	const wire = `{"messages":[{"role":"user","content":[` + bad + `]},{"role":"assistant","content":[` + bad + `,{"type":"thinking","signature":"rejected","thinking":"restored"},{"type":"redacted_thinking","data":"encrypted"},` + bad + `]}],"id":9007199254740993}`
	errorBody := func(path string) []byte {
		return []byte(`{"error":{"message":"` + path + `: Invalid signature in thinking block"}}`)
	}
	for _, path := range []string{"", "messages.0.content.0", "messages.1.content.2", "messages.1.content.4", "messages.1.content.#", "messages.-1.content.0", "prefix messages.1.content.0"} {
		require.Empty(t, rejectedThinkingFingerprint([]byte(wire), errorBody(path)), path)
	}
	fingerprint := rejectedThinkingFingerprint([]byte(wire), errorBody("messages.1.content.0"))
	require.Len(t, fingerprint, 64)
	body := []byte(wire)
	out, changed := rectifyRejectedThinking(body, fingerprint)
	require.True(t, changed)
	require.Equal(t, wire, string(body))
	require.Equal(t, `{"messages":[{"role":"user","content":[`+bad+`]},{"role":"assistant","content":[{"type":"text","text":"bad\"thought"},{"type":"thinking","signature":"rejected","thinking":"restored"},{"type":"redacted_thinking","data":"encrypted"},{"type":"text","text":"bad\"thought"}]}],"id":9007199254740993}`, string(out))
	next, changed := rectifyRejectedThinking(out, fingerprint)
	require.False(t, changed)
	require.Equal(t, out, next)
}

func TestForwardClaudeSignatureSessionPreservesOAuthResume(t *testing.T) {
	const valid = `{"type":"thinking","thinking":"","signature":"signed"},{"type":"redacted_thinking","data":"ZW5jcnlwdGVk"}`
	const bad = `{"type":"thinking","thinking":"changed","signature":"invalid"}`
	const tool = `{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}`
	const body = `{
		"model":"claude-opus-4-6",
		"metadata":{"user_id":"{\"device_id\":\"mock\",\"account_uuid\":\"\",\"session_id\":\"cc-id\",\"cc_entrypoint\":\"sdk-cli\"}"},
		"thinking":{"type":"adaptive","display":"omitted"},
		"messages":[
			{"role":"user","content":"Hi"},
			{"role":"assistant","content":[` + valid + `,` + bad + `,` + tool + `]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}
		]
	}`
	const invalid = `{"error":{"message":"messages.1.content.2: Invalid signature in thinking block"}}`
	const success = `{"id":"msg_test","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`
	for _, fallback := range []bool{false, true} {
		svc := newForwardPartialUsageServiceForTest(nil)
		cache := &signatureSessionTestCache{values: map[string]string{}}
		svc.cache = cache
		svc.settingService = &SettingService{settingRepo: &gatewayTTLSettingRepo{data: map[string]string{SettingKeyRectifierSettings: `{"enabled":true,"thinking_session_enabled":true,"thinking_signature_enabled":true}`}}}
		calls := 0
		svc.httpUpstream = &systemOneHTTPUpstream{do: func(req *http.Request) (*http.Response, error) {
			calls++
			raw, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			status, reply := http.StatusOK, success
			switch {
			case calls == 1:
				require.JSONEq(t, `[`+valid+`,`+bad+`,`+tool+`]`, gjson.GetBytes(raw, "messages.1.content").Raw)
				status, reply = http.StatusBadRequest, invalid
			case calls == 3 && fallback:
				require.False(t, gjson.GetBytes(raw, "thinking").Exists())
			default:
				require.Equal(t, "adaptive", gjson.GetBytes(raw, "thinking.type").Str)
				require.JSONEq(t, `[`+valid+`,{"type":"text","text":"changed"},`+tool+`]`, gjson.GetBytes(raw, "messages.1.content").Raw)
				if fallback {
					status, reply = http.StatusBadRequest, `{"error":{"message":"Expected thinking, but found text"}}`
				}
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
		}}
		forward := func() {
			t.Helper()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Request.Header.Set("User-Agent", "claude-cli/2.1.346 (external, sdk-cli)")
			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
			require.NoError(t, err)
			parsed.SessionContext = &SessionContext{APIKeyID: 19}
			_, err = svc.Forward(t.Context(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
			require.NoError(t, err)
		}
		forward()
		if fallback {
			require.Empty(t, cache.values)
		} else {
			require.Len(t, cache.values, 1)
			forward()
		}
		require.Equal(t, 3, calls)
	}
}

func TestRejectedThinkingDoesNotLearnFromFailed2xxRetry(t *testing.T) {
	for _, tc := range []struct {
		contentType, response string
		stream                bool
	}{
		{"application/json", `{"truncated":`, false},
		{"text/event-stream", "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n", true},
	} {
		t.Run(tc.contentType, func(t *testing.T) {
			cache := &signatureSessionTestCache{values: map[string]string{}}
			svc := newForwardPartialUsageServiceForTest(nil)
			repo := &gatewayForwardErrorPolicyRepoStub{}
			svc.rateLimitService = NewRateLimitService(repo, nil, svc.cfg, nil, nil)
			svc.cache = cache
			svc.settingService = &SettingService{settingRepo: &gatewayTTLSettingRepo{data: map[string]string{
				SettingKeyRectifierSettings: `{"enabled":true,"thinking_session_enabled":true,"apikey_signature_enabled":true}`,
			}}}
			calls := 0
			svc.httpUpstream = &systemOneHTTPUpstream{do: func(req *http.Request) (*http.Response, error) {
				calls++
				status, contentType, reply := http.StatusOK, tc.contentType, tc.response
				if calls == 1 {
					status, contentType, reply = http.StatusBadRequest, "application/json", `{"error":{"message":"messages.1.content.0: Invalid signature in thinking block"}}`
				} else {
					raw, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.Equal(t, "text", gjson.GetBytes(raw, "messages.1.content.0.type").Str)
					require.Equal(t, "thinking", gjson.GetBytes(raw, "messages.1.content.1.type").Str)
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
			}}
			account := newAnthropicAPIKeyAccountForTest()
			account.Extra["anthropic_passthrough"] = false
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Request.Header.Set("X-Claude-Code-Session-Id", "retry-session")
			body := fmt.Sprintf(`{"model":"claude-sonnet-4-6","stream":%t,"max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"thinking","signature":"rejected","thinking":"bad"},{"type":"thinking","signature":"keep","thinking":"ok"}]},{"role":"user","content":"again"}]}`, tc.stream)
			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
			require.NoError(t, err)
			parsed.SessionContext = &SessionContext{APIKeyID: 1}
			_, err = svc.Forward(t.Context(), c, account, parsed)
			require.Error(t, err)
			require.Equal(t, 2, calls)
			require.Empty(t, cache.values)
			if tc.stream {
				require.Equal(t, 1, repo.overloadCalls)
			}
		})
	}
}
