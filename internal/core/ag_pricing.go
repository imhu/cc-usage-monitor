package core

import (
	"strings"
	"time"
)

type AGModelPrice struct {
	InputPerMillion         float64
	CacheReadPerMillion     float64
	OutputPerMillion        float64
	LongContextThreshold    int64
	LongInputPerMillion     float64
	LongCacheReadPerMillion float64
	LongOutputPerMillion    float64
}

func (p AGModelPrice) EffectiveRates(requestTotalInput int64) (input, cacheRead, output float64) {
	if p.LongContextThreshold > 0 && requestTotalInput > p.LongContextThreshold &&
		p.LongInputPerMillion > 0 && p.LongOutputPerMillion > 0 {
		return p.LongInputPerMillion, p.LongCacheReadPerMillion, p.LongOutputPerMillion
	}
	return p.InputPerMillion, p.CacheReadPerMillion, p.OutputPerMillion
}

func (p AGModelPrice) CostUSD(uncachedInput, cacheRead, output int64) float64 {
	inRate, cacheRate, outRate := p.EffectiveRates(uncachedInput + cacheRead)
	return (float64(uncachedInput)*inRate +
		float64(cacheRead)*cacheRate +
		float64(output)*outRate) / 1_000_000.0
}

func (p AGModelPrice) CacheSavingsUSD(cacheRead int64, uncachedInput ...int64) float64 {
	if cacheRead <= 0 {
		return 0
	}
	var uncached int64
	if len(uncachedInput) > 0 {
		uncached = uncachedInput[0]
	}
	inRate, cacheRate, _ := p.EffectiveRates(uncached + cacheRead)
	savedPerMillion := inRate - cacheRate
	if savedPerMillion <= 0 {
		return 0
	}
	return float64(cacheRead) * savedPerMillion / 1_000_000.0
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// NormalizeAGPricingKey normalizes model identifiers (`models/` prefixes, `Orchestrator (...)`,
// `-n`, 8-digit release dates, effort tiers, and hyphen/version variants) using the active catalog.
func NormalizeAGPricingKey(rawModel string) string {
	return DefaultAGCatalogRegistry.Current().NormalizePricingKey(rawModel)
}

// IsGeminiQuotaFamily returns true when rawModel belongs to the Gemini quota bucket
// (excluding Claude / GPT / o-series 3P models).
func IsGeminiQuotaFamily(rawModel string) bool {
	return DefaultAGCatalogRegistry.Current().IsGeminiQuotaFamily(rawModel)
}

// IsAGGemini4Model returns true if rawModel belongs to the Gemini 4 series
// (including Gemini Helium and no-`4` official display names).
func IsAGGemini4Model(rawModel string) bool {
	return DefaultAGCatalogRegistry.Current().IsGemini4Model(rawModel)
}

func AGPriceFor(model string) *AGModelPrice {
	return AGPriceForAt(model, time.Now().UTC())
}

// AGPriceForAt returns published API list pricing (USD / 1M tokens) at timestamp at
// from the active catalog snapshot, or nil for unknown models (never fabricate prices).
func AGPriceForAt(model string, at time.Time) *AGModelPrice {
	return DefaultAGCatalogRegistry.Current().PriceForAt(model, at)
}

func AGModelDisplayName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "Unknown"
	}
	if strings.Contains(trimmed, " ") {
		return trimmed
	}
	parts := strings.Split(trimmed, "-")
	rendered := make([]string, 0, len(parts))
	for i := 0; i < len(parts); {
		part := parts[i]
		if part == "" {
			i++
			continue
		}
		lower := strings.ToLower(part)
		switch {
		case i+1 < len(parts) && isAllASCIIDigits(part) && isAllASCIIDigits(parts[i+1]) && len(parts[i+1]) == 1:
			rendered = append(rendered, part+"."+parts[i+1])
			i += 2
		case lower == "gpt":
			rendered = append(rendered, "GPT")
			i++
		case lower == "xhigh":
			rendered = append(rendered, "XHigh")
			i++
		case strings.HasPrefix(lower, "o") && len(lower) >= 2 && isAllASCIIDigits(lower[1:]):
			rendered = append(rendered, lower)
			i++
		default:
			rendered = append(rendered, strings.ToUpper(part[:1])+part[1:])
			i++
		}
	}
	if len(rendered) == 0 {
		return trimmed
	}
	return strings.Join(rendered, " ")
}

// AGContextWindowSizeFor returns the default context window size (in tokens) for a model family.
func AGContextWindowSizeFor(model string) int64 {
	norm := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(norm, "gemini"):
		return 1_048_576
	case strings.Contains(norm, "claude"):
		if strings.Contains(norm, "1m") {
			return 1_000_000
		}
		return 200_000
	case strings.Contains(norm, "gpt-4.1"):
		return 1_048_576
	case strings.Contains(norm, "gpt-5"):
		return 400_000
	case strings.Contains(norm, "gpt-4o"):
		return 128_000
	default:
		return 1_048_576
	}
}
