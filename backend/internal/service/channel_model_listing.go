package service

import (
	"context"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/domain"
)

// ChannelModelFilter 按渠道的调度前规则筛选公开模型，nil 表示不限制。
type ChannelModelFilter func(string) bool

// FilterIDs 保留公开别名和原顺序，不修改共享目录切片。
func (f ChannelModelFilter) FilterIDs(ids []string) []string {
	if f == nil {
		return ids
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if f(id) {
			out = append(out, id)
		}
	}
	return out
}

// ChannelModelFilter 只用于客户端目录，在分组筛选和默认模型补全后执行。
// 不改变账号模型缓存和管理端的映射候选项。
func (s *GatewayService) ChannelModelFilter(ctx context.Context, groupID *int64) ChannelModelFilter {
	return s.channelModelFilterForEndpoint(ctx, groupID, "")
}

// CodexChannelModelFilter 按 Codex Responses 端点作用域筛选公开模型目录。
func (s *GatewayService) CodexChannelModelFilter(ctx context.Context, groupID *int64) ChannelModelFilter {
	return s.channelModelFilterForEndpoint(ctx, groupID, CompositeRouteEndpointResponses)
}

func (s *GatewayService) channelModelFilterForEndpoint(ctx context.Context, groupID *int64, endpoint string) ChannelModelFilter {
	if s == nil || groupID == nil || s.channelService == nil {
		return nil
	}
	lk := s.channelService.lookupListingChannel(ctx, *groupID)
	if lk == nil {
		return nil
	}
	if lk.platform == PlatformComposite {
		return s.compositeChannelModelFilter(ctx, lk, *groupID, endpoint)
	}
	return func(id string) bool {
		return allowsChannelListingModel(lk, *groupID, lk.platform, id)
	}
}

func (s *ChannelService) modelListingFilter(ctx context.Context, groupID int64) ChannelModelFilter {
	lk := s.lookupListingChannel(ctx, groupID)
	if lk == nil {
		return nil
	}
	return func(id string) bool {
		return allowsChannelListingModel(lk, groupID, lk.platform, id)
	}
}

func (s *ChannelService) lookupListingChannel(ctx context.Context, groupID int64) *channelLookup {
	if s == nil {
		return nil
	}
	lk, err := s.lookupGroupChannel(ctx, groupID)
	if err != nil || lk == nil || !lk.channel.RestrictModels {
		return nil
	}
	// upstream 计费依赖选中账号的映射，与调度前检查一致，留到逐账号调度时判断。
	if lk.channel.BillingModelSource == BillingModelSourceUpstream {
		return nil
	}
	return lk
}

func allowsChannelListingModel(lk *channelLookup, groupID int64, platform, id string) bool {
	if platform == PlatformAnthropic {
		id = normalizeClaudeCodeLongContextModel(id)
	}
	mapping := resolveMappingForPlatform(lk, groupID, platform, id)
	billed := billingModelForRestriction(mapping.BillingModelSource, id, mapping.MappedModel)
	return billed == "" || !checkRestrictedForPlatform(lk, groupID, platform, billed)
}

// compositeChannelModelFilter 对齐 composite 分组调度前的路由解析与平台作用域检查：
// 1. 显式路由按目标平台与改写后的 UpstreamModel 检查渠道映射及定价；
// 2. 账号显式映射必须有唯一的平台归属，跨平台同名时需显式路由消歧；
// 3. 未声明的模型回退内置平台探测器，在其对应平台作用域内校验。
func (s *GatewayService) compositeChannelModelFilter(
	ctx context.Context,
	lk *channelLookup,
	groupID int64,
	endpoint string,
) ChannelModelFilter {
	var enabledRoutes []CompositeModelRoute
	routesLoaded := true
	if s.compositeResolver != nil && s.compositeResolver.repo != nil {
		rawRoutes, err := s.compositeResolver.repo.ListByGroup(ctx, groupID, false)
		if err != nil {
			routesLoaded = false
		} else {
			enabledRoutes = make([]CompositeModelRoute, 0, len(rawRoutes))
			for _, route := range rawRoutes {
				if route.Enabled {
					enabledRoutes = append(enabledRoutes, route)
				}
			}
		}
	}

	var accounts []Account
	accountsLoaded := true
	if s.accountRepo != nil {
		var err error
		accounts, err = s.accountRepo.ListModelAvailabilityCandidates(ctx, &groupID, domain.ConcretePlatformIDs(), false)
		if err != nil {
			accountsLoaded = false
		}
	}

	owners := compositeListingModelOwners(accounts)
	normalizedEndpoint := ""
	if strings.TrimSpace(endpoint) != "" {
		normalizedEndpoint = normalizeCompositeRouteEndpoint(endpoint)
	}

	return func(id string) bool {
		id = strings.TrimSpace(id)
		if id == "" {
			return false
		}

		if normalizedEndpoint != "" {
			if routesLoaded {
				if route, ok := matchCompositeRoute(enabledRoutes, id, normalizedEndpoint); ok {
					return allowsCompositeRouteTarget(lk, groupID, route, id)
				}
			}
			allowed, resolved := allowsCompositeNonRouteModel(lk, groupID, owners, accounts, accountsLoaded, id, false)
			if !resolved && !routesLoaded {
				return true
			}
			return allowed
		}

		if routesLoaded {
			hasAnyRoute, specificEndpoints := matchingCompositeRouteEndpoints(enabledRoutes, id)
			if hasAnyRoute || len(specificEndpoints) > 0 {
				if hasAnyRoute {
					if route, ok := matchCompositeRoute(enabledRoutes, id, CompositeRouteEndpointAny); ok &&
						allowsCompositeRouteTarget(lk, groupID, route, id) {
						return true
					}
				}
				for _, ep := range specificEndpoints {
					if route, ok := matchCompositeRoute(enabledRoutes, id, ep); ok &&
						allowsCompositeRouteTarget(lk, groupID, route, id) {
						return true
					}
				}
				if hasAnyRoute {
					return false
				}
				allowed, _ := allowsCompositeNonRouteModel(lk, groupID, owners, accounts, accountsLoaded, id, true)
				return allowed
			}
		}

		allowed, resolved := allowsCompositeNonRouteModel(lk, groupID, owners, accounts, accountsLoaded, id, false)
		if !resolved && !routesLoaded {
			return true
		}
		return allowed
	}
}

