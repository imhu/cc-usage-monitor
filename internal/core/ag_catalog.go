package core

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed ag_pricing_catalog.json
var agEmbeddedPricingCatalogJSON []byte

const (
	AGMaxCatalogPayloadBytes = 512 * 1024
)

type agCatalogJSON struct {
	Version          int                         `json:"version"`
	Revision         int                         `json:"revision"`
	Cutoffs          map[string]string           `json:"cutoffs"`
	LeadingNoise     []string                    `json:"leadingNoise"`
	TrailingNoise    []string                    `json:"trailingNoise"`
	Gemini4Keywords  []string                    `json:"gemini4Keywords"`
	Gemini4Codenames map[string]string           `json:"gemini4Codenames"`
	ModelEnums       map[string]string           `json:"modelEnums"`
	RoutingFamilies  []agCatalogRoutingFamily    `json:"routingFamilies"`
	Rules            []agCatalogPricingRule      `json:"rules"`
	ParityCases      []agCatalogParityCase       `json:"parityCases"`
}

type agCatalogRoutingFamily struct {
	Family                string   `json:"family"`
	Label                 string   `json:"label"`
	TierGroup             string   `json:"tierGroup"`
	FamilyRank            int      `json:"familyRank"`
	ReasoningByDefault    bool     `json:"reasoningByDefault"`
	MatchKeys             []string `json:"matchKeys"`
	OrchestratorShortKeys []string `json:"orchestratorShortKeys,omitempty"`
}

type agCatalogMatchSpec struct {
	AnyContains        []string `json:"anyContains,omitempty"`
	AnyPrefix          []string `json:"anyPrefix,omitempty"`
	ExactOrSpacePrefix string   `json:"exactOrSpacePrefix,omitempty"`
	AllTokens          []string `json:"allTokens,omitempty"`
	AnyToken           []string `json:"anyToken,omitempty"`
}

type agCatalogPriceJSON struct {
	InputPerMillion         float64 `json:"inputPerMillion"`
	CacheReadPerMillion     float64 `json:"cacheReadPerMillion"`
	OutputPerMillion        float64 `json:"outputPerMillion"`
	LongContextThreshold    int64   `json:"longContextThreshold,omitempty"`
	LongInputPerMillion     float64 `json:"longInputPerMillion,omitempty"`
	LongCacheReadPerMillion float64 `json:"longCacheReadPerMillion,omitempty"`
	LongOutputPerMillion    float64 `json:"longOutputPerMillion,omitempty"`
}

type agCatalogPricingRule struct {
	ID          string              `json:"id"`
	Match       agCatalogMatchSpec  `json:"match"`
	Price       *agCatalogPriceJSON `json:"price,omitempty"`
	Cutoff      string              `json:"cutoff,omitempty"`
	PriceBefore *agCatalogPriceJSON `json:"priceBefore,omitempty"`
	PriceAfter  *agCatalogPriceJSON `json:"priceAfter,omitempty"`
}

type agCatalogParityCase struct {
	Model                string  `json:"model"`
	At                   string  `json:"at"`
	Unpriced             bool    `json:"unpriced,omitempty"`
	Input                float64 `json:"input,omitempty"`
	CacheRead            float64 `json:"cacheRead,omitempty"`
	Output               float64 `json:"output,omitempty"`
	LongContextThreshold int64   `json:"longContextThreshold,omitempty"`
	LongInput            float64 `json:"longInput,omitempty"`
	LongCacheRead        float64 `json:"longCacheRead,omitempty"`
	LongOutput           float64 `json:"longOutput,omitempty"`
}

type AGRoutingFamilySpec struct {
	Family                string
	Label                 string
	TierGroup             string
	FamilyRank            int
	ReasoningByDefault    bool
	MatchKeys             []string
	OrchestratorShortKeys []string
}

