package core

import (
	"slices"
	"strings"
	"sync"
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

var (
	agDec2026Cutoff = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	agJan2027Cutoff = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	agKeyCacheMu sync.RWMutex
	agKeyCache   = map[string]string{}

	agGemini4Codenames = map[string]string{
		"neon":        "gemini 4 neon",
		"hydrogen":    "gemini 4 hydrogen",
		"carbon":      "gemini 4 carbon",
		"argon":       "gemini 4 argon",
		"argon trial": "gemini 4 argon trial",
	}
	agLeadingNoise = map[string]bool{
		"models":       true,
		"publishers":   true,
		"google":       true,
		"anthropic":    true,
		"openai":       true,
		"orchestrator": true,
	}
	agTrailingNoise = map[string]bool{
		"n":            true,
		"minimal":      true,
		"low":          true,
		"medium":       true,
		"med":          true,
		"high":         true,
		"xhigh":        true,
		"extra":        true,
		"max":          true,
		"thinking":     true,
		"tiered":       true,
		"orchestrator": true,
		"latest":       true,
		"preview":      true,
	}
)

// NormalizeAGPricingKey normalizes model identifiers (`models/` prefixes, `Orchestrator (...)`,
// `-n`, 8-digit release dates, effort tiers, and hyphen/version variants) into a canonical
// lowercase space-separated key used for pricing & quota-family lookups.
func NormalizeAGPricingKey(rawModel string) string {
	agKeyCacheMu.RLock()
	if cached, ok := agKeyCache[rawModel]; ok {
		agKeyCacheMu.RUnlock()
		return cached
	}
	agKeyCacheMu.RUnlock()

	computed := computeAGNormalizedKey(rawModel)

	agKeyCacheMu.Lock()
	if len(agKeyCache) >= 2048 {
		agKeyCache = make(map[string]string, 256)
	}
	agKeyCache[rawModel] = computed
	agKeyCacheMu.Unlock()
	return computed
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

func computeAGNormalizedKey(rawModel string) string {
	trimmed := strings.ToLower(strings.TrimSpace(rawModel))
	if trimmed == "" {
		return ""
	}
	tokens := strings.FieldsFunc(trimmed, func(r rune) bool {
		switch r {
		case '/', '-', '_', '(', ')', ' ', '\t', '\n', '\r':
			return true
		default:
			return false
		}
	})
	for len(tokens) > 1 && agLeadingNoise[tokens[0]] {
		tokens = tokens[1:]
	}
	for len(tokens) > 1 {
		last := tokens[len(tokens)-1]
		isEightDigitDate := len(last) == 8 && isAllASCIIDigits(last)
		if isEightDigitDate || agTrailingNoise[last] {
			tokens = tokens[:len(tokens)-1]
		} else {
			break
		}
	}
	merged := make([]string, 0, len(tokens))
	for i := 0; i < len(tokens); {
		tok := tokens[i]
		if i+1 < len(tokens) && isAllASCIIDigits(tok) && isAllASCIIDigits(tokens[i+1]) && len(tokens[i+1]) == 1 {
			merged = append(merged, tok+"."+tokens[i+1])
			i += 2
		} else {
			merged = append(merged, tok)
			i++
		}
	}
	joined := strings.Join(merged, " ")
	if expanded, ok := agGemini4Codenames[joined]; ok {
		return expanded
	}
	return joined
}

// IsGeminiQuotaFamily returns true when rawModel belongs to the Gemini quota bucket
// (excluding Claude / GPT / o-series 3P models).
func IsGeminiQuotaFamily(rawModel string) bool {
	key := NormalizeAGPricingKey(rawModel)
	if key == "" {
		return false
	}
	if strings.Contains(key, "claude") || strings.Contains(key, "gpt") ||
		strings.HasPrefix(key, "o1") || strings.HasPrefix(key, "o3") || strings.HasPrefix(key, "o4") {
		return false
	}
	return strings.Contains(key, "gemini") ||
		strings.Contains(key, "neon") ||
		strings.Contains(key, "hydrogen") ||
		strings.Contains(key, "carbon") ||
		strings.Contains(key, "argon")
}

// IsAGGemini4Model returns true if rawModel belongs to the Gemini 4 series
// (subject to Antigravity's three-stage background safety audit pipeline).
func IsAGGemini4Model(rawModel string) bool {
	key := NormalizeAGPricingKey(rawModel)
	if key == "" {
		return false
	}
	return strings.HasPrefix(key, "gemini 4") ||
		strings.Contains(key, "gemini 4") ||
		strings.Contains(key, "neon") ||
		strings.Contains(key, "hydrogen") ||
		strings.Contains(key, "carbon") ||
		strings.Contains(key, "argon")
}

func AGPriceFor(model string) *AGModelPrice {
	return AGPriceForAt(model, time.Now().UTC())
}

// AGPriceForAt returns published API list pricing (USD / 1M tokens) at timestamp at,
// or nil for unknown models (never fabricate prices).
func AGPriceForAt(model string, at time.Time) *AGModelPrice {
	key := NormalizeAGPricingKey(model)
	if key == "" {
		return nil
	}
	tokSlice := strings.Fields(key)
	hasTok := func(t string) bool { return slices.Contains(tokSlice, t) }

	afterDec2026 := !at.Before(agDec2026Cutoff)
	afterJan2027 := !at.Before(agJan2027Cutoff)

	ret := func(p AGModelPrice) *AGModelPrice { return &p }

	// --- Gemini 4 family ---
	if strings.Contains(key, "gemini 4 neon") {
		return ret(AGModelPrice{InputPerMillion: 3.00, CacheReadPerMillion: 0.15, OutputPerMillion: 15.00})
	}
	if strings.Contains(key, "gemini 4 hydrogen") {
		return ret(AGModelPrice{InputPerMillion: 1.50, CacheReadPerMillion: 0.075, OutputPerMillion: 7.50})
	}
	if strings.HasPrefix(key, "gemini 4 carbon") || strings.HasPrefix(key, "gemini 4 argon") {
		if afterDec2026 {
			return ret(AGModelPrice{InputPerMillion: 4.00, CacheReadPerMillion: 0.20, OutputPerMillion: 20.00})
		}
		return ret(AGModelPrice{InputPerMillion: 2.00, CacheReadPerMillion: 0.10, OutputPerMillion: 10.00})
	}

	// --- Gemini 3.x / 2.x family ---
	if strings.HasPrefix(key, "gemini 3.6 flash") || strings.HasPrefix(key, "gemini 3.7 flash") || strings.HasPrefix(key, "gemini 3.8 flash") {
		if afterJan2027 {
			return ret(AGModelPrice{InputPerMillion: 1.50, CacheReadPerMillion: 0.15, OutputPerMillion: 7.50})
		}
		return ret(AGModelPrice{InputPerMillion: 0.75, CacheReadPerMillion: 0.075, OutputPerMillion: 3.75})
	}
	if strings.HasPrefix(key, "gemini 3.5 flash lite") {
		return ret(AGModelPrice{InputPerMillion: 0.30, CacheReadPerMillion: 0.03, OutputPerMillion: 2.50})
	}
	if strings.HasPrefix(key, "model tier flash lite") {
		return ret(AGModelPrice{InputPerMillion: 0.30, CacheReadPerMillion: 0.03, OutputPerMillion: 2.50})
	}
	if key == "model tier flash" || strings.HasPrefix(key, "model tier flash ") {
		return ret(AGModelPrice{InputPerMillion: 0.50, CacheReadPerMillion: 0.05, OutputPerMillion: 3.00})
	}
	if strings.HasPrefix(key, "gemini 3.1 flash lite") {
		return ret(AGModelPrice{InputPerMillion: 0.25, CacheReadPerMillion: 0.025, OutputPerMillion: 1.50})
	}
	if strings.HasPrefix(key, "gemini 2.5 flash lite") {
		return ret(AGModelPrice{InputPerMillion: 0.10, CacheReadPerMillion: 0.01, OutputPerMillion: 0.40})
	}
	if strings.HasPrefix(key, "gemini 2.5 flash") {
		return ret(AGModelPrice{InputPerMillion: 0.30, CacheReadPerMillion: 0.03, OutputPerMillion: 2.50})
	}
	if strings.HasPrefix(key, "gemini 2.0 flash") {
		return ret(AGModelPrice{InputPerMillion: 0.10, CacheReadPerMillion: 0.025, OutputPerMillion: 0.40})
	}
	if strings.HasPrefix(key, "gemini 3") && hasTok("flash") {
		return ret(AGModelPrice{InputPerMillion: 0.50, CacheReadPerMillion: 0.05, OutputPerMillion: 3.00})
	}
	if strings.HasPrefix(key, "gemini 2.5 pro") {
		return ret(AGModelPrice{
			InputPerMillion: 1.25, CacheReadPerMillion: 0.125, OutputPerMillion: 10.00,
			LongContextThreshold: 200_000, LongInputPerMillion: 2.50, LongCacheReadPerMillion: 0.25, LongOutputPerMillion: 15.00,
		})
	}
	if strings.HasPrefix(key, "gemini 3") && hasTok("pro") {
		return ret(AGModelPrice{
			InputPerMillion: 2.00, CacheReadPerMillion: 0.20, OutputPerMillion: 12.00,
			LongContextThreshold: 200_000, LongInputPerMillion: 4.00, LongCacheReadPerMillion: 0.40, LongOutputPerMillion: 18.00,
		})
	}
	if hasTok("gemini") && strings.Contains(key, "flash lite") {
		return ret(AGModelPrice{InputPerMillion: 0.25, CacheReadPerMillion: 0.025, OutputPerMillion: 1.50})
	}
	if hasTok("gemini") && hasTok("flash") {
		return ret(AGModelPrice{InputPerMillion: 0.50, CacheReadPerMillion: 0.05, OutputPerMillion: 3.00})
	}
	if hasTok("gemini") && hasTok("pro") {
		return ret(AGModelPrice{
			InputPerMillion: 2.00, CacheReadPerMillion: 0.20, OutputPerMillion: 12.00,
			LongContextThreshold: 200_000, LongInputPerMillion: 4.00, LongCacheReadPerMillion: 0.40, LongOutputPerMillion: 18.00,
		})
	}

	// --- Claude family (5.5 / 4.6 / 4.5 / 4.1 / 4 / 3.x) ---
	if hasTok("claude") && hasTok("5.5") && hasTok("opus") {
		return ret(AGModelPrice{InputPerMillion: 4.00, CacheReadPerMillion: 0.20, OutputPerMillion: 20.00})
	}
	if hasTok("claude") && hasTok("5.5") && hasTok("sonnet") {
		return ret(AGModelPrice{InputPerMillion: 2.00, CacheReadPerMillion: 0.10, OutputPerMillion: 10.00})
	}
	if hasTok("claude") && hasTok("5.5") && hasTok("haiku") {
		return ret(AGModelPrice{
			InputPerMillion: 0.10, CacheReadPerMillion: 0.01, OutputPerMillion: 0.50,
			LongContextThreshold: 100_000, LongInputPerMillion: 0.50, LongCacheReadPerMillion: 0.05, LongOutputPerMillion: 2.50,
		})
	}
	if hasTok("claude") && hasTok("opus") {
		if hasTok("3") || hasTok("3.0") || hasTok("4") || hasTok("4.0") || hasTok("4.1") {
			return ret(AGModelPrice{InputPerMillion: 15.00, CacheReadPerMillion: 1.50, OutputPerMillion: 75.00})
		}
		return ret(AGModelPrice{InputPerMillion: 5.00, CacheReadPerMillion: 0.50, OutputPerMillion: 25.00})
	}
	if hasTok("claude") && hasTok("sonnet") {
		return ret(AGModelPrice{InputPerMillion: 3.00, CacheReadPerMillion: 0.30, OutputPerMillion: 15.00})
	}
	if hasTok("claude") && hasTok("haiku") {
		if hasTok("3.5") || hasTok("3") || hasTok("3.0") {
			return ret(AGModelPrice{InputPerMillion: 0.80, CacheReadPerMillion: 0.08, OutputPerMillion: 4.00})
		}
		return ret(AGModelPrice{InputPerMillion: 1.00, CacheReadPerMillion: 0.10, OutputPerMillion: 5.00})
	}

	// --- OpenAI / GPT / o-series family ---
	if strings.HasPrefix(key, "gpt 5.4 nano") {
		return ret(AGModelPrice{InputPerMillion: 0.20, CacheReadPerMillion: 0.02, OutputPerMillion: 1.25})
	}
	if strings.HasPrefix(key, "gpt 5.4 mini") {
		return ret(AGModelPrice{InputPerMillion: 0.75, CacheReadPerMillion: 0.075, OutputPerMillion: 4.50})
	}
	if strings.HasPrefix(key, "gpt 5.4") {
		return ret(AGModelPrice{
			InputPerMillion: 2.50, CacheReadPerMillion: 0.25, OutputPerMillion: 15.00,
			LongContextThreshold: 272_000, LongInputPerMillion: 5.00, LongCacheReadPerMillion: 0.50, LongOutputPerMillion: 22.50,
		})
	}
	if strings.HasPrefix(key, "gpt 5 nano") {
		return ret(AGModelPrice{InputPerMillion: 0.05, CacheReadPerMillion: 0.005, OutputPerMillion: 0.40})
	}
	if strings.HasPrefix(key, "gpt 5 mini") {
		return ret(AGModelPrice{InputPerMillion: 0.25, CacheReadPerMillion: 0.025, OutputPerMillion: 2.00})
	}
	if key == "gpt 5" || strings.HasPrefix(key, "gpt 5 ") {
		return ret(AGModelPrice{InputPerMillion: 1.25, CacheReadPerMillion: 0.125, OutputPerMillion: 10.00})
	}
	if strings.HasPrefix(key, "gpt oss 120b") {
		return ret(AGModelPrice{InputPerMillion: 0.15, CacheReadPerMillion: 0.075, OutputPerMillion: 0.60})
	}
	if strings.HasPrefix(key, "gpt 4.1 nano") {
		return ret(AGModelPrice{InputPerMillion: 0.10, CacheReadPerMillion: 0.025, OutputPerMillion: 0.40})
	}
	if strings.HasPrefix(key, "gpt 4.1 mini") {
		return ret(AGModelPrice{InputPerMillion: 0.40, CacheReadPerMillion: 0.10, OutputPerMillion: 1.60})
	}
	if key == "gpt 4.1" || strings.HasPrefix(key, "gpt 4.1 ") {
		return ret(AGModelPrice{InputPerMillion: 2.00, CacheReadPerMillion: 0.50, OutputPerMillion: 8.00})
	}
	if strings.HasPrefix(key, "gpt 4o mini") {
		return ret(AGModelPrice{InputPerMillion: 0.15, CacheReadPerMillion: 0.075, OutputPerMillion: 0.60})
	}
	if key == "gpt 4o" || strings.HasPrefix(key, "gpt 4o ") {
		return ret(AGModelPrice{InputPerMillion: 2.50, CacheReadPerMillion: 1.25, OutputPerMillion: 10.00})
	}
	if strings.HasPrefix(key, "o3 pro") {
		return ret(AGModelPrice{InputPerMillion: 20.00, CacheReadPerMillion: 5.00, OutputPerMillion: 80.00})
	}
	if strings.HasPrefix(key, "o3 mini") {
		return ret(AGModelPrice{InputPerMillion: 1.10, CacheReadPerMillion: 0.55, OutputPerMillion: 4.40})
	}
	if key == "o3" || strings.HasPrefix(key, "o3 ") {
		return ret(AGModelPrice{InputPerMillion: 2.00, CacheReadPerMillion: 0.50, OutputPerMillion: 8.00})
	}
	if strings.HasPrefix(key, "o4 mini") {
		return ret(AGModelPrice{InputPerMillion: 1.10, CacheReadPerMillion: 0.275, OutputPerMillion: 4.40})
	}

	return nil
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
