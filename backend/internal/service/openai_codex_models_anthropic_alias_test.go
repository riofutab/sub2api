package service

import "testing"

func TestCodexImageInputRequiresClaudeModelAfterProviderPrefix(t *testing.T) {
	acc := &Account{Platform: PlatformAnthropic, Type: AccountTypeAPIKey}
	for id, wantsImage := range map[string]bool{
		"anthropic/company-coding-model": false,
		"claude/company-coding-model":    false,
		"anthropic/claude-sonnet-4-6":    true,
		"us.anthropic.claude-sonnet-4-6": true,
	} {
		if got := accountCodexModelSupportsImageInput(acc, id); got != wantsImage {
			t.Errorf("%s image=%t, expected %t", id, got, wantsImage)
		}
	}
}
