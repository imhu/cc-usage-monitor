package core

import (
	"slices"
	"strings"
)

type AGModelEffort string

const (
	AGModelEffortXHigh       AGModelEffort = "xhigh"
	AGModelEffortHigh        AGModelEffort = "high"
	AGModelEffortMedium      AGModelEffort = "medium"
	AGModelEffortLow         AGModelEffort = "low"
	AGModelEffortMinimal     AGModelEffort = "minimal"
	AGModelEffortUnspecified AGModelEffort = "unspecified"
)

func (e AGModelEffort) Rank() int {
	switch e {
	case AGModelEffortMinimal:
		return 1
	case AGModelEffortLow:
		return 2
	case AGModelEffortMedium:
		return 3
	case AGModelEffortHigh:
		return 4
	case AGModelEffortXHigh:
		return 5
	default:
		return 0
	}
}

func (e AGModelEffort) DisplaySuffix() string {
	switch e {
	case AGModelEffortXHigh:
		return " (XHigh)"
	case AGModelEffortHigh:
		return " (High)"
	case AGModelEffortMedium:
		return " (Medium)"
	case AGModelEffortLow:
		return " (Low)"
	case AGModelEffortMinimal:
		return " (Minimal)"
	default:
		return ""
	}
}

type AGStrictModelIdentity struct {
	Family                string
	Effort                AGModelEffort
	IsOrchestratorWrapper bool
	IsReasoningModel      bool
	TierGroup             string // "", "gemini", "claude", "openai"
	FamilyRank            int
	BaselineKey           string
	CanonicalLabel        string
}

var AGUnknownModelIdentity = AGStrictModelIdentity{
	Family:         "unknown",
	Effort:         AGModelEffortUnspecified,
	BaselineKey:    "unknown",
	CanonicalLabel: "Unknown",
}

type agFamilySpec struct {
	family             string
	label              string
	tierGroup          string
	familyRank         int
	reasoningByDefault bool
}

