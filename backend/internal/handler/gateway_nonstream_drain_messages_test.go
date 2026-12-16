//go:build unit

package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// releaseCountingConcurrencyCache 统计用户/账号名额的释放次数。
type releaseCountingConcurrencyCache struct {
	fakeConcurrencyCache
	userReleases    atomic.Int32
	accountReleases atomic.Int32
}

func (c *releaseCountingConcurrencyCache) ReleaseUserSlot(context.Context, int64, string) error {
	c.userReleases.Add(1)
	return nil
}

func (c *releaseCountingConcurrencyCache) ReleaseAccountSlot(context.Context, int64, string) error {
	c.accountReleases.Add(1)
	return nil
}

// blockingMessagesUpstream 收到请求后阻塞：放行时返回带用量的非流式响应（failStatus>0
// 时改为返回该错误状态码）；请求 context 被取消时返回错误（与真实 transport 一致）。
type blockingMessagesUpstream struct {
	service.HTTPUpstream
	failStatus   int
	buffered     bool
	received     chan struct{}
	release      chan struct{}
	canceled     atomic.Bool
	calls        atomic.Int32
	receivedOnce sync.Once
}

const drainMessagesResponse = `{"id":"msg_drain","type":"message","role":"assistant","model":"claude-sonnet-4.5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":321,"output_tokens":45}}`

func (u *blockingMessagesUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	u.calls.Add(1)
	u.receivedOnce.Do(func() { close(u.received) })
	select {
	case <-u.release:
		if u.failStatus > 0 {
			body := `{"type":"error","error":{"type":"api_error","message":"bad gateway"}}`
			if u.failStatus == http.StatusBadRequest {
				body = `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: 16 > 8, which is the maximum allowed number of output tokens for claude-sonnet-4.5"}}`
			}
			return &http.Response{
				StatusCode: u.failStatus,
				Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{"rid-msg-drain-err"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}
		body, contentType := drainMessagesResponse, "application/json"
		if u.buffered {
			body = compatStreamUsagePartialStream + compatStreamUsageCompletion
			contentType = "text/event-stream"
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{contentType}, "X-Request-Id": []string{"rid-msg-drain"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	case <-req.Context().Done():
		u.canceled.Store(true)
		return nil, errors.New("upstream request canceled: " + req.Context().Err().Error())
	}
}

type drainMessagesHarness struct {
	handler     *GatewayHandler
	upstream    *blockingMessagesUpstream
	usageRepo   *openAIWSUsageHandlerUsageLogRepoStub
	billingRepo *compatStreamUsageBillingRepo
	concurrency *releaseCountingConcurrencyCache
	apiKey      *service.APIKey
	logs        *observer.ObservedLogs
	logger      *zap.Logger
}

type drainHarnessOptions struct {
	timeoutSeconds int
	passthrough    bool // true：账号开 anthropic_passthrough；false：走 gateway_forward 的常规非流式路径
	failStatus     int  // >0：上游放行后返回该错误状态码
}

func newDrainMessagesHarness(t *testing.T, timeoutSeconds int) *drainMessagesHarness {
	return newDrainMessagesHarnessWith(t, drainHarnessOptions{timeoutSeconds: timeoutSeconds, passthrough: true})
}

func newDrainMessagesHarnessWith(t *testing.T, opts drainHarnessOptions) *drainMessagesHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	groupID := int64(9700)
	group := &service.Group{
		ID: groupID, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive,
		RateMultiplier: 1, SubscriptionType: service.SubscriptionTypeStandard,
	}
	rate := 1.0
	extra := map[string]any{}
	if opts.passthrough {
		extra["anthropic_passthrough"] = true
	}
	account := &service.Account{
		ID: 9701, Name: "drain-acct", Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1, RateMultiplier: &rate,
		Credentials:   map[string]any{"api_key": "test-key"},
		Extra:         extra,
		AccountGroups: []service.AccountGroup{{AccountID: 9701, GroupID: groupID}},
	}
	cfg := &config.Config{}
	cfg.Security = config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}
	cfg.Gateway.NonStreamClientDisconnectTimeout = opts.timeoutSeconds

	upstream := &blockingMessagesUpstream{failStatus: opts.failStatus, received: make(chan struct{}), release: make(chan struct{})}
	usageRepo := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 4)}
	billingRepo := &compatStreamUsageBillingRepo{}
	concurrency := &releaseCountingConcurrencyCache{}
	concurrencyService := service.NewConcurrencyService(concurrency)
	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account}}, nil, nil, nil, nil)
	gw := service.NewGatewayService(
		nil, &fakeGroupRepo{group: group}, usageRepo, billingRepo, nil, nil, nil, nil, cfg,
		snapshot, concurrencyService, service.NewBillingService(cfg, nil), nil, nil, nil, upstream,
		service.NewDeferredService(nil, nil, 0), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	billingCache := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)
	h := &GatewayHandler{
		gatewayService: gw, billingCacheService: billingCache, cfg: cfg, maxAccountSwitches: 3,
		concurrencyHelper: NewConcurrencyHelper(concurrencyService, SSEPingFormatClaude, 0),
	}
	apiKey := &service.APIKey{ID: 9702, UserID: 9703, GroupID: &groupID, Group: group, User: &service.User{ID: 9703, Balance: 100, Concurrency: 5}}
	core, logs := observer.New(zapcore.InfoLevel)
	return &drainMessagesHarness{handler: h, upstream: upstream, usageRepo: usageRepo, billingRepo: billingRepo, concurrency: concurrency, apiKey: apiKey, logs: logs, logger: zap.New(core)}
}

