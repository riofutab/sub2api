//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGatewayCompatErrorAfterSlotWait(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(1)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive}
	apiKey := &service.APIKey{
		ID: 2, UserID: 3, GroupID: &groupID, Group: group, Status: service.StatusActive,
		User: &service.User{ID: 3, Concurrency: 1},
	}

	for _, endpoint := range []struct {
		path, input, typeField string
		serve                  func(*GatewayHandler, *gin.Context)
		noAccount              string
	}{
		{"/v1/chat/completions", `"messages":[{"role":"user","content":"hi"}]`, "type", (*GatewayHandler).ChatCompletions, "api_error"},
		{"/v1/responses", `"input":"hi"`, "code", (*GatewayHandler).Responses, "server_error"},
	} {
		for _, failure := range []struct {
			name                        string
			balance                     float64
			status                      int
			errType, wantType, wantText string
		}{
			{"no available account", 100, http.StatusServiceUnavailable, "api_error", endpoint.noAccount, "Service temporarily unavailable"},
			{"insufficient balance", 0, http.StatusForbidden, "billing_error", "billing_error", "insufficient balance"},
		} {
			for _, mode := range []struct {
				name           string
				stream, waited bool
			}{
				{"stream, waited", true, true},
				{"stream, not waited", true, false},
				{"non-stream, waited", false, true},
			} {
				t.Run(strings.TrimPrefix(endpoint.path, "/v1/")+", "+failure.name+", "+mode.name, func(t *testing.T) {
					setupOpsErrorLogTestQueue(t, 2)
					cfg := &config.Config{}
					billing := service.NewBillingCacheService(newHandlerInflightCache(failure.balance), nil, nil, nil, nil, nil, cfg, nil)
					t.Cleanup(billing.Stop)
					rec := httptest.NewRecorder()
					slots := &helperConcurrencyCacheStub{waitAllowed: true, userSeq: []bool{!mode.waited, true}}
					var slotCache service.ConcurrencyCache = slots
					if mode.stream && mode.waited {
						slotCache = &pingedUserSlotCache{helperConcurrencyCacheStub: helperConcurrencyCacheStub{waitAllowed: true}, rec: rec}
					}
					h := &GatewayHandler{
						gatewayService: service.NewGatewayService(
							nil, &fakeGroupRepo{group: group}, nil, nil, nil, nil, nil, nil, cfg,
							service.NewSchedulerSnapshotService(&fakeSchedulerCache{}, nil, nil, nil, nil),
							nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
						),
						billingCacheService: billing,
						concurrencyHelper:   NewConcurrencyHelper(service.NewConcurrencyService(slotCache), SSEPingFormatClaude, 5*time.Millisecond),
						maxAccountSwitches:  1,
						cfg:                 cfg,
					}
					router := gin.New()
					router.Use(OpsErrorLoggerMiddleware(service.NewOpsService(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)))
					router.POST(endpoint.path, func(c *gin.Context) {
						c.Set(string(middleware.ContextKeyAPIKey), apiKey)
						c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.UserID, Concurrency: 1})
						endpoint.serve(h, c)
					})
					stream, err := json.Marshal(mode.stream)
					require.NoError(t, err)
					req := httptest.NewRequest(http.MethodPost, endpoint.path, strings.NewReader(`{"model":"claude-sonnet-4-5",`+endpoint.input+`,"stream":`+string(stream)+`}`))
					req = req.WithContext(context.WithValue(req.Context(), ctxkey.Group, group))

					router.ServeHTTP(rec, req)

					body, messagePath := rec.Body.String(), "error.message"
					if mode.stream && mode.waited {
						require.Equal(t, http.StatusOK, rec.Code)
						frames := strings.Split(strings.ReplaceAll(body, string(SSEPingFormatComment), ""), "\n\n")
						require.Len(t, frames, 2, "want one complete frame after the pings: %q", body)
						require.Empty(t, frames[1])
						event, data, _ := strings.Cut(frames[0], "\n")
						body = strings.TrimPrefix(data, "data: ")
						require.True(t, gjson.Valid(body), body)
						errorPath := "error."
						if endpoint.typeField == "code" {
							require.Equal(t, "event: response.failed", event)
							require.Equal(t, "failed", gjson.Get(body, "response.status").String())
							errorPath = "response.error."
						} else {
							require.Equal(t, "event: error", event)
						}
						require.Equal(t, failure.wantType, gjson.Get(body, errorPath+endpoint.typeField).String())
						messagePath = errorPath + "message"
					} else {
						want, err := json.Marshal(gin.H{"error": gin.H{endpoint.typeField: failure.errType, "message": gjson.Get(body, messagePath).String()}})
						require.NoError(t, err)
						require.Equal(t, failure.status, rec.Code)
						require.Equal(t, string(want), body)
					}
					if !mode.stream {
						require.Equal(t, 2, slots.userAcquireCalls)
					}
					message := gjson.Get(body, messagePath).String()
					require.Contains(t, message, failure.wantText)
					require.Equal(t, int64(1), OpsErrorLogEnqueuedTotal())
					entry := (<-opsErrorLogQueue).entry
					require.Equal(t, message, entry.ErrorMessage)
					require.True(t, entry.IsBusinessLimited)
				})
			}
		}
	}
}