var agRoutingFamilySpecs = map[string]agFamilySpec{
	"gemini-4-neon":         {family: "gemini-4-neon", label: "Gemini 4 Neon", tierGroup: "gemini", familyRank: 600, reasoningByDefault: true},
	"gemini-4-carbon":       {family: "gemini-4-carbon", label: "Gemini 4 Carbon", tierGroup: "gemini", familyRank: 500, reasoningByDefault: true},
	"gemini-4-argon":        {family: "gemini-4-argon", label: "Gemini 4 Argon", tierGroup: "gemini", familyRank: 450, reasoningByDefault: true},
	"gemini-4-hydrogen":     {family: "gemini-4-hydrogen", label: "Gemini 4 Hydrogen", tierGroup: "gemini", familyRank: 400, reasoningByDefault: true},
	"gemini-3.1-pro":        {family: "gemini-3.1-pro", label: "Gemini 3.1 Pro", tierGroup: "gemini", familyRank: 360, reasoningByDefault: true},
	"gemini-3-pro":          {family: "gemini-3-pro", label: "Gemini 3 Pro", tierGroup: "gemini", familyRank: 350, reasoningByDefault: true},
	"gemini-2.5-pro":        {family: "gemini-2.5-pro", label: "Gemini 2.5 Pro", tierGroup: "gemini", familyRank: 320, reasoningByDefault: true},
	"gemini-3.8-flash":      {family: "gemini-3.8-flash", label: "Gemini 3.8 Flash", tierGroup: "gemini", familyRank: 230, reasoningByDefault: false},
	"gemini-3.7-flash":      {family: "gemini-3.7-flash", label: "Gemini 3.7 Flash", tierGroup: "gemini", familyRank: 220, reasoningByDefault: false},
	"gemini-3.6-flash":      {family: "gemini-3.6-flash", label: "Gemini 3.6 Flash", tierGroup: "gemini", familyRank: 210, reasoningByDefault: false},
	"gemini-3.5-flash":      {family: "gemini-3.5-flash", label: "Gemini 3.5 Flash", tierGroup: "gemini", familyRank: 200, reasoningByDefault: false},
	"gemini-3-flash":        {family: "gemini-3-flash", label: "Gemini 3 Flash", tierGroup: "gemini", familyRank: 190, reasoningByDefault: false},
	"gemini-2.5-flash":      {family: "gemini-2.5-flash", label: "Gemini 2.5 Flash", tierGroup: "gemini", familyRank: 180, reasoningByDefault: false},
	"model-tier-flash":      {family: "model-tier-flash", label: "Flash", tierGroup: "gemini", familyRank: 180, reasoningByDefault: false},
	"gemini-3.5-flash-lite": {family: "gemini-3.5-flash-lite", label: "Gemini 3.5 Flash Lite", tierGroup: "gemini", familyRank: 120, reasoningByDefault: false},
	"gemini-3.1-flash-lite": {family: "gemini-3.1-flash-lite", label: "Gemini 3.1 Flash Lite", tierGroup: "gemini", familyRank: 110, reasoningByDefault: false},
	"gemini-2.5-flash-lite": {family: "gemini-2.5-flash-lite", label: "Gemini 2.5 Flash Lite", tierGroup: "gemini", familyRank: 100, reasoningByDefault: false},
	"gemini-2.0-flash":      {family: "gemini-2.0-flash", label: "Gemini 2.0 Flash", tierGroup: "gemini", familyRank: 90, reasoningByDefault: false},
	"model-tier-flash-lite": {family: "model-tier-flash-lite", label: "Flash Lite", tierGroup: "gemini", familyRank: 100, reasoningByDefault: false},
	"claude-opus-5.5":       {family: "claude-opus-5.5", label: "Claude Opus 5.5", tierGroup: "claude", familyRank: 600, reasoningByDefault: true},
	"claude-opus-4.6":       {family: "claude-opus-4.6", label: "Claude Opus 4.6", tierGroup: "claude", familyRank: 520, reasoningByDefault: true},
	"claude-opus-4.5":       {family: "claude-opus-4.5", label: "Claude Opus 4.5", tierGroup: "claude", familyRank: 510, reasoningByDefault: false},
	"claude-opus-4":         {family: "claude-opus-4", label: "Claude Opus 4", tierGroup: "claude", familyRank: 500, reasoningByDefault: false},
	"claude-sonnet-4.6":     {family: "claude-sonnet-4.6", label: "Claude Sonnet 4.6", tierGroup: "claude", familyRank: 340, reasoningByDefault: false},
	"claude-sonnet-4.5":     {family: "claude-sonnet-4.5", label: "Claude Sonnet 4.5", tierGroup: "claude", familyRank: 330, reasoningByDefault: false},
	"claude-sonnet-4":       {family: "claude-sonnet-4", label: "Claude Sonnet 4", tierGroup: "claude", familyRank: 320, reasoningByDefault: false},
	"claude-sonnet-3.7":     {family: "claude-sonnet-3.7", label: "Claude Sonnet 3.7", tierGroup: "claude", familyRank: 310, reasoningByDefault: false},
	"claude-sonnet-3.5":     {family: "claude-sonnet-3.5", label: "Claude Sonnet 3.5", tierGroup: "claude", familyRank: 300, reasoningByDefault: false},
	"claude-haiku-4.5":      {family: "claude-haiku-4.5", label: "Claude Haiku 4.5", tierGroup: "claude", familyRank: 120, reasoningByDefault: false},
	"claude-haiku-3.5":      {family: "claude-haiku-3.5", label: "Claude Haiku 3.5", tierGroup: "claude", familyRank: 100, reasoningByDefault: false},
	"gpt-oss-120b":          {family: "gpt-oss-120b", label: "GPT-OSS 120B", tierGroup: "openai", familyRank: 300, reasoningByDefault: false},
	"gpt-5.4":               {family: "gpt-5.4", label: "GPT-5.4", tierGroup: "openai", familyRank: 540, reasoningByDefault: true},
	"gpt-5.3":               {family: "gpt-5.3", label: "GPT-5.3", tierGroup: "openai", familyRank: 530, reasoningByDefault: true},
	"gpt-5.2":               {family: "gpt-5.2", label: "GPT-5.2", tierGroup: "openai", familyRank: 520, reasoningByDefault: true},
	"gpt-5.1":               {family: "gpt-5.1", label: "GPT-5.1", tierGroup: "openai", familyRank: 510, reasoningByDefault: true},
	"gpt-5":                 {family: "gpt-5", label: "GPT-5", tierGroup: "openai", familyRank: 500, reasoningByDefault: true},
	"gpt-4.1":               {family: "gpt-4.1", label: "GPT-4.1", tierGroup: "openai", familyRank: 350, reasoningByDefault: false},
	"gpt-4o":                {family: "gpt-4o", label: "GPT-4o", tierGroup: "openai", familyRank: 300, reasoningByDefault: false},
	"o3-pro":                {family: "o3-pro", label: "o3 Pro", tierGroup: "openai", familyRank: 550, reasoningByDefault: true},
	"o3":                    {family: "o3", label: "o3", tierGroup: "openai", familyRank: 500, reasoningByDefault: true},
	"o4-mini":               {family: "o4-mini", label: "o4-mini", tierGroup: "openai", familyRank: 360, reasoningByDefault: true},
	"o3-mini":               {family: "o3-mini", label: "o3-mini", tierGroup: "openai", familyRank: 350, reasoningByDefault: true},
	"o1":                    {family: "o1", label: "o1", tierGroup: "openai", familyRank: 480, reasoningByDefault: true},
}

