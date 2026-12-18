//go:build unit

package service

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAnthropicFinalZeroInputOnCacheHit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enabled     bool
		delta       string
		input, read int
	}{
		{"Kiro final usage", true, `"input_tokens":0,"cache_read_input_tokens":4004`, 0, 4004},
		{"off by default", false, `"input_tokens":0,"cache_read_input_tokens":4004`, 8535, 4004},
		{"string counts", true, `"input_tokens":"0","cache_read_input_tokens":"4004"`, 0, 4004},
		{"omitted input", true, `"cache_read_input_tokens":4004`, 8535, 4004},
		{"null", true, `"input_tokens":null,"cache_read_input_tokens":4004`, 8535, 4004},
		{"fraction", true, `"input_tokens":-0.5,"cache_read_input_tokens":4004`, 8535, 4004},
		{"zero placeholder", true, `"input_tokens":0,"cache_read_input_tokens":0`, 8535, 0},
		{"cache alias only", true, `"input_tokens":0,"cached_tokens":4004`, 8535, 4004},
		{"explicit miss takes priority", true, `"input_tokens":0,"cache_read_input_tokens":4004,"prompt_cache_miss_tokens":7`, 7, 4004},
		{"positive count", true, `"input_tokens":33,"cache_read_input_tokens":4004`, 33, 4004},
	} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/passthrough=%t", tc.name, passthrough), func(t *testing.T) {
				account := &Account{ID: 701, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Extra: map[string]any{"anthropic_passthrough": passthrough}}
				if tc.enabled {
					account.Extra["anthropic_final_zero_input"] = true
				}
				svc := &GatewayService{cfg: &config.Config{}, rateLimitService: &RateLimitService{}}
				payload := `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":8535,"output_tokens":1,"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_1h_input_tokens":20},"cache_read_input_tokens":0}}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":33,"cache_creation_input_tokens":0,` + tc.delta + `}}

event: message_stop
data: {"type":"message_stop"}

`
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(payload))}
				var result *streamingResult
				var err error
				if passthrough {
					result, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(t.Context(), resp, c, account, time.Now(), "claude-sonnet-5-5")
					require.Equal(t, payload, rec.Body.String())
				} else {
					result, err = svc.handleStreamingResponse(t.Context(), resp, c, account, time.Now(), "claude-sonnet-5-5", "claude-sonnet-5-5", false)
				}
				require.NoError(t, err)
				require.Equal(t, tc.input, result.usage.InputTokens)
				require.Equal(t, tc.read, result.usage.CacheReadInputTokens)
				require.Equal(t, 33, result.usage.OutputTokens)
				require.Equal(t, 20, result.usage.CacheCreationInputTokens)
				require.Equal(t, 20, result.usage.CacheCreation1hTokens)
			})
		}
	}
}