func matchingCompositeRouteEndpoints(routes []CompositeModelRoute, model string) (bool, []string) {
	hasAny := false
	var specific []string
	for _, route := range routes {
		publicModel := strings.TrimSpace(route.PublicModel)
		if publicModel == "" {
			continue
		}
		matched := false
		switch normalizeCompositeRouteMatchType(route.MatchType) {
		case CompositeRouteMatchPrefix:
			matched = strings.HasPrefix(model, publicModel)
		case CompositeRouteMatchExact:
			matched = model == publicModel
		}
		if !matched {
			continue
		}
		ep := normalizeCompositeRouteEndpoint(route.Endpoint)
		if ep == CompositeRouteEndpointAny {
			hasAny = true
			continue
		}
		if !slices.Contains(specific, ep) {
			specific = append(specific, ep)
		}
	}
	return hasAny, specific
}

func allowsCompositeRouteTarget(lk *channelLookup, groupID int64, route CompositeModelRoute, publicModel string) bool {
	upstreamModel := strings.TrimSpace(route.UpstreamModel)
	if upstreamModel == "" {
		upstreamModel = publicModel
	}
	targetPlatform := strings.TrimSpace(route.TargetPlatform)
	if isConcreteRequestPlatform(targetPlatform) {
		return allowsChannelListingModel(lk, groupID, targetPlatform, upstreamModel)
	}
	if detected, ok := DetectModelPlatform(upstreamModel); ok {
		return allowsChannelListingModel(lk, groupID, detected, upstreamModel)
	}
	return allowsChannelListingModel(lk, groupID, PlatformComposite, upstreamModel)
}

func allowsCompositeNonRouteModel(
	lk *channelLookup,
	groupID int64,
	owners map[string]string,
	accounts []Account,
	accountsLoaded bool,
	id string,
	requireServable bool,
) (allowed bool, resolved bool) {
	if !accountsLoaded {
		if detected, ok := DetectModelPlatform(id); ok {
			return allowsChannelListingModel(lk, groupID, detected, id), true
		}
		return true, false
	}

	if platform, claimed := owners[id]; claimed {
		return platform != "" && allowsChannelListingModel(lk, groupID, platform, id), true
	}

	detected, ok := DetectModelPlatform(id)
	if !ok {
		return false, false
	}
	if requireServable && !compositeHasFallbackDetectorAccount(accounts, detected, id) {
		return false, true
	}
	return allowsChannelListingModel(lk, groupID, detected, id), true
}

// 与 resolveCompositeModelOwnership 使用同一份原始精确映射。一次构建目录索引，
// 避免为每个模型重新查账号。空平台表示跨平台歧义，不能再靠模型名前缀猜测。
func compositeListingModelOwners(accounts []Account) map[string]string {
	owners := make(map[string]string)
	for i := range accounts {
		account := &accounts[i]
		if !isConcreteRequestPlatform(account.Platform) {
			continue
		}
		for model, target := range stringMappingFromRaw(account.Credentials["model_mapping"]) {
			if strings.TrimSpace(target) == "" {
				continue
			}
			if platform, exists := owners[model]; exists && platform != account.Platform {
				owners[model] = ""
			} else {
				owners[model] = account.Platform
			}
		}
	}
	return owners
}

func compositeHasFallbackDetectorAccount(accounts []Account, detectedPlatform, model string) bool {
	if len(accounts) == 0 {
		return true
	}
	useMixed := detectedPlatform == PlatformAnthropic || detectedPlatform == PlatformGemini
	for i := range accounts {
		account := &accounts[i]
		mixed := useMixed && account.Platform == PlatformAntigravity && account.IsMixedSchedulingEnabled()
		if (account.Platform == detectedPlatform || mixed) && account.IsModelSupported(model) {
			return true
		}
	}
	return false
}