var agStrictIgnorableModifiers = map[string]bool{
	"tiered": true, "preview": true, "latest": true, "trial": true, "exp": true, "max": true, "n": true,
}

func isStrictAllowedModelString(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= '0' && c <= '9') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			c == ' ' || c == '.' || c == '(' || c == ')' || c == '_' || c == '-' || c == '/'
		if !ok {
			return false
		}
	}
	return true
}

func buildStrictIdentity(spec agFamilySpec, effort AGModelEffort, isOrch, explicitThinking bool) AGStrictModelIdentity {
	isReasoning := effort != AGModelEffortMinimal && (spec.reasoningByDefault || explicitThinking)
	baselineKey := spec.family
	if effort != AGModelEffortUnspecified {
		baselineKey = spec.family + ":" + string(effort)
	}
	canonicalLabel := spec.label + effort.DisplaySuffix()
	if isOrch {
		canonicalLabel = spec.label + " (Orchestrator)"
	}
	return AGStrictModelIdentity{
		Family:                spec.family,
		Effort:                effort,
		IsOrchestratorWrapper: isOrch,
		IsReasoningModel:      isReasoning,
		TierGroup:             spec.tierGroup,
		FamilyRank:            spec.familyRank,
		BaselineKey:           baselineKey,
		CanonicalLabel:        canonicalLabel,
	}
}

