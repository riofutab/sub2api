package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Only the last confirmed rejection per API key, account, model and session
// is retained. Neither the key nor the value contains plaintext client data.
type ClaudeSignatureSessionCache interface {
	GetRejectedThinkingBlock(ctx context.Context, key string) (string, error)
	SetRejectedThinkingBlock(ctx context.Context, key, fingerprint string, ttl time.Duration) error
}

const signatureSessionCacheTimeout = 150 * time.Millisecond

var invalidThinkingSignaturePath = regexp.MustCompile("(?i)^messages\\.([0-9]{1,8})\\.content\\.([0-9]{1,8}):\\s*invalid `?signature`? in `?thinking`? block\\b")

func claudeSignatureSessionKey(c *gin.Context, metadataUserID string, sc *SessionContext, account *Account, model string) string {
	if sc == nil || sc.APIKeyID <= 0 || account == nil || account.ID <= 0 ||
		account.Platform != PlatformAnthropic || !ShouldRectifyThinkingSignatureError(model) ||
		(!account.IsAnthropicOAuthOrSetupToken() && account.Type != AccountTypeAPIKey) || account.IsAnthropicAPIKeyPassthroughEnabled() {
		return ""
	}
	session := ClaudeCodeSessionIDFromHeader(c)
	if session == "" {
		if uid := ParseMetadataUserID(metadataUserID); uid != nil {
			session = sanitizeSessionID(uid.SessionID)
		}
	}
	if session == "" {
		return ""
	}
	identity := fmt.Sprintf("%d:%d:%d:%s%s", sc.APIKeyID, account.ID, len(model), model, session)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
}

func (s *GatewayService) thinkingSessionEnabled(ctx context.Context, account *Account) bool {
	if s.settingService == nil {
		return false
	}
	// Signed history is common. Avoid a settings query on every request even
	// when the feature is disabled. A failed lookup skips this optimization.
	settings := s.settingService.thinkingSessionSettingsCache.get(func() (*RectifierSettings, bool) {
		dbCtx, cancel := hotPathSettingDBContext(ctx)
		defer cancel()
		cfg, err := s.settingService.GetRectifierSettings(dbCtx)
		return cfg, err == nil
	})
	if settings == nil || !settings.Enabled || !settings.ThinkingSessionEnabled {
		return false
	}
	if account.Type == AccountTypeAPIKey {
		return settings.APIKeySignatureEnabled
	}
	return settings.ThinkingSignatureEnabled
}

// Accept only an explicit path reported by the upstream for the actual wire
// body. Generic signature errors and custom API key patterns cannot seed Redis.
func rejectedThinkingFingerprint(wireBody, errorBody []byte) string {
	match := invalidThinkingSignaturePath.FindStringSubmatch(extractUpstreamErrorMessage(errorBody))
	if match == nil {
		return ""
	}
	messages := gjson.GetBytes(wireBody, "messages")
	msg := messages.Get(match[1])
	content := msg.Get("content")
	if !messages.IsArray() || msg.Get("role").Str != "assistant" || !content.IsArray() {
		return ""
	}
	return thinkingBlockFingerprint(content.Get(match[2]))
}

func thinkingBlockFingerprint(block gjson.Result) string {
	if block.Get("type").Str != "thinking" {
		return ""
	}
	signature, thought := block.Get("signature"), block.Get("thinking")
	if signature.Type != gjson.String || signature.Str == "" || thought.Type != gjson.String {
		return ""
	}
	// Including the text lets a client restore the original signed content.
	h := sha256.New()
	fmt.Fprintf(h, "%d:", len(signature.Str))
	_, _ = h.Write([]byte(signature.Str))
	_, _ = h.Write([]byte(thought.Str))
	return hex.EncodeToString(h.Sum(nil))
}

// Rewrite only exact matches, preserving encrypted blocks, other signatures,
// tool calls and top-level thinking settings byte for byte. Never mutate the
// shared ParsedRequest before the upstream accepts the rewritten body.
func rectifyRejectedThinking(body []byte, fingerprint string) ([]byte, bool) {
	if len(fingerprint) != sha256.Size*2 {
		return body, false
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body, false
	}
	var out []byte
	start := 0
	messages.ForEach(func(_, msg gjson.Result) bool {
		content := msg.Get("content")
		if msg.Get("role").Str != "assistant" || !content.IsArray() {
			return true
		}
		content.ForEach(func(_, block gjson.Result) bool {
			if thinkingBlockFingerprint(block) != fingerprint {
				return true
			}
			if out == nil {
				out = make([]byte, 0, len(body))
			}
			out = append(out, body[start:block.Index]...)
			out = append(out, `{"type":"text","text":`...)
			thought := block.Get("thinking")
			if strings.TrimSpace(thought.Str) == "" {
				out = append(out, `"(assistant content removed)"`...)
			} else {
				out = append(out, thought.Raw...)
			}
			out = append(out, '}')
			start = block.Index + len(block.Raw)
			return true
		})
		return true
	})
	if out == nil {
		return body, false
	}
	return append(out, body[start:]...), true
}