type agCompiledPricingRule struct {
	id          string
	match       agCatalogMatchSpec
	price       *AGModelPrice
	cutoffKey   string
	cutoffTime  time.Time
	priceBefore *AGModelPrice
	priceAfter  *AGModelPrice
}

func (r agCompiledPricingRule) matches(key string, tokSlice []string) bool {
	hasPred := false
	if len(r.match.AnyContains) > 0 {
		hasPred = true
		ok := false
		for _, sub := range r.match.AnyContains {
			if strings.Contains(key, sub) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	if len(r.match.AnyPrefix) > 0 {
		hasPred = true
		ok := false
		for _, pfx := range r.match.AnyPrefix {
			if strings.HasPrefix(key, pfx) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	if r.match.ExactOrSpacePrefix != "" {
		hasPred = true
		p := r.match.ExactOrSpacePrefix
		if key != p && !strings.HasPrefix(key, p+" ") {
			return false
		}
	}
	if len(r.match.AllTokens) > 0 {
		hasPred = true
		for _, t := range r.match.AllTokens {
			if !slices.Contains(tokSlice, t) {
				return false
			}
		}
	}
	if len(r.match.AnyToken) > 0 {
		hasPred = true
		ok := false
		for _, t := range r.match.AnyToken {
			if slices.Contains(tokSlice, t) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return hasPred
}

// AGCompiledCatalog is an immutable, generation-stamped snapshot of pricing rules,
// model enum mappings, Gemini codenames, and strict routing family definitions.
type AGCompiledCatalog struct {
	Generation        uint64
	Revision          int
	RawCanonicalJSON  string
	Cutoffs           map[string]time.Time
	LeadingNoise      map[string]bool
	TrailingNoise     map[string]bool
	Gemini4Keywords   []string
	Gemini4Codenames  map[string]string
	ModelEnums        map[int]string
	ModelEnumValues   map[string]bool
	RoutingFamilies   []AGRoutingFamilySpec
	RoutingFamilyByID map[string]AGRoutingFamilySpec
	matchKeyToFamily  map[string]AGRoutingFamilySpec
	orchKeyToFamily   map[string]AGRoutingFamilySpec
	rules             []agCompiledPricingRule

	keyMu    sync.RWMutex
	keyCache map[string]string
}

func validateAGCatalogPrice(p *agCatalogPriceJSON, ruleID string) (*AGModelPrice, error) {
	if p == nil {
		return nil, fmt.Errorf("rule %q missing price", ruleID)
	}
	checkRate := func(name string, v float64) error {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("rule %q invalid %s: %v", ruleID, name, v)
		}
		return nil
	}
	if err := checkRate("inputPerMillion", p.InputPerMillion); err != nil {
		return nil, err
	}
	if err := checkRate("cacheReadPerMillion", p.CacheReadPerMillion); err != nil {
		return nil, err
	}
	if err := checkRate("outputPerMillion", p.OutputPerMillion); err != nil {
		return nil, err
	}
	if p.LongContextThreshold < 0 {
		return nil, fmt.Errorf("rule %q negative longContextThreshold: %d", ruleID, p.LongContextThreshold)
	}
	if p.LongContextThreshold > 0 {
		if err := checkRate("longInputPerMillion", p.LongInputPerMillion); err != nil {
			return nil, err
		}
		if err := checkRate("longCacheReadPerMillion", p.LongCacheReadPerMillion); err != nil {
			return nil, err
		}
		if err := checkRate("longOutputPerMillion", p.LongOutputPerMillion); err != nil {
			return nil, err
		}
	}
	return &AGModelPrice{
		InputPerMillion:         p.InputPerMillion,
		CacheReadPerMillion:     p.CacheReadPerMillion,
		OutputPerMillion:        p.OutputPerMillion,
		LongContextThreshold:    p.LongContextThreshold,
		LongInputPerMillion:     p.LongInputPerMillion,
		LongCacheReadPerMillion: p.LongCacheReadPerMillion,
		LongOutputPerMillion:    p.LongOutputPerMillion,
	}, nil
}

func parsePositiveEnumKey(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" || !isAllASCIIDigits(s) {
		return 0, fmt.Errorf("invalid modelEnum key %q", raw)
	}
	val := 0
	for i := 0; i < len(s); i++ {
		val = val*10 + int(s[i]-'0')
		if val > 10_000_000 {
			return 0, fmt.Errorf("modelEnum key overflow %q", raw)
		}
	}
	if val <= 0 {
		return 0, fmt.Errorf("modelEnum key must be positive: %q", raw)
	}
	return val, nil
}

// CompileAGCatalog strictly parses, validates, compiles, and parity-checks a pricing-catalog.json payload.
func CompileAGCatalog(raw []byte, generation uint64) (*AGCompiledCatalog, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty catalog payload")
	}
	if len(raw) > AGMaxCatalogPayloadBytes {
		return nil, fmt.Errorf("catalog payload too large: %d bytes", len(raw))
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, fmt.Errorf("invalid catalog JSON: %w", err)
	}
	canonBytes, err := json.Marshal(generic)
	if err != nil {
		return nil, fmt.Errorf("canonicalize catalog JSON: %w", err)
	}

	var doc agCatalogJSON
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode catalog schema: %w", err)
	}
	if doc.Version != 1 {
		return nil, fmt.Errorf("unsupported catalog version %d", doc.Version)
	}
	if doc.Revision < 1 {
		return nil, fmt.Errorf("invalid catalog revision %d", doc.Revision)
	}
	if len(doc.ModelEnums) == 0 || len(doc.RoutingFamilies) == 0 || len(doc.Rules) == 0 {
		return nil, errors.New("catalog missing required non-empty modelEnums, routingFamilies, or rules")
	}

	cutoffs := make(map[string]time.Time, len(doc.Cutoffs))
	for k, v := range doc.Cutoffs {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(v))
		if err != nil {
			return nil, fmt.Errorf("invalid cutoff %q=%q: %w", k, v, err)
		}
		cutoffs[k] = t.UTC()
	}

	leadingNoise := make(map[string]bool, len(doc.LeadingNoise))
	for _, s := range doc.LeadingNoise {
		if norm := strings.ToLower(strings.TrimSpace(s)); norm != "" {
			leadingNoise[norm] = true
		}
	}
	trailingNoise := make(map[string]bool, len(doc.TrailingNoise))
	for _, s := range doc.TrailingNoise {
		if norm := strings.ToLower(strings.TrimSpace(s)); norm != "" {
			trailingNoise[norm] = true
		}
	}

	g4Keywords := make([]string, 0, len(doc.Gemini4Keywords))
	for _, s := range doc.Gemini4Keywords {
		if norm := strings.ToLower(strings.TrimSpace(s)); norm != "" {
			g4Keywords = append(g4Keywords, norm)
		}
	}
	g4Codenames := make(map[string]string, len(doc.Gemini4Codenames))
	for k, v := range doc.Gemini4Codenames {
		nk := strings.ToLower(strings.TrimSpace(k))
		nv := strings.ToLower(strings.TrimSpace(v))
		if nk != "" && nv != "" {
			g4Codenames[nk] = nv
		}
	}

	modelEnums := make(map[int]string, len(doc.ModelEnums))
	modelEnumValues := make(map[string]bool, len(doc.ModelEnums))
	for k, v := range doc.ModelEnums {
		enumID, err := parsePositiveEnumKey(k)
		if err != nil {
			return nil, err
		}
		label := strings.TrimSpace(v)
		if label == "" {
			return nil, fmt.Errorf("empty label for modelEnum %d", enumID)
		}
		modelEnums[enumID] = label
		modelEnumValues[label] = true
	}

	families := make([]AGRoutingFamilySpec, 0, len(doc.RoutingFamilies))
	familyByID := make(map[string]AGRoutingFamilySpec, len(doc.RoutingFamilies))
	matchKeyToFamily := make(map[string]AGRoutingFamilySpec, len(doc.RoutingFamilies)*2)
	orchKeyToFamily := make(map[string]AGRoutingFamilySpec, 8)
	for _, rf := range doc.RoutingFamilies {
		fid := strings.TrimSpace(rf.Family)
		lbl := strings.TrimSpace(rf.Label)
		if fid == "" || lbl == "" || len(rf.MatchKeys) == 0 {
			return nil, fmt.Errorf("invalid routingFamily entry: %+v", rf)
		}
		spec := AGRoutingFamilySpec{
			Family:                fid,
			Label:                 lbl,
			TierGroup:             strings.TrimSpace(rf.TierGroup),
			FamilyRank:            rf.FamilyRank,
			ReasoningByDefault:    rf.ReasoningByDefault,
			MatchKeys:             append([]string(nil), rf.MatchKeys...),
			OrchestratorShortKeys: append([]string(nil), rf.OrchestratorShortKeys...),
		}
		families = append(families, spec)
		familyByID[fid] = spec
		for _, mk := range rf.MatchKeys {
			nmk := strings.ToLower(strings.TrimSpace(mk))
			if nmk != "" {
				matchKeyToFamily[nmk] = spec
			}
		}
		for _, ok := range rf.OrchestratorShortKeys {
			nok := strings.ToLower(strings.TrimSpace(ok))
			if nok != "" {
				orchKeyToFamily[nok] = spec
			}
		}
	}

	rules := make([]agCompiledPricingRule, 0, len(doc.Rules))
	for _, rr := range doc.Rules {
		rid := strings.TrimSpace(rr.ID)
		if rid == "" {
			return nil, errors.New("pricing rule missing id")
		}
		hasMatch := len(rr.Match.AnyContains) > 0 ||
			len(rr.Match.AnyPrefix) > 0 ||
			strings.TrimSpace(rr.Match.ExactOrSpacePrefix) != "" ||
			len(rr.Match.AllTokens) > 0 ||
			len(rr.Match.AnyToken) > 0
		if !hasMatch {
			return nil, fmt.Errorf("pricing rule %q missing match predicates", rid)
		}
		cr := agCompiledPricingRule{
			id:        rid,
			match:     rr.Match,
			cutoffKey: strings.TrimSpace(rr.Cutoff),
		}
		if cr.cutoffKey != "" {
			ct, ok := cutoffs[cr.cutoffKey]
			if !ok {
				return nil, fmt.Errorf("pricing rule %q references unknown cutoff %q", rid, cr.cutoffKey)
			}
			cr.cutoffTime = ct
			pb, err := validateAGCatalogPrice(rr.PriceBefore, rid+".priceBefore")
			if err != nil {
				return nil, err
			}
			pa, err := validateAGCatalogPrice(rr.PriceAfter, rid+".priceAfter")
			if err != nil {
				return nil, err
			}
			cr.priceBefore = pb
			cr.priceAfter = pa
		} else {
			p, err := validateAGCatalogPrice(rr.Price, rid+".price")
			if err != nil {
				return nil, err
			}
			cr.price = p
		}
		rules = append(rules, cr)
	}

	cat := &AGCompiledCatalog{
		Generation:        generation,
		Revision:          doc.Revision,
		RawCanonicalJSON:  string(canonBytes),
		Cutoffs:           cutoffs,
		LeadingNoise:      leadingNoise,
		TrailingNoise:     trailingNoise,
		Gemini4Keywords:   g4Keywords,
		Gemini4Codenames:  g4Codenames,
		ModelEnums:        modelEnums,
		ModelEnumValues:   modelEnumValues,
		RoutingFamilies:   families,
		RoutingFamilyByID: familyByID,
		matchKeyToFamily:  matchKeyToFamily,
		orchKeyToFamily:   orchKeyToFamily,
		rules:             rules,
		keyCache:          make(map[string]string, 128),
	}

	const eps = 1e-9
	approxEq := func(a, b float64) bool { return math.Abs(a-b) <= eps }
	for _, pc := range doc.ParityCases {
		at, err := time.Parse(time.RFC3339, strings.TrimSpace(pc.At))
		if err != nil {
			return nil, fmt.Errorf("invalid parityCase timestamp %q for %q: %w", pc.At, pc.Model, err)
		}
		got := cat.PriceForAt(pc.Model, at.UTC())
		if pc.Unpriced {
			if got != nil {
				return nil, fmt.Errorf("parityCase %q expected unpriced, got %+v", pc.Model, *got)
			}
			continue
		}
		if got == nil {
			return nil, fmt.Errorf("parityCase %q expected priced, got nil", pc.Model)
		}
		if !approxEq(got.InputPerMillion, pc.Input) ||
			!approxEq(got.CacheReadPerMillion, pc.CacheRead) ||
			!approxEq(got.OutputPerMillion, pc.Output) {
			return nil, fmt.Errorf("parityCase %q base rates mismatch: got (%v,%v,%v), want (%v,%v,%v)",
				pc.Model, got.InputPerMillion, got.CacheReadPerMillion, got.OutputPerMillion,
				pc.Input, pc.CacheRead, pc.Output)
		}
		if pc.LongContextThreshold > 0 {
			if got.LongContextThreshold != pc.LongContextThreshold ||
				!approxEq(got.LongInputPerMillion, pc.LongInput) ||
				!approxEq(got.LongCacheReadPerMillion, pc.LongCacheRead) ||
				!approxEq(got.LongOutputPerMillion, pc.LongOutput) {
				return nil, fmt.Errorf("parityCase %q long-context rates mismatch: got %+v, want %+v", pc.Model, *got, pc)
			}
		}
	}

	return cat, nil
}

func (c *AGCompiledCatalog) NormalizePricingKey(rawModel string) string {
	c.keyMu.RLock()
	if cached, ok := c.keyCache[rawModel]; ok {
		c.keyMu.RUnlock()
		return cached
	}
	c.keyMu.RUnlock()

	computed := c.computeNormalizedKey(rawModel)

	c.keyMu.Lock()
	if len(c.keyCache) >= 2048 {
		c.keyCache = make(map[string]string, 256)
	}
	c.keyCache[rawModel] = computed
	c.keyMu.Unlock()
	return computed
}

func (c *AGCompiledCatalog) computeNormalizedKey(rawModel string) string {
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
	for len(tokens) > 1 && c.LeadingNoise[tokens[0]] {
		tokens = tokens[1:]
	}
	for len(tokens) > 1 {
		last := tokens[len(tokens)-1]
		isEightDigitDate := len(last) == 8 && isAllASCIIDigits(last)
		if isEightDigitDate || c.TrailingNoise[last] {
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
	if expanded, ok := c.Gemini4Codenames[joined]; ok {
		return expanded
	}
	return joined
}

func (c *AGCompiledCatalog) IsGeminiQuotaFamily(rawModel string) bool {
	key := c.NormalizePricingKey(rawModel)
	if key == "" {
		return false
	}
	if strings.Contains(key, "claude") || strings.Contains(key, "gpt") ||
		strings.HasPrefix(key, "o1") || strings.HasPrefix(key, "o3") || strings.HasPrefix(key, "o4") {
		return false
	}
	if strings.Contains(key, "gemini") {
		return true
	}
	for _, kw := range c.Gemini4Keywords {
		if strings.Contains(key, kw) {
			return true
		}
	}
	return false
}

func (c *AGCompiledCatalog) IsGemini4Model(rawModel string) bool {
	key := c.NormalizePricingKey(rawModel)
	if key == "" {
		return false
	}
	if strings.Contains(key, "gemini 4") {
		return true
	}
	for _, kw := range c.Gemini4Keywords {
		if strings.Contains(key, kw) {
			return true
		}
	}
	return false
}

func (c *AGCompiledCatalog) PriceForAt(model string, at time.Time) *AGModelPrice {
	key := c.NormalizePricingKey(model)
	if key == "" {
		return nil
	}
	tokSlice := strings.Fields(key)
	for _, r := range c.rules {
		if !r.matches(key, tokSlice) {
			continue
		}
		var src *AGModelPrice
		if r.cutoffKey != "" {
			if !at.Before(r.cutoffTime) {
				src = r.priceAfter
			} else {
				src = r.priceBefore
			}
		} else {
			src = r.price
		}
		if src == nil {
			return nil
		}
		cp := *src
		return &cp
	}
	return nil
}

func (c *AGCompiledCatalog) EnumValues() []string {
	out := make([]string, 0, len(c.ModelEnumValues))
	for v := range c.ModelEnumValues {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func buildStrictIdentityFromSpec(spec AGRoutingFamilySpec, effort AGModelEffort, isOrch, explicitThinking bool) AGStrictModelIdentity {
	isReasoning := effort != AGModelEffortMinimal && (spec.ReasoningByDefault || explicitThinking)
	baselineKey := spec.Family
	if effort != AGModelEffortUnspecified {
		baselineKey = spec.Family + ":" + string(effort)
	}
	canonicalLabel := spec.Label + effort.DisplaySuffix()
	if isOrch {
		canonicalLabel = spec.Label + " (Orchestrator)"
	}
	return AGStrictModelIdentity{
		Family:                spec.Family,
		Effort:                effort,
		IsOrchestratorWrapper: isOrch,
		IsReasoningModel:      isReasoning,
		TierGroup:             spec.TierGroup,
		FamilyRank:            spec.FamilyRank,
		BaselineKey:           baselineKey,
		CanonicalLabel:        canonicalLabel,
	}
}

func (c *AGCompiledCatalog) ParseStrictModelIdentity(raw string) AGStrictModelIdentity {
	trimmed := strings.TrimSpace(raw)
	if !isStrictAllowedModelString(trimmed) {
		return AGUnknownModelIdentity
	}
	cleaned := strings.ToLower(trimmed)
	for _, prefix := range []string{
		"publishers/google/models/",
		"publishers/anthropic/models/",
		"publishers/openai/models/",
		"models/",
	} {
		if strings.HasPrefix(cleaned, prefix) {
			cleaned = cleaned[len(prefix):]
			break
		}
	}
	if cleaned == "" || strings.Contains(cleaned, "/") {
		return AGUnknownModelIdentity
	}

	rawTokens := strings.FieldsFunc(cleaned, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '(' || r == ')' || r == '_' || r == '-'
	})
	if len(rawTokens) == 0 || len(rawTokens) > 8 {
		return AGUnknownModelIdentity
	}

	isOrch := false
	explicitThinking := false
	effort := AGModelEffortUnspecified
	core := make([]string, 0, len(rawTokens))

	for i := 0; i < len(rawTokens); i++ {
		tok := rawTokens[i]
		switch {
		case tok == "orchestrator":
			isOrch = true
		case tok == "thinking":
			explicitThinking = true
		case tok == "xhigh":
			effort = AGModelEffortXHigh
		case tok == "extra" && i+1 < len(rawTokens) && rawTokens[i+1] == "high":
			effort = AGModelEffortXHigh
			i++
		case tok == "high":
			if effort == AGModelEffortUnspecified {
				effort = AGModelEffortHigh
			}
		case tok == "medium" || tok == "med":
			if effort == AGModelEffortUnspecified {
				effort = AGModelEffortMedium
			}
		case tok == "low":
			if effort == AGModelEffortUnspecified {
				effort = AGModelEffortLow
			}
		case tok == "minimal":
			effort = AGModelEffortMinimal
		case agStrictIgnorableModifiers[tok] || (len(tok) == 8 && isAllASCIIDigits(tok)):
			// ignore known noise
		default:
			core = append(core, tok)
		}
	}

	if len(core) == 0 {
		lbl := "Unknown"
		if isOrch {
			lbl = "Orchestrator"
		}
		return AGStrictModelIdentity{
			Family:                "unknown",
			Effort:                AGModelEffortUnspecified,
			IsOrchestratorWrapper: isOrch,
			BaselineKey:           "unknown",
			CanonicalLabel:        lbl,
		}
	}

	key := strings.Join(core, " ")
	if isOrch && key == "gemini pro" {
		return AGStrictModelIdentity{
			Family:                "unknown",
			Effort:                AGModelEffortUnspecified,
			IsOrchestratorWrapper: true,
			BaselineKey:           "unknown",
			CanonicalLabel:        "Orchestrator",
		}
	}
	if spec, ok := c.matchKeyToFamily[key]; ok {
		return buildStrictIdentityFromSpec(spec, effort, isOrch, explicitThinking)
	}
	if isOrch {
		if spec, ok := c.orchKeyToFamily[key]; ok {
			return buildStrictIdentityFromSpec(spec, effort, isOrch, explicitThinking)
		}
	}
	return AGUnknownModelIdentity
}

func (c *AGCompiledCatalog) ResolveIdentityFromEnum(enumVal int) AGStrictModelIdentity {
	if enumVal <= 0 {
		return AGUnknownModelIdentity
	}
	label, ok := c.ModelEnums[enumVal]
	if !ok {
		return AGUnknownModelIdentity
	}
	return c.ParseStrictModelIdentity(label)
}

func (c *AGCompiledCatalog) FamilyLabel(familyID string) (string, bool) {
	spec, ok := c.RoutingFamilyByID[familyID]
	if !ok {
		return "", false
	}
	return spec.Label, true
}

// AGCatalogRegistry manages the active immutable compiled catalog snapshot with generation tracking.
type AGCatalogRegistry struct {
	mu       sync.RWMutex
	embedded *AGCompiledCatalog
	current  *AGCompiledCatalog
}

func NewAGCatalogRegistry(embeddedRaw []byte) (*AGCatalogRegistry, error) {
	emb, err := CompileAGCatalog(embeddedRaw, 1)
	if err != nil {
		return nil, err
	}
	return &AGCatalogRegistry{
		embedded: emb,
		current:  emb,
	}, nil
}

var DefaultAGCatalogRegistry = func() *AGCatalogRegistry {
	reg, err := NewAGCatalogRegistry(agEmbeddedPricingCatalogJSON)
	if err != nil {
		panic(fmt.Sprintf("embedded ag_pricing_catalog.json invalid: %v", err))
	}
	return reg
}()

func (r *AGCatalogRegistry) Current() *AGCompiledCatalog {
	r.mu.RLock()
	cat := r.current
	r.mu.RUnlock()
	return cat
}

func (r *AGCatalogRegistry) Embedded() *AGCompiledCatalog {
	r.mu.RLock()
	emb := r.embedded
	r.mu.RUnlock()
	return emb
}

func (r *AGCatalogRegistry) ResetToEmbedded() {
	r.mu.Lock()
	r.current = r.embedded
	r.mu.Unlock()
}

// ActivateIfNewer validates raw and activates it if its revision is strictly higher than current.
// Rejects older revisions and rejects same-revision payloads whose canonical JSON conflicts with current.
func (r *AGCatalogRegistry) ActivateIfNewer(raw []byte) (activated bool, active *AGCompiledCatalog, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	cur := r.current
	compiled, err := CompileAGCatalog(raw, cur.Generation+1)
	if err != nil {
		return false, cur, err
	}
	if compiled.Revision < cur.Revision {
		return false, cur, nil
	}
	if compiled.Revision == cur.Revision {
		if compiled.RawCanonicalJSON != cur.RawCanonicalJSON {
			return false, cur, fmt.Errorf("catalog revision %d conflict with active snapshot", compiled.Revision)
		}
		return false, cur, nil
	}
	r.current = compiled
	return true, compiled, nil
}