// ParseStrictAGModelIdentity strictly parses a model identifier or display label into a canonical identity,
// rejecting arbitrary prose sentences by requiring every token to match known model grammar.
func ParseStrictAGModelIdentity(raw string) AGStrictModelIdentity {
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
	var specKey string
	switch key {
	case "gemini 4 neon":
		specKey = "gemini-4-neon"
	case "neon":
		if isOrch {
			specKey = "gemini-4-neon"
		}
	case "gemini 4 carbon":
		specKey = "gemini-4-carbon"
	case "carbon":
		if isOrch {
			specKey = "gemini-4-carbon"
		}
	case "gemini 4 argon":
		specKey = "gemini-4-argon"
	case "argon":
		if isOrch {
			specKey = "gemini-4-argon"
		}
	case "gemini 4 hydrogen":
		specKey = "gemini-4-hydrogen"
	case "hydrogen":
		if isOrch {
			specKey = "gemini-4-hydrogen"
		}
	case "gemini pro":
		if isOrch {
			return AGStrictModelIdentity{
				Family:                "unknown",
				Effort:                AGModelEffortUnspecified,
				IsOrchestratorWrapper: true,
				BaselineKey:           "unknown",
				CanonicalLabel:        "Orchestrator",
			}
		}
	case "gemini 3.1 pro", "gemini 3 1 pro":
		specKey = "gemini-3.1-pro"
	case "gemini 3 pro":
		specKey = "gemini-3-pro"
	case "gemini 2.5 pro", "gemini 2 5 pro":
		specKey = "gemini-2.5-pro"
	case "gemini 3.8 flash", "gemini 3 8 flash":
		specKey = "gemini-3.8-flash"
	case "gemini 3.7 flash", "gemini 3 7 flash":
		specKey = "gemini-3.7-flash"
	case "gemini 3.6 flash", "gemini 3 6 flash":
		specKey = "gemini-3.6-flash"
	case "gemini 3.5 flash", "gemini 3 5 flash":
		specKey = "gemini-3.5-flash"
	case "gemini 3 flash":
		specKey = "gemini-3-flash"
	case "gemini 2.5 flash", "gemini 2 5 flash":
		specKey = "gemini-2.5-flash"
	case "gemini 3.5 flash lite", "gemini 3 5 flash lite":
		specKey = "gemini-3.5-flash-lite"
	case "gemini 3.1 flash lite", "gemini 3 1 flash lite":
		specKey = "gemini-3.1-flash-lite"
	case "gemini 2.5 flash lite", "gemini 2 5 flash lite":
		specKey = "gemini-2.5-flash-lite"
	case "gemini 2.0 flash", "gemini 2 0 flash":
		specKey = "gemini-2.0-flash"
	case "model tier flash":
		specKey = "model-tier-flash"
	case "model tier flash lite":
		specKey = "model-tier-flash-lite"
	case "claude opus 5.5", "claude opus 5 5", "claude 5.5 opus", "claude 5 5 opus":
		specKey = "claude-opus-5.5"
	case "claude opus 4.6", "claude opus 4 6", "claude 4.6 opus", "claude 4 6 opus":
		specKey = "claude-opus-4.6"
	case "claude opus 4.5", "claude opus 4 5", "claude 4.5 opus", "claude 4 5 opus":
		specKey = "claude-opus-4.5"
	case "claude opus 4", "claude 4 opus":
		specKey = "claude-opus-4"
	case "claude sonnet 4.6", "claude sonnet 4 6", "claude 4.6 sonnet", "claude 4 6 sonnet":
		specKey = "claude-sonnet-4.6"
	case "claude sonnet 4.5", "claude sonnet 4 5", "claude 4.5 sonnet", "claude 4 5 sonnet":
		specKey = "claude-sonnet-4.5"
	case "claude sonnet 4", "claude 4 sonnet":
		specKey = "claude-sonnet-4"
	case "claude sonnet 3.7", "claude sonnet 3 7", "claude 3.7 sonnet", "claude 3 7 sonnet":
		specKey = "claude-sonnet-3.7"
	case "claude sonnet 3.5", "claude sonnet 3 5", "claude 3.5 sonnet", "claude 3 5 sonnet":
		specKey = "claude-sonnet-3.5"
	case "claude haiku 4.5", "claude haiku 4 5", "claude 4.5 haiku", "claude 4 5 haiku":
		specKey = "claude-haiku-4.5"
	case "claude haiku 3.5", "claude haiku 3 5", "claude 3.5 haiku", "claude 3 5 haiku":
		specKey = "claude-haiku-3.5"
	case "gpt oss 120b":
		specKey = "gpt-oss-120b"
	case "gpt 5.4", "gpt 5 4":
		specKey = "gpt-5.4"
	case "gpt 5.3", "gpt 5 3", "gpt 5.3 codex":
		specKey = "gpt-5.3"
	case "gpt 5.2", "gpt 5 2", "gpt 5.2 codex":
		specKey = "gpt-5.2"
	case "gpt 5.1", "gpt 5 1", "gpt 5.1 codex":
		specKey = "gpt-5.1"
	case "gpt 5", "gpt 5 codex":
		specKey = "gpt-5"
	case "gpt 4.1", "gpt 4 1":
		specKey = "gpt-4.1"
	case "gpt 4o":
		specKey = "gpt-4o"
	case "o3 pro":
		specKey = "o3-pro"
	case "o3":
		specKey = "o3"
	case "o4 mini":
		specKey = "o4-mini"
	case "o3 mini":
		specKey = "o3-mini"
	case "o1":
		specKey = "o1"
	}

	if specKey == "" {
		return AGUnknownModelIdentity
	}
	spec, ok := agRoutingFamilySpecs[specKey]
	if !ok {
		return AGUnknownModelIdentity
	}
	return buildStrictIdentity(spec, effort, isOrch, explicitThinking)
}

