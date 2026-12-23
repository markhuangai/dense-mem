package modelprovider

import (
	"context"
	"strings"
)

// PromptCache is transport policy, never part of a semantic input or receipt identity.
type PromptCache struct {
	Enabled  bool   `json:"enabled"`
	Verified bool   `json:"verified"`
	Revision string `json:"revision"`
	Reason   string `json:"reason,omitempty"`
}

type PromptCacheSource interface {
	ReadPromptCache(context.Context) PromptCache
}
type cacheKey struct{}

func FreezePromptCache(ctx context.Context, source any) context.Context {
	if _, ok := ctx.Value(cacheKey{}).(PromptCache); ok || ctx.Err() != nil {
		return ctx
	}
	if reader, ok := source.(PromptCacheSource); ok {
		return WithPromptCache(ctx, reader.ReadPromptCache(ctx))
	}
	return ctx
}

func WithPromptCache(ctx context.Context, policy PromptCache) context.Context {
	if !policy.Verified {
		policy.Enabled = false
	}
	return context.WithValue(ctx, cacheKey{}, policy)
}

func CachePolicy(ctx context.Context) PromptCache {
	if p, ok := ctx.Value(cacheKey{}).(PromptCache); ok {
		return p
	}
	return PromptCache{Reason: "snapshot_unavailable"}
}

func DirectCacheSupport(protocol, base, model string) bool {
	if strings.TrimSuffix(base, "/") != "https://api.openai.com/v1" {
		return false
	}
	switch protocol {
	case "openai":
		return model == "gpt-6-luna"
	case "chat":
		switch model {
		case "gpt-5.6", "gpt-6-luna":
			return true
		}
	}
	return false
}

type CacheDiagnostics struct {
	PromptCache
	Supported    bool   `json:"supported"`
	Mode         string `json:"mode"`
	CachedTokens *int64 `json:"cached_tokens,omitempty"`
}

func (p PromptCache) Resolve(supported bool) CacheDiagnostics {
	mode := "provider_managed"
	if supported {
		mode = "explicit"
		if p.Verified && p.Enabled {
			mode = "provider_default"
		}
	}
	return CacheDiagnostics{PromptCache: p, Supported: supported, Mode: mode}
}

func StructuredCache(ctx context.Context, transport any, model string) CacheDiagnostics {
	t, ok := transport.(interface{ SupportsPromptCache(string) bool })
	return CachePolicy(ctx).Resolve(ok && t.SupportsPromptCache(model))
}