func (hs *drainMessagesHarness) serve(ctx context.Context, endpoint string) <-chan struct{} {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := `{"model":"claude-sonnet-4.5","max_tokens":16,"stream":false,"messages":[{"role":"user","content":"drain test"}]}`
	hs.upstream.buffered = endpoint != "messages"
	if endpoint == "responses" {
		body = `{"model":"claude-sonnet-4.5","stream":false,"input":"hello"}`
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+endpoint, strings.NewReader(body)).WithContext(logger.IntoContext(ctx, hs.logger))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), hs.apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9703, Concurrency: 5})
	done := make(chan struct{})
	go func() {
		defer close(done)
		switch endpoint {
		case "chat/completions":
			hs.handler.ChatCompletions(c)
		case "responses":
			hs.handler.Responses(c)
		default:
			hs.handler.Messages(c)
		}
	}()
	return done
}

// disconnectAndHold 等上游收到请求后让客户端断开，并断言断开后上游未被取消、名额未释放。
func (hs *drainMessagesHarness) disconnectAndHold(t *testing.T, cancelClient context.CancelFunc) {
	t.Helper()
	select {
	case <-hs.upstream.received:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never received the request")
	}
	cancelClient()
	time.Sleep(300 * time.Millisecond)
	require.False(t, hs.upstream.canceled.Load(), "upstream request must survive the client disconnect")
	require.Equal(t, int32(0), hs.concurrency.userReleases.Load(), "user slot must stay held while waiting for upstream")
	require.Equal(t, int32(0), hs.concurrency.accountReleases.Load(), "account slot must stay held while waiting for upstream")
	require.Empty(t, hs.usageRepo.created)
}

func (hs *drainMessagesHarness) releaseAndWait(t *testing.T, done <-chan struct{}) {
	t.Helper()
	close(hs.upstream.release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not return after upstream finished")
	}
}

