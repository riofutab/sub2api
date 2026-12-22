package service

import "context"

// A group can contain native System One accounts. The OpenAI route uses
// the existing Decisions bridge and must not enter native dispatch.
func PlatformSupportsSystemOne(platform string) bool {
	return platform == PlatformTypeSafe || (platform != PlatformOpenAI && isOllamaCloudUsagePlatform(platform))
}

type systemOneTargetKey struct{}

// WithSystemOneTarget binds selection and forwarding to one resolved platform.
func WithSystemOneTarget(ctx context.Context, platform string) context.Context {
	return context.WithValue(ctx, systemOneTargetKey{}, platform)
}

func systemOneTarget(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	platform, ok := ctx.Value(systemOneTargetKey{}).(string)
	return platform, ok
}
