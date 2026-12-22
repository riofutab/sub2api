//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChannelModelFilterMatchesChannelPricing(t *testing.T) {
	ctx := context.Background()
	const groupID int64 = 10
	channel := Channel{
		ID: 1, Status: StatusActive, GroupIDs: []int64{groupID}, RestrictModels: true,
		ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-5.6-luna", "local", "local:priced"}}},
	}
	channels := newTestChannelService(makeStandardRepo(channel, map[int64]string{groupID: PlatformOpenAI}))
	pricing := NewModelPricingResolver(channels, nil)
	filter := channels.modelListingFilter(ctx, groupID)
	require.NotNil(t, filter)
	for _, tc := range []struct {
		model string
		want  bool
	}{
		{"gpt-5.6-luna-high", true},
		{"gpt-5.6-sol-high", false},
		{"local", true},
		{"local:priced", true},
		{"local:other", false},
	} {
		priced := pricing.lookupChannelPricingNormalized(ctx, groupID, tc.model) != nil
		require.Equal(t, tc.want, priced, tc.model)
		require.Equal(t, priced, filter(tc.model), tc.model)
		require.Equal(t, !priced, channels.IsModelRestricted(ctx, groupID, tc.model), tc.model)
	}
}

func TestChannelModelFilterCompositeOwnershipMatchesResolver(t *testing.T) {
	ctx := context.Background()
	groupID := int64(42)
	accounts := []Account{
		{Platform: PlatformDeepseek, Credentials: map[string]any{"model_mapping": map[string]any{
			"same-platform": "ds-first", "gpt-ambiguous": "ds", "gpt-*": "ds", "gpt-fallback": " ",
		}}},
		{Platform: PlatformDeepseek, Credentials: map[string]any{"model_mapping": map[string]string{"same-platform": "ds-second"}}},
		{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"model_mapping": map[string]any{"gpt-ambiguous": "gpt-5.4"}}},
	}
	channel := Channel{
		ID: 1, Status: StatusActive, GroupIDs: []int64{groupID}, RestrictModels: true,
		ModelPricing: []ChannelModelPricing{
			{Platform: PlatformDeepseek, Models: []string{"same-platform", "gpt-ambiguous"}},
			{Platform: PlatformOpenAI, Models: []string{"gpt-ambiguous", "gpt-fallback", "gpt-detected"}},
		},
	}
	s := &GatewayService{
		accountRepo:       splitCodexModelsAccountRepo{catalog: map[int64][]Account{groupID: accounts}},
		channelService:    newTestChannelService(makeStandardRepo(channel, map[int64]string{groupID: PlatformComposite})),
		compositeResolver: NewCompositeRouteResolver(nil),
	}
	s.compositeResolver.SetModelOwnershipResolver(s.resolveCompositeModelOwnership)
	filter := s.CodexChannelModelFilter(ctx, &groupID)
	require.NotNil(t, filter)
	ids := []string{"same-platform", "gpt-ambiguous", "gpt-fallback", "gpt-detected", "unknown"}
	require.Equal(t, []string{"same-platform", "gpt-fallback", "gpt-detected"}, filter.FilterIDs(ids))
	for _, id := range ids {
		decision, err := s.compositeResolver.Resolve(ctx, groupID, id, CompositeRouteEndpointResponses)
		require.NoError(t, err)
		allowed := decision.Matched && !s.checkChannelPricingRestriction(WithCompositeRouteDecision(ctx, decision), &groupID, decision.UpstreamModel)
		require.Equal(t, allowed, filter(id), id)
	}
}

func TestChannelModelFilterPinnedAndCodexETag(t *testing.T) {
	ctx := context.Background()
	account := newCodexModelsAPIKeyTestAccount("https://models.example/v1")
	account.Status, account.Schedulable = StatusActive, true
	s := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(*http.Request, string, int64, int) (*http.Response, error) {
		return ordinaryModelsUpstreamResponse(`{"data":[{"id":"public","extra":true},{"id":"other"}]}`), nil
	}})
	group := &Group{ID: 10, Platform: PlatformOpenAI, CodexModelsManifestConfig: GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{account.ID}}}
	s.accountRepo = splitCodexModelsAccountRepo{all: map[int64][]Account{group.ID: {*account}}}
	initial, _, err := s.FetchPinnedOpenAIModelsList(ctx, group, 1, "")
	require.NoError(t, err)
	require.Contains(t, string(initial.Body), "other")
	channel := Channel{ID: 1, Status: StatusActive, GroupIDs: []int64{group.ID}, RestrictModels: true,
		ModelPricing: []ChannelModelPricing{{Platform: group.Platform, Models: []string{"public"}}},
	}
	s.channelService = newTestChannelService(makeStandardRepo(channel, map[int64]string{group.ID: group.Platform}))
	filtered, _, err := s.FetchPinnedOpenAIModelsList(ctx, group, 1, initial.ETag)
	require.NoError(t, err)
	require.False(t, filtered.NotModified)
	require.NotEqual(t, initial.ETag, filtered.ETag)
	require.JSONEq(t, `{"object":"list","data":[{"id":"public","object":"model","created":0,"owned_by":"openai","extra":true}]}`, string(filtered.Body))
	again, _, err := s.FetchPinnedOpenAIModelsList(ctx, group, 1, filtered.ETag)
	require.NoError(t, err)
	require.True(t, again.NotModified)

	body := []byte(`{"models":[{"slug":"public","extra":true},{"slug":"other"}],"metadata":{"version":1}}`)
	manifest := &OpenAIModelsResponse{Body: body, ETag: codexModelsManifestBodyETag(body)}
	require.NoError(t, s.MergeGroupConfiguredCodexModels(ctx, group, manifest, manifest.ETag))
	require.False(t, manifest.NotModified)
	require.JSONEq(t, `{"models":[{"slug":"public","extra":true}],"metadata":{"version":1}}`, string(manifest.Body))
	require.Equal(t, codexModelsManifestBodyETag(manifest.Body), manifest.ETag)
}
