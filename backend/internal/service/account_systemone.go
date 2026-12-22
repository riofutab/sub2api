package service

import (
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/typesafe"
)

const SystemOneAllowedModelsExtraKey = "allowed_models"

// IsSystemOneCapable checks the actual upstream. Local Ollama Cloud keys
// share a platform with ordinary API keys, which cannot receive this protocol.
func (a *Account) IsSystemOneCapable() bool {
	return a != nil && a.Type == AccountTypeAPIKey &&
		(a.IsTypeSafe() || (a.Platform != PlatformOpenAI && IsOllamaCloudUsageAccount(a)))
}

// Treat a missing or malformed list as unconfigured. Only TypeSafe has a
// backwards-compatible default when neither an allowlist nor a mapping exists.
func (a *Account) supportsSystemOneModel(model string) bool {
	if !a.IsSystemOneCapable() {
		return false
	}
	if mapping := a.GetModelMapping(); len(mapping) > 0 {
		return mappingSupportsRequestedModel(mapping, model)
	}
	if allowed := a.GetConfiguredAllowedModels(); len(allowed) > 0 {
		return slices.Contains(allowed, strings.TrimSpace(model))
	}
	return a.IsTypeSafe() && model == typesafe.JevLatestModel
}

// GetConfiguredAllowedModels reads extra.allowed_models in JSON or Go form.
func (a *Account) GetConfiguredAllowedModels() []string {
	if a == nil {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	appendModel := func(model string) {
		model = strings.TrimSpace(model)
		if _, dup := seen[model]; dup || model == "" {
			return
		}
		seen[model] = struct{}{}
		out = append(out, model)
	}
	switch list := a.Extra[SystemOneAllowedModelsExtraKey].(type) {
	case []any:
		for _, item := range list {
			model, ok := item.(string)
			if !ok {
				return nil
			}
			appendModel(model)
		}
	case []string:
		for _, model := range list {
			appendModel(model)
		}
	}
	return out
}

func (a *Account) GetSystemOneAPIKey() string {
	if !a.IsSystemOneCapable() {
		return ""
	}
	if a.IsTypeSafe() {
		return a.GetTypeSafeAPIKey()
	}
	return strings.TrimSpace(a.GetCredential("api_key"))
}

func (a *Account) GetSystemOneBaseURL() string {
	if !a.IsSystemOneCapable() {
		return ""
	}
	if a.IsTypeSafe() {
		return a.GetTypeSafeBaseURL()
	}
	// Use only the exact URL validated by IsOllamaCloudUsageAccount.
	return strings.TrimSuffix(strings.TrimSpace(a.GetCredential("base_url")), "/v1")
}