type pingedUserSlotCache struct {
	helperConcurrencyCacheStub
	rec *httptest.ResponseRecorder
}

func (s *pingedUserSlotCache) AcquireUserSlot(context.Context, int64, int, string) (bool, error) {
	return s.rec.Body.Len() > 0, nil
}

func TestGatewayMessagesErrorAfterQueuePing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(1)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive}
	account := &service.Account{
		ID: 4, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey, Status: service.StatusActive,
		Schedulable: true, Concurrency: 1, AccountGroups: []service.AccountGroup{{AccountID: 4, GroupID: groupID}},
		Credentials: map[string]any{"api_key": "test-key"},
	}
	apiKey := &service.APIKey{
		ID: 2, UserID: 3, GroupID: &groupID, Group: group, Status: service.StatusActive,
		User: &service.User{ID: 3, Concurrency: 1, Balance: 100},
	}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	settings := service.NewSettingService(&staticHandlerSettingRepo{values: map[string]string{
		service.SettingKeyBetaPolicySettings: `{"rules":[{"beta_token":"blocked-beta","action":"block","scope":"all","error_message":"\u001b[31mask <admin> & retry"}]}`,
	}}, cfg)

	for _, tc := range []struct {
		name        string
		accounts    []*service.Account
		beta        string
		thinking    string
		wantType    string
		wantMessage string
	}{
		{"no available accounts", nil, "", "adaptive", "api_error", "Service temporarily unavailable"},
		{"unsupported settings", []*service.Account{account}, "", "disabled", "invalid_request_error", "claude-opus-5-5 requires adaptive thinking; omit thinking or use thinking.type=adaptive and output_config.effort"},
		{"blocked beta", []*service.Account{account}, "blocked-beta", "adaptive", "invalid_request_error", "\x1b[31mask <admin> & retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h := &GatewayHandler{
				gatewayService: service.NewGatewayService(
					nil, &fakeGroupRepo{group: group}, nil, nil, nil, nil, nil, nil, cfg,
					service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: tc.accounts}, nil, nil, nil, nil),
					nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, settings, nil, nil, nil, nil, nil, nil,
				),
				billingCacheService: billing,
				concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(&pingedUserSlotCache{
					helperConcurrencyCacheStub: helperConcurrencyCacheStub{waitAllowed: true}, rec: rec,
				}), SSEPingFormatClaude, 5*time.Millisecond),
				maxAccountSwitches: 1,
				cfg:                cfg,
			}
			c, _ := gin.CreateTestContext(rec)
			body := `{"model":"claude-opus-5-5","max_tokens":64,"stream":true,"thinking":{"type":"` + tc.thinking + `"},"messages":[{"role":"user","content":"hi"}]}`
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Group, group))
			c.Request.Header.Set("anthropic-beta", tc.beta)
			c.Set(string(middleware.ContextKeyAPIKey), apiKey)
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.UserID, Concurrency: 1})

			h.Messages(c)

			require.Equal(t, http.StatusOK, rec.Code)
			frames := strings.Split(strings.ReplaceAll(rec.Body.String(), string(SSEPingFormatClaude), ""), "\n\n")
			require.Len(t, frames, 2, "want one complete frame after the pings: %q", rec.Body.String())
			require.Empty(t, frames[1])
			event, data, _ := strings.Cut(frames[0], "\n")
			require.Equal(t, "error", strings.TrimSpace(strings.TrimPrefix(event, "event:")), rec.Body.String())
			payload := strings.TrimPrefix(data, "data:")
			require.True(t, gjson.Valid(payload), payload)
			require.NotContains(t, payload, `\u003c`)
			require.Equal(t, "error", gjson.Get(payload, "type").String())
			require.Equal(t, tc.wantType, gjson.Get(payload, "error.type").String())
			require.Contains(t, gjson.Get(payload, "error.message").String(), tc.wantMessage)
		})
	}
}
