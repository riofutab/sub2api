//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCountTokensVertexServiceAccountReturnsNotFoundWithoutUpstream(t *testing.T) {
	groupID := int64(77)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive}
	account := &service.Account{ID: 88, Platform: service.PlatformAnthropic, Type: service.AccountTypeServiceAccount, Status: service.StatusActive, Schedulable: true, Concurrency: 1,
		AccountGroups: []service.AccountGroup{{AccountID: 88, GroupID: groupID}},
		Credentials:   map[string]any{"project_id": "vertex-proj", "location": "us-east5"},
	}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	settings := service.NewSettingService(&fastCountTokensSettings{policy: `{"rules":[]}`}, cfg)
	sessions := &fastCountTokensSessions{}
	upstream := &fastCountTokensTransport{}
	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account}}, nil, nil, nil, nil)
	gateway := service.NewGatewayService(
		nil, &fakeGroupRepo{group: group}, nil, nil, nil, nil, nil, nil, cfg, snapshot,
		nil, nil, nil, nil, nil, upstream, nil, nil, sessions, nil, nil, settings,
		nil, nil, nil, nil, nil, nil,
	)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	h := &GatewayHandler{gatewayService: gateway, billingCacheService: billing, cfg: cfg}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 99, UserID: 100, GroupID: &groupID, Group: group, User: &service.User{ID: 100}})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 100, Concurrency: 1})

	h.CountTokens(c)

	require.Equal(t, http.StatusNotFound, recorder.Code, recorder.Body.String())
	require.Equal(t, "error", gjson.GetBytes(recorder.Body.Bytes(), "type").String(), recorder.Body.String())
	require.Equal(t, "not_found_error", gjson.GetBytes(recorder.Body.Bytes(), "error.type").String(), recorder.Body.String())
	require.Contains(t, gjson.GetBytes(recorder.Body.Bytes(), "error.message").String(), "count_tokens")
	require.Zero(t, upstream.calls)
}
