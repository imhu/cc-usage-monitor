package core

import (
	"slices"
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

// ParseStrictAGModelIdentity strictly parses a model identifier or display label using the active catalog.
func ParseStrictAGModelIdentity(raw string) AGStrictModelIdentity {
	return DefaultAGCatalogRegistry.Current().ParseStrictModelIdentity(raw)
}

func ParseStrictAGModelIdentityWithCatalog(raw string, cat *AGCompiledCatalog) AGStrictModelIdentity {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	return cat.ParseStrictModelIdentity(raw)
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
	return DefaultAGCatalogRegistry.Current().ResolveIdentityFromEnum(enumVal)
}

func resolveAGIdentityFromEnumWithCatalog(enumVal int, cat *AGCompiledCatalog) AGStrictModelIdentity {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	return cat.ResolveIdentityFromEnum(enumVal)
}

func resolveAGEffectiveIdentityWithCatalog(rec AGTranscriptRecord, ev *AGTurnTelemetryEvidence, cat *AGCompiledCatalog) AGStrictModelIdentity {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	fromRec := cat.ParseStrictModelIdentity(rec.Model)
	isConcrete := func(id AGStrictModelIdentity) bool {
		return id.Family != "unknown" && !id.IsOrchestratorWrapper
	}
	if isConcrete(fromRec) {
		return fromRec
	}
	if ev != nil {
		for _, cand := range []AGStrictModelIdentity{
			cat.ResolveIdentityFromEnum(ev.UsageModelEnum),
			cat.ResolveIdentityFromEnum(ev.ChatModelEnum),
			cat.ParseStrictModelIdentity(ev.DisplayModelName),
			cat.ParseStrictModelIdentity(ev.RawModelID),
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