// CompareAGModelTier returns 1 if from > to (downgrade), -1 if from < to (upgrade), 0 if equal/incomparable.
func CompareAGModelTier(from, to AGStrictModelIdentity) int {
	if from.Family == "unknown" || to.Family == "unknown" ||
		from.IsOrchestratorWrapper || to.IsOrchestratorWrapper ||
		from.TierGroup == "" || from.TierGroup != to.TierGroup {
		return 0
	}
	if from.Family != to.Family {
		if from.FamilyRank > to.FamilyRank {
			return 1
		}
		if from.FamilyRank < to.FamilyRank {
			return -1
		}
		return 0
	}
	if from.Effort == AGModelEffortUnspecified || to.Effort == AGModelEffortUnspecified {
		return 0
	}
	if from.Effort.Rank() > to.Effort.Rank() {
		return 1
	}
	if from.Effort.Rank() < to.Effort.Rank() {
		return -1
	}
	return 0
}

// AGIdentitiesConflict reports whether two concrete non-orchestrator identities disagree.
func AGIdentitiesConflict(a, b AGStrictModelIdentity) bool {
	if a.Family == "unknown" || b.Family == "unknown" ||
		a.IsOrchestratorWrapper || b.IsOrchestratorWrapper {
		return false
	}
	if a.Family != b.Family {
		return true
	}
	if a.Effort != AGModelEffortUnspecified && b.Effort != AGModelEffortUnspecified && a.Effort != b.Effort {
		return true
	}
	return false
}

func resolveAGIdentityFromEnum(enumVal int) AGStrictModelIdentity {
	if enumVal <= 0 {
		return AGUnknownModelIdentity
	}
	label, ok := AGKnownModelEnums[enumVal]
	if !ok {
		return AGUnknownModelIdentity
	}
	return ParseStrictAGModelIdentity(label)
}

func resolveAGEffectiveIdentity(rec AGTranscriptRecord, ev *AGTurnTelemetryEvidence) AGStrictModelIdentity {
	fromRec := ParseStrictAGModelIdentity(rec.Model)
	isConcrete := func(id AGStrictModelIdentity) bool {
		return id.Family != "unknown" && !id.IsOrchestratorWrapper
	}
	if isConcrete(fromRec) {
		return fromRec
	}
	if ev != nil {
		for _, cand := range []AGStrictModelIdentity{
			resolveAGIdentityFromEnum(ev.UsageModelEnum),
			resolveAGIdentityFromEnum(ev.ChatModelEnum),
			ParseStrictAGModelIdentity(ev.DisplayModelName),
			ParseStrictAGModelIdentity(ev.RawModelID),
		} {
			if isConcrete(cand) {
				return cand
			}
		}
	}
	return fromRec
}

// Ensure slices import is used or omit if unneeded.
var _ = slices.Contains[[]string, string]
