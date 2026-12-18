package service

import (
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// This signal is internal to an uncommitted, eligible HTTP streaming attempt.
// The caller owns the shared HTTP/SSE retry budget and request sanitization.
type openAIEncryptedContentRecoverySignal struct {
	payload   []byte
	eventType string
}

func (*openAIEncryptedContentRecoverySignal) Error() string {
	return "upstream rejected encrypted reasoning before output"
}

type openAIEncryptedContentRecoveryContextKey struct{}

func isOpenAIInvalidEncryptedContentError(code, message string) bool {
	return code == "invalid_encrypted_content" || (code == "thinking_signature_invalid" &&
		strings.Contains(message, "The encrypted content") && strings.Contains(message, "could not be verified") &&
		strings.Contains(message, "could not be decrypted or parsed")) ||
		openAIEncryptedContentHydrationFailedMessage(message) ||
		(code == "" && isOpenAIInvalidEncryptedReasoningMessage(message))
}

// isOpenAIInvalidEncryptedContentHTTPError 是 HTTP 400 响应上的同一判定，错误码取自响应体。
func isOpenAIInvalidEncryptedContentHTTPError(statusCode int, upstreamMsg string, body []byte) bool {
	if statusCode != http.StatusBadRequest {
		return false
	}
	if strings.TrimSpace(upstreamMsg) == "" {
		upstreamMsg = extractUpstreamErrorMessage(body)
	}
	return isOpenAIInvalidEncryptedContentError(strings.TrimSpace(extractUpstreamErrorCode(body)), upstreamMsg)
}

// openAIRequestHasUnhydratableEncryptedContent 判断请求是否带可在 invalid_encrypted_content
// 重试时剥离的密文：reasoning/compaction 项，或 Codex agent_message 的 encrypted_content 片段。
func openAIRequestHasUnhydratableEncryptedContent(body []byte) bool {
	return openAIRequestHasEncryptedReasoning(body) || openAIRequestBodyHasAccountBoundEncryptedContent(body)
}

func isOpenAIInvalidEncryptedContentSSE(payload []byte, eventType string) bool {
	if !gjson.ValidBytes(payload) {
		return false
	}
	path := ""
	switch eventType {
	case "response.failed":
		path = "response.error."
	case "error":
		if gjson.GetBytes(payload, "error").IsObject() {
			path = "error."
		}
	default:
		return false
	}
	return isOpenAIInvalidEncryptedContentError(gjson.GetBytes(payload, path+"code").String(), gjson.GetBytes(payload, path+"message").String())
}

func openAIRequestHasEncryptedReasoning(body []byte) bool {
	input := gjson.GetBytes(body, "input")
	has := func(item gjson.Result) bool {
		switch strings.TrimSpace(item.Get("type").String()) {
		case "reasoning", "compaction", "compaction_summary":
			return item.Get("encrypted_content").Exists()
		default:
			return false
		}
	}
	if input.IsObject() {
		return has(input)
	}
	if input.IsArray() {
		for _, item := range input.Array() {
			if has(item) {
				return true
			}
		}
	}
	return false
}

// 一些中继仅在错误消息里说明加密推理失效，已有明确错误码时仍按错误码处理。
func isOpenAIInvalidEncryptedReasoningMessage(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "invalid encrypted reasoning")
}