func TestGatewayNonStreamClientDisconnect_BillsOnceAfterUpstreamFinishes(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint string
		passthrough    bool
		input, output  int
	}{
		{"passthrough", "messages", true, 321, 45},
		{"messages", "messages", false, 321, 45},
		{"buffered chat", "chat/completions", false, 12, 7},
		{"buffered responses", "responses", false, 12, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hs := newDrainMessagesHarnessWith(t, drainHarnessOptions{timeoutSeconds: 180, passthrough: tc.passthrough})
			clientCtx, cancelClient := context.WithCancel(context.Background())
			defer cancelClient()
			done := hs.serve(clientCtx, tc.endpoint)
			hs.disconnectAndHold(t, cancelClient)
			hs.releaseAndWait(t, done)
			require.Len(t, hs.usageRepo.created, 1)
			entry := <-hs.usageRepo.created
			require.Equal(t, tc.input, entry.InputTokens)
			require.Equal(t, tc.output, entry.OutputTokens)
			require.Positive(t, entry.TotalCost)
			hs.billingRepo.mu.Lock()
			defer hs.billingRepo.mu.Unlock()
			require.Len(t, hs.billingRepo.commands, 1)
			require.Equal(t, tc.input, hs.billingRepo.commands[0].InputTokens)
			require.Equal(t, tc.output, hs.billingRepo.commands[0].OutputTokens)
			require.Equal(t, int32(1), hs.upstream.calls.Load(), "no failover or retry after the client left")
			require.Equal(t, int32(1), hs.concurrency.userReleases.Load(), "user slot released exactly once")
			require.Equal(t, int32(1), hs.concurrency.accountReleases.Load(), "account slot released exactly once")

			billed := hs.logs.FilterMessage("gateway.nonstream_client_disconnected_billed").All()
			require.Len(t, billed, 1)
			fields := billed[0].ContextMap()
			require.Equal(t, int64(9701), fields["account_id"])
			require.Equal(t, int64(tc.input), fields["input_tokens"])
			require.Empty(t, hs.logs.FilterMessage("gateway.nonstream_client_disconnected_unbilled").All())
		})
	}
}

// 客户端断开后上游报错时不换号、重试或计费，名额各释放一次。
func TestGatewayMessagesNonStreamClientDisconnect_UpstreamErrorAfterDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint string
		passthrough    bool
		status         int
	}{
		{"passthrough", "messages", true, http.StatusBadGateway},
		{"messages", "messages", false, http.StatusBadGateway},
		{"rectifiable max_tokens", "messages", false, http.StatusBadRequest},
		{"buffered chat", "chat/completions", false, http.StatusBadGateway},
		{"buffered responses", "responses", false, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hs := newDrainMessagesHarnessWith(t, drainHarnessOptions{timeoutSeconds: 180, passthrough: tc.passthrough, failStatus: tc.status})
			clientCtx, cancelClient := context.WithCancel(context.Background())
			defer cancelClient()

			done := hs.serve(clientCtx, tc.endpoint)
			hs.disconnectAndHold(t, cancelClient)
			hs.releaseAndWait(t, done)

			require.Empty(t, hs.billingRepo.commands)
			require.Equal(t, int32(1), hs.upstream.calls.Load(), "no account switch or same-account retry after the client left")
			require.Empty(t, hs.usageRepo.created, "no usage log for an upstream error")
			require.Equal(t, int32(1), hs.concurrency.userReleases.Load(), "user slot released exactly once")
			require.Equal(t, int32(1), hs.concurrency.accountReleases.Load(), "account slot released exactly once")

			unbilled := hs.logs.FilterMessage("gateway.nonstream_client_disconnected_unbilled").All()
			require.Len(t, unbilled, 1)
			require.Equal(t, zapcore.WarnLevel, unbilled[0].Level)
			fields := unbilled[0].ContextMap()
			require.Equal(t, "upstream_status", fields["reason"])
			require.Equal(t, int64(tc.status), fields["upstream_status_code"])
			require.Equal(t, int64(9701), fields["account_id"])
			require.Equal(t, "drain-acct", fields["account_name"])
			require.Equal(t, "claude-sonnet-4.5", fields["model"])
			require.GreaterOrEqual(t, fields["waited_after_disconnect_ms"], int64(250))
			require.Empty(t, hs.logs.FilterMessage("gateway.nonstream_client_disconnected_billed").All())
		})
	}
}

func TestGatewayMessagesNonStreamClientDisconnect_DisabledKeepsOldBehavior(t *testing.T) {
	hs := newDrainMessagesHarness(t, 0)
	clientCtx, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()

	done := hs.serve(clientCtx, "messages")
	select {
	case <-hs.upstream.received:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never received the request")
	}

	cancelClient()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not return after the client left")
	}
	require.True(t, hs.upstream.canceled.Load(), "with the feature off the upstream request follows the client")
	require.Equal(t, int32(1), hs.upstream.calls.Load(), "no failover after the client left")
	require.Empty(t, hs.billingRepo.commands)
	require.Empty(t, hs.usageRepo.created)
	require.Equal(t, int32(1), hs.concurrency.userReleases.Load())
	require.Equal(t, int32(1), hs.concurrency.accountReleases.Load())
}
