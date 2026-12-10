package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

type AGQuotaCapacityEstimate struct {
	FullCostUSD        float64
	FullTokens         int64
	IsBlendedWithPrior bool
	UsedPriorOnly      bool
	SampleCount        int
}

type AGQuotaSample struct {
	U        float64 `json:"u"`
	CostUSD  float64 `json:"costUSD"`
	Tokens   int64   `json:"tokens"`
	Requests int     `json:"requests"`
}

type agQuotaWindowState struct {
	ResetEpoch                 float64         `json:"resetEpoch"`
	Samples                    []AGQuotaSample `json:"samples"`
	PriorCostUSD               *float64        `json:"priorCostUSD,omitempty"`
	PriorTokens                *int64          `json:"priorTokens,omitempty"`
	LastUsed                   float64         `json:"lastUsed"`
	LastRequests               int             `json:"lastRequests"`
	LastCostUSD                float64         `json:"lastCostUSD"`
	LastTokens                 int64           `json:"lastTokens"`
	AwaitingPostBounceSlope    bool            `json:"awaitingPostBounceSlope,omitempty"`
	CycleBounced               bool            `json:"cycleBounced,omitempty"`
	PendingBounceU             *float64        `json:"pendingBounceU,omitempty"`
	PendingBounceCapturedEpoch *float64        `json:"pendingBounceCapturedEpoch,omitempty"`
	LastCapturedEpoch          *float64        `json:"lastCapturedEpoch,omitempty"`
	PlanTier                   string          `json:"planTier,omitempty"`
	TierResetPriorSuppressed   bool            `json:"tierResetPriorSuppressed,omitempty"`
}

type agQuotaCalibrationFile struct {
	Version int                           `json:"version"`
	Windows map[string]agQuotaWindowState `json:"windows"`
}

const (
	agQuotaMaxSamples              = 40
	agQuotaSampleMinStep           = 0.002
	agQuotaBounceSoftDelta         = 0.005
	agQuotaBounceHardDelta         = 0.02
	agQuotaZeroBounceMinLastUsed   = 0.02
	agQuotaResetShiftSeconds       = 120.0
	agQuotaNormalRolloverMinGapSec = 6.0 * 86400.0
	agQuotaShiftHighRatio          = 1.45
	agQuotaShiftLowRatio           = 0.68

	agQuotaColdMinUsed        = 0.02
	agQuotaColdMinReqs        = 5
	agQuotaSoloMinUsed        = 0.05
	agQuotaWarmMinUsed        = 0.01
	agQuotaPriorShrinkU0      = 0.025
	agQuotaSlopeMinSpan       = 0.02
	agQuotaSlopeMinPairDu     = 0.004
	agQuotaShiftMinSpan       = 0.03
	agQuotaSlopeTrustSpan     = 0.05
	agQuotaOffsetInterceptPct = 0.20
	agQuotaShiftMinUsed       = 0.03
	agQuotaShiftMinReqs       = 8
	agQuotaPriorUpdateMinUsed = 0.08
	agQuotaPriorUpdateMinReqs = 10
)

// AGQuotaEstimator calibrates full-week Gemini quota capacity using monotonic active-cycle
// sampling, span-fused Theil-Sen median slopes (Δvalue / Δu), cross-cycle Empirical Bayes shrinkage,
// and mid-cycle bounce / abnormal reset guards (v1 JSON compatible).
type AGQuotaEstimator struct {
	filePath              string
	mu                    sync.Mutex
	windows               map[string]agQuotaWindowState
	loaded                bool
	readOnlyFutureVersion bool
}

func NewAGQuotaEstimator(filePath string) *AGQuotaEstimator {
	return &AGQuotaEstimator{
		filePath: filePath,
		windows:  map[string]agQuotaWindowState{},
	}
}

func isFinitePos(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

func isFiniteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func safeAGRoundedInt64(value float64, fallback int64) int64 {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fallback
	}
	rounded := math.Round(value)
	if rounded >= float64(math.MaxInt64/2) {
		return math.MaxInt64 / 2
	}
	if rounded <= 0 {
		return 0
	}
	return int64(rounded)
}

// NormalizeAGPlanTier normalizes plan tier strings (`[a-z0-9 _-]`, <= 32 chars) for stable tier isolation.
func NormalizeAGPlanTier(raw string) string {
	lowered := strings.ToLower(raw)
	var b strings.Builder
	pendingSpace := false
	for i := 0; i < len(lowered); i++ {
		c := lowered[i]
		allowed := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if allowed {
			if pendingSpace && b.Len() > 0 {
				if b.Len() >= 32 {
					break
				}
				b.WriteByte(' ')
			}
			pendingSpace = false
			if b.Len() >= 32 {
				break
			}
			b.WriteByte(c)
		} else if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			if b.Len() > 0 {
				pendingSpace = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func orderedValidAGSamples(samples []AGQuotaSample, livePoint *AGQuotaSample, valueFn func(AGQuotaSample) float64) []AGQuotaSample {
	pts := make([]AGQuotaSample, 0, len(samples)+1)
	for _, s := range samples {
		if isFinitePos(s.U) && isFinitePos(valueFn(s)) {
			pts = append(pts, s)
		}
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].U < pts[j].U })
	if livePoint != nil && isFinitePos(livePoint.U) && isFinitePos(valueFn(*livePoint)) {
		if len(pts) == 0 || livePoint.U > pts[len(pts)-1].U+1e-6 {
			pts = append(pts, *livePoint)
		}
	}
	return pts
}

// ComputeAGTheilSenSlope returns median(Δv / Δu) over pairs with du > 0 && du >= minPairDu.
func ComputeAGTheilSenSlope(samples []AGQuotaSample, livePoint *AGQuotaSample, minSpan, minPairDu float64, valueFn func(AGQuotaSample) float64) *float64 {
	if minSpan <= 0 {
		minSpan = agQuotaSlopeMinSpan
	}
	if minPairDu <= 0 {
		minPairDu = agQuotaSlopeMinPairDu
	}
	pts := orderedValidAGSamples(samples, livePoint, valueFn)
	if len(pts) < 3 {
		return nil
	}
	if pts[len(pts)-1].U-pts[0].U < minSpan {
		return nil
	}

	effectiveMinDu := math.Max(1e-9, minPairDu)
	var slopes []float64
	for i := 0; i < len(pts); i++ {
		for j := i + 1; j < len(pts); j++ {
			du := pts[j].U - pts[i].U
			dv := valueFn(pts[j]) - valueFn(pts[i])
			if du > 0 && du >= effectiveMinDu && dv > 0 {
				slope := dv / du
				if !math.IsNaN(slope) && !math.IsInf(slope, 0) {
					slopes = append(slopes, slope)
				}
			}
		}
	}
	if len(slopes) < 2 {
		return nil
	}
	m := medianFloat64(slopes)
	return &m
}

type agActiveEstimate struct {
	slopeCost     *float64
	span          float64
	isOffset      bool
	kCumCost      *float64
	activeCostEst *float64
	activeTokEst  *float64
}

func computeAGActiveEstimate(samples []AGQuotaSample, live AGQuotaSample, includeLiveInSlope, cycleBounced, awaitingPostBounceSlope bool) agActiveEstimate {
	var slopeLive *AGQuotaSample
	if includeLiveInSlope {
		slopeLive = &live
	}
	costPts := orderedValidAGSamples(samples, slopeLive, func(s AGQuotaSample) float64 { return s.CostUSD })
	var span float64
	if len(costPts) >= 2 {
		span = costPts[len(costPts)-1].U - costPts[0].U
	}
	slopeCost := ComputeAGTheilSenSlope(samples, slopeLive, agQuotaSlopeMinSpan, agQuotaSlopeMinPairDu, func(s AGQuotaSample) float64 { return s.CostUSD })
	slopeTok := ComputeAGTheilSenSlope(samples, slopeLive, agQuotaSlopeMinSpan, agQuotaSlopeMinPairDu, func(s AGQuotaSample) float64 { return float64(s.Tokens) })
	tokPts := orderedValidAGSamples(samples, slopeLive, func(s AGQuotaSample) float64 { return float64(s.Tokens) })

	if slopeCost != nil && isFinitePos(*slopeCost) {
		sc := *slopeCost
		intercepts := make([]float64, len(costPts))
		for i, pt := range costPts {
			intercepts[i] = pt.CostUSD - sc*pt.U
		}
		b := medianFloat64(intercepts)
		isOffset := math.Abs(b)/math.Max(live.CostUSD, 1e-9) > agQuotaOffsetInterceptPct

		kCumCost := sc
		if cycleBounced && len(costPts) > 0 {
			du := live.U - costPts[0].U
			dc := live.CostUSD - costPts[0].CostUSD
			if du > 1e-9 && dc > 0 && isFinitePos(dc/du) {
				kCumCost = dc / du
			}
		} else if raw := live.CostUSD / live.U; isFinitePos(raw) {
			kCumCost = raw
		}

		a := span / (span + agQuotaSlopeTrustSpan)
		blendedCost := a*sc + (1.0-a)*kCumCost
		if isOffset {
			blendedCost = sc
		}
		if !isFinitePos(blendedCost) {
			blendedCost = sc
		}

		var activeTokEst *float64
		if slopeTok != nil && isFinitePos(*slopeTok) {
			st := *slopeTok
			kCumTok := st
			if cycleBounced && len(tokPts) > 0 {
				du := live.U - tokPts[0].U
				dt := float64(live.Tokens - tokPts[0].Tokens)
				if du > 1e-9 && dt > 0 && isFinitePos(dt/du) {
					kCumTok = dt / du
				}
			} else if raw := float64(live.Tokens) / live.U; isFinitePos(raw) {
				kCumTok = raw
			}
			blendedTok := a*st + (1.0-a)*kCumTok
			if isOffset {
				blendedTok = st
			}
			if !isFinitePos(blendedTok) {
				blendedTok = st
			}
			activeTokEst = &blendedTok
		} else if rawTok := float64(live.Tokens) / live.U; isFinitePos(rawTok) {
			activeTokEst = &rawTok
		}

		return agActiveEstimate{
			slopeCost:     slopeCost,
			span:          span,
			isOffset:      isOffset,
			kCumCost:      &kCumCost,
			activeCostEst: &blendedCost,
			activeTokEst:  activeTokEst,
		}
	}

	var ratioCost *float64
	if raw := live.CostUSD / live.U; isFinitePos(raw) {
		ratioCost = &raw
	}
	var activeCostEst *float64
	if !awaitingPostBounceSlope {
		activeCostEst = ratioCost
	}

	var activeTokEst *float64
	if slopeTok != nil && isFinitePos(*slopeTok) {
		st := *slopeTok
		var tokSpan float64
		if len(tokPts) >= 2 {
			tokSpan = tokPts[len(tokPts)-1].U - tokPts[0].U
		}
		aTok := tokSpan / (tokSpan + agQuotaSlopeTrustSpan)
		kCumTok := st
		if cycleBounced && len(tokPts) > 0 {
			du := live.U - tokPts[0].U
			dt := float64(live.Tokens - tokPts[0].Tokens)
			if du > 1e-9 && dt > 0 && isFinitePos(dt/du) {
				kCumTok = dt / du
			}
		} else if raw := float64(live.Tokens) / live.U; isFinitePos(raw) {
			kCumTok = raw
		}
		blendedTok := aTok*st + (1.0-aTok)*kCumTok
		if !isFinitePos(blendedTok) {
			blendedTok = st
		}
		activeTokEst = &blendedTok
	} else if !awaitingPostBounceSlope {
		if rawTok := float64(live.Tokens) / live.U; isFinitePos(rawTok) {
			activeTokEst = &rawTok
		}
	}

	return agActiveEstimate{
		slopeCost:     nil,
		span:          span,
		isOffset:      false,
		kCumCost:      ratioCost,
		activeCostEst: activeCostEst,
		activeTokEst:  activeTokEst,
	}
}

func ThinAGQuotaSamples(samples []AGQuotaSample, limit int) []AGQuotaSample {
	if len(samples) <= limit || limit < 2 {
		return samples
	}
	out := []AGQuotaSample{samples[0]}
	inner := limit - 2
	lastIdx := len(samples) - 1
	if inner > 0 {
		for i := 1; i <= inner; i++ {
			idx := int(math.Round(float64(i*lastIdx) / float64(inner+1)))
			item := samples[idx]
			if item != out[len(out)-1] {
				out = append(out, item)
			}
		}
	}
	if samples[lastIdx] != out[len(out)-1] {
		out = append(out, samples[lastIdx])
	}
	return out
}

func (e *AGQuotaEstimator) ObserveAndEstimateWeekly(
	accountKey string,
	resetTime *time.Time,
	usedFraction float64,
	spentCostUSD float64,
	spentTokens int64,
	requestCount int,
	recordObservation bool,
	fallbackPriorCostUSD float64,
	fallbackPriorTokens int64,
	capturedAt *time.Time,
	planTier string,
) *AGQuotaCapacityEstimate {
	e.mu.Lock()
	defer e.mu.Unlock()

	canPersist := e.loadIfNeededLocked()
	normAcc := strings.ToLower(strings.TrimSpace(accountKey))
	if normAcc == "" {
		normAcc = "default"
	}
	key := normAcc + "|weekly"

	var resetEpoch float64
	if resetTime != nil {
		ep := float64(resetTime.UnixNano()) / 1e9
		if !math.IsNaN(ep) && !math.IsInf(ep, 0) {
			resetEpoch = ep
		}
	}
	var capturedEpoch *float64
	if capturedAt != nil {
		ep := float64(capturedAt.UnixNano()) / 1e9
		if isFinitePos(ep) {
			capturedEpoch = &ep
		}
	}
	normTier := NormalizeAGPlanTier(planTier)

	dirty := false
	state, exists := e.windows[key]
	if !exists {
		state = agQuotaWindowState{ResetEpoch: resetEpoch}
		if isFinitePos(fallbackPriorCostUSD) {
			v := fallbackPriorCostUSD
			state.PriorCostUSD = &v
		}
		if fallbackPriorTokens > 0 {
			v := fallbackPriorTokens
			state.PriorTokens = &v
		}
	}

	priorOnlyResult := func(flush bool) *AGQuotaCapacityEstimate {
		if flush && canPersist && !e.readOnlyFutureVersion {
			e.saveLocked()
		}
		if state.PriorCostUSD != nil && isFinitePos(*state.PriorCostUSD) {
			var pt int64
			if state.PriorTokens != nil {
				pt = *state.PriorTokens
			}
			return &AGQuotaCapacityEstimate{
				FullCostUSD:   *state.PriorCostUSD,
				FullTokens:    pt,
				UsedPriorOnly: true,
				SampleCount:   len(state.Samples),
			}
		}
		return nil
	}

	// 1. Out-of-order snapshot protection (before any state mutation).
	if capturedEpoch != nil {
		capEp := *capturedEpoch
		if state.LastCapturedEpoch != nil && !math.IsNaN(*state.LastCapturedEpoch) && capEp < *state.LastCapturedEpoch-1.0 {
			return priorOnlyResult(false)
		}
		if resetEpoch > 0 && state.ResetEpoch > 0 && resetEpoch < state.ResetEpoch-agQuotaResetShiftSeconds {
			isValidFutureEarlyReset := recordObservation && resetEpoch > capEp
			if !isValidFutureEarlyReset {
				return priorOnlyResult(false)
			}
		}
	} else {
		if resetEpoch > 0 && state.ResetEpoch > 0 && resetEpoch < state.ResetEpoch-agQuotaResetShiftSeconds {
			return priorOnlyResult(false)
		}
	}

	// 2. Plan tier change detection: isolate prior & cycle state across tier switches.
	planTierChanged := false
	if recordObservation && normTier != "" {
		if oldTier := NormalizeAGPlanTier(state.PlanTier); oldTier != "" {
			if oldTier != normTier {
				state.PriorCostUSD = nil
				state.PriorTokens = nil
				state.Samples = nil
				state.LastUsed = 0
				state.LastRequests = 0
				state.LastCostUSD = 0
				state.LastTokens = 0
				state.AwaitingPostBounceSlope = false
				state.CycleBounced = false
				state.PendingBounceU = nil
				state.PendingBounceCapturedEpoch = nil
				state.PlanTier = normTier
				state.TierResetPriorSuppressed = true
				if resetEpoch > 0 {
					state.ResetEpoch = resetEpoch
				}
				if capturedEpoch != nil {
					ep := *capturedEpoch
					state.LastCapturedEpoch = &ep
				}
				planTierChanged = true
				dirty = true
			} else if state.PlanTier != normTier {
				state.PlanTier = normTier
				dirty = true
			}
		} else {
			state.PlanTier = normTier
			dirty = true
		}
	}

	// Seed prior from fallback for existing windows unless suppressed by a plan tier switch.
	if state.PriorCostUSD == nil && !state.TierResetPriorSuppressed && isFinitePos(fallbackPriorCostUSD) {
		v := fallbackPriorCostUSD
		state.PriorCostUSD = &v
		if fallbackPriorTokens > 0 {
			t := fallbackPriorTokens
			state.PriorTokens = &t
		}
		dirty = true
	}

	// 3. Abnormal reset (early reset / non-full-week anchor drift) vs normal cycle rollover.
	if !planTierChanged && recordObservation {
		isEarlyReset := false
		isNonFullWeekDrift := false
		if capturedEpoch != nil && resetEpoch > 0 && state.ResetEpoch > 0 {
			capEp := *capturedEpoch
			lastCap := 0.0
			if state.LastCapturedEpoch != nil {
				lastCap = *state.LastCapturedEpoch
			}
			if capEp >= lastCap-1.0 {
				if resetEpoch < state.ResetEpoch-agQuotaResetShiftSeconds && resetEpoch > capEp {
					isEarlyReset = true
				}
				gap := resetEpoch - state.ResetEpoch
				if gap > agQuotaResetShiftSeconds && gap < agQuotaNormalRolloverMinGapSec && capEp < state.ResetEpoch-agQuotaResetShiftSeconds {
					isNonFullWeekDrift = true
				}
			}
		}

		if isEarlyReset || isNonFullWeekDrift {
			state.ResetEpoch = resetEpoch
			if capturedEpoch != nil {
				ep := *capturedEpoch
				state.LastCapturedEpoch = &ep
			}
			state.Samples = nil
			state.CycleBounced = true
			state.AwaitingPostBounceSlope = true
			state.PendingBounceU = nil
			state.PendingBounceCapturedEpoch = nil
			state.LastUsed = 0
			state.LastRequests = 0
			state.LastCostUSD = 0
			state.LastTokens = 0
			dirty = true
		} else if resetEpoch > 0 && state.ResetEpoch > 0 && resetEpoch > state.ResetEpoch+agQuotaResetShiftSeconds {
			// Normal forward cycle rollover -> archive previous cycle using fused k_act.
			if state.LastUsed >= agQuotaPriorUpdateMinUsed && state.LastRequests >= agQuotaPriorUpdateMinReqs && isFinitePos(state.LastCostUSD) {
				archiveAnchor := AGQuotaSample{
					U:        state.LastUsed,
					CostUSD:  state.LastCostUSD,
					Tokens:   max(int64(0), state.LastTokens),
					Requests: max(0, state.LastRequests),
				}
				archiveEst := computeAGActiveEstimate(state.Samples, archiveAnchor, true, state.CycleBounced, state.AwaitingPostBounceSlope)
				if archiveEst.activeCostEst != nil && isFinitePos(*archiveEst.activeCostEst) {
					prevCostEst := *archiveEst.activeCostEst
					if state.PriorCostUSD != nil && isFinitePos(*state.PriorCostUSD) {
						v := 0.5*(*state.PriorCostUSD) + 0.5*prevCostEst
						state.PriorCostUSD = &v
					} else {
						state.PriorCostUSD = &prevCostEst
					}
					state.TierResetPriorSuppressed = false
					if archiveEst.activeTokEst != nil && isFinitePos(*archiveEst.activeTokEst) {
						prevTokEst := *archiveEst.activeTokEst
						if state.PriorTokens != nil && *state.PriorTokens > 0 {
							t := safeAGRoundedInt64(0.5*float64(*state.PriorTokens)+0.5*prevTokEst, *state.PriorTokens)
							state.PriorTokens = &t
						} else {
							t := safeAGRoundedInt64(prevTokEst, 0)
							state.PriorTokens = &t
						}
					}
				}
			}
			state.ResetEpoch = resetEpoch
			state.Samples = nil
			state.LastUsed = 0
			state.LastRequests = 0
			state.LastCostUSD = 0
			state.LastTokens = 0
			state.AwaitingPostBounceSlope = false
			state.CycleBounced = false
			state.PendingBounceU = nil
			state.PendingBounceCapturedEpoch = nil
			dirty = true
		} else if resetEpoch > 0 && state.ResetEpoch == 0 {
			state.ResetEpoch = resetEpoch
			dirty = true
		}
	}

	isDistinctPendingCapture := func() bool {
		if state.PendingBounceCapturedEpoch != nil {
			if capturedEpoch == nil {
				return false
			}
			return *capturedEpoch > *state.PendingBounceCapturedEpoch+1.0
		}
		return true
	}

	// 4. Debounced mid-cycle zeroing (`u == 0` after significant usage) and tiered bounce debouncing.
	var liveSample *AGQuotaSample
	if recordObservation && isFiniteNonNeg(usedFraction) && usedFraction == 0 && state.LastUsed >= agQuotaZeroBounceMinLastUsed {
		if state.PendingBounceU != nil && *state.PendingBounceU == 0.0 {
			if isDistinctPendingCapture() {
				state.Samples = nil
				state.AwaitingPostBounceSlope = true
				state.CycleBounced = true
				state.PendingBounceU = nil
				state.PendingBounceCapturedEpoch = nil
				state.LastUsed = 0
				state.LastRequests = 0
				state.LastCostUSD = 0
				state.LastTokens = 0
				dirty = true
			}
		} else {
			z := 0.0
			state.PendingBounceU = &z
			if capturedEpoch != nil {
				ep := *capturedEpoch
				state.PendingBounceCapturedEpoch = &ep
			} else {
				state.PendingBounceCapturedEpoch = nil
			}
			dirty = true
		}
		if capturedEpoch != nil && (state.LastCapturedEpoch == nil || *capturedEpoch > *state.LastCapturedEpoch) {
			ep := *capturedEpoch
			state.LastCapturedEpoch = &ep
			dirty = true
		}
	} else if isFinitePos(usedFraction) && usedFraction <= 1.0 && isFinitePos(spentCostUSD) {
		sample := AGQuotaSample{
			U:        usedFraction,
			CostUSD:  spentCostUSD,
			Tokens:   max(int64(0), spentTokens),
			Requests: max(0, requestCount),
		}
		liveSample = &sample
		if recordObservation {
			isSoftPendingBounce := false
			n := len(state.Samples)
			if n > 0 && sample.U < state.Samples[n-1].U-agQuotaBounceSoftDelta {
				if state.Samples[n-1].U-sample.U > agQuotaBounceHardDelta {
					state.Samples = []AGQuotaSample{sample}
					state.AwaitingPostBounceSlope = true
					state.CycleBounced = true
					state.PendingBounceU = nil
					state.PendingBounceCapturedEpoch = nil
					dirty = true
				} else if state.PendingBounceU != nil && *state.PendingBounceU > 0 {
					if !isDistinctPendingCapture() {
						isSoftPendingBounce = true
					} else {
						state.Samples = []AGQuotaSample{sample}
						state.AwaitingPostBounceSlope = true
						state.CycleBounced = true
						state.PendingBounceU = nil
						state.PendingBounceCapturedEpoch = nil
						dirty = true
					}
				} else {
					pu := sample.U
					state.PendingBounceU = &pu
					if capturedEpoch != nil {
						ep := *capturedEpoch
						state.PendingBounceCapturedEpoch = &ep
					} else {
						state.PendingBounceCapturedEpoch = nil
					}
					isSoftPendingBounce = true
					dirty = true
				}
			} else {
				if state.PendingBounceU != nil || state.PendingBounceCapturedEpoch != nil {
					state.PendingBounceU = nil
					state.PendingBounceCapturedEpoch = nil
					dirty = true
				}
				if n == 0 || (sample.U >= state.Samples[n-1].U+agQuotaSampleMinStep && sample.CostUSD >= state.Samples[n-1].CostUSD) {
					state.Samples = append(state.Samples, sample)
					if len(state.Samples) > agQuotaMaxSamples {
						state.Samples = ThinAGQuotaSamples(state.Samples, agQuotaMaxSamples)
					}
					dirty = true
				}
			}

			if !isSoftPendingBounce && (sample.U != state.LastUsed || sample.Requests != state.LastRequests || math.Abs(sample.CostUSD-state.LastCostUSD) > 0.01) {
				state.LastUsed = sample.U
				state.LastRequests = sample.Requests
				state.LastCostUSD = sample.CostUSD
				state.LastTokens = sample.Tokens
				dirty = true
			}
			if capturedEpoch != nil && (state.LastCapturedEpoch == nil || *capturedEpoch > *state.LastCapturedEpoch) {
				ep := *capturedEpoch
				state.LastCapturedEpoch = &ep
				dirty = true
			}
		}
	} else if recordObservation && isFiniteNonNeg(usedFraction) && usedFraction <= 1.0 {
		if capturedEpoch != nil && (state.LastCapturedEpoch == nil || *capturedEpoch > *state.LastCapturedEpoch) {
			ep := *capturedEpoch
			state.LastCapturedEpoch = &ep
			dirty = true
		}
	}

	// 5. Compute span-weighted `k_act` active-cycle estimate.
	var activeEst *agActiveEstimate
	if liveSample != nil {
		computed := computeAGActiveEstimate(state.Samples, *liveSample, recordObservation, state.CycleBounced, state.AwaitingPostBounceSlope)
		if computed.slopeCost != nil && state.AwaitingPostBounceSlope {
			state.AwaitingPostBounceSlope = false
			dirty = true
		}
		activeEst = &computed
	}

	e.windows[key] = state

	// Case 1: Warm-start (historical prior available)
	if state.PriorCostUSD != nil && isFinitePos(*state.PriorCostUSD) {
		priorCost := *state.PriorCostUSD
		var priorTokens int64
		if state.PriorTokens != nil {
			priorTokens = *state.PriorTokens
		}
		if liveSample == nil || activeEst == nil || activeEst.activeCostEst == nil || !isFinitePos(*activeEst.activeCostEst) || liveSample.U < agQuotaWarmMinUsed {
			return priorOnlyResult(dirty)
		}

		activeCost := *activeEst.activeCostEst
		if activeEst.slopeCost != nil && !math.IsNaN(*activeEst.slopeCost) && !math.IsInf(*activeEst.slopeCost, 0) {
			if activeEst.span >= agQuotaShiftMinSpan && liveSample.U >= agQuotaShiftMinUsed && liveSample.Requests >= agQuotaShiftMinReqs {
				margin := 0.01 / activeEst.span
				effectiveHigh := agQuotaShiftHighRatio + margin
				effectiveLow := math.Max(0.4, agQuotaShiftLowRatio-margin)
				actRatio := activeCost / priorCost
				actHigh := !math.IsNaN(actRatio) && !math.IsInf(actRatio, 0) && actRatio > effectiveHigh
				actLow := !math.IsNaN(actRatio) && !math.IsInf(actRatio, 0) && actRatio < effectiveLow

				sameDir := activeEst.isOffset
				if !sameDir && activeEst.kCumCost != nil && isFinitePos(*activeEst.kCumCost) {
					cumRatio := *activeEst.kCumCost / priorCost
					if actHigh {
						sameDir = cumRatio > effectiveHigh
					} else if actLow {
						sameDir = cumRatio < effectiveLow
					}
				}
				if (actHigh || actLow) && sameDir {
					if dirty && canPersist && !e.readOnlyFutureVersion {
						e.saveLocked()
					}
					estTok := priorTokens
					if activeEst.activeTokEst != nil {
						estTok = safeAGRoundedInt64(*activeEst.activeTokEst, priorTokens)
					}
					return &AGQuotaCapacityEstimate{
						FullCostUSD: math.Max(activeCost, liveSample.CostUSD),
						FullTokens:  max(estTok, liveSample.Tokens),
						SampleCount: len(state.Samples),
					}
				}
			}
		} else if (activeCost / priorCost) < agQuotaShiftLowRatio {
			if dirty && canPersist && !e.readOnlyFutureVersion {
				e.saveLocked()
			}
			return &AGQuotaCapacityEstimate{
				FullCostUSD:        math.Max(priorCost, liveSample.CostUSD),
				FullTokens:         max(priorTokens, liveSample.Tokens),
				IsBlendedWithPrior: true,
				SampleCount:        len(state.Samples),
			}
		}

		rawW := liveSample.U / (liveSample.U + agQuotaPriorShrinkU0)
		w := rawW
		if activeEst.slopeCost == nil {
			w = math.Min(rawW, 0.35)
		}
		blendedCost := w*activeCost + (1.0-w)*priorCost
		if math.IsNaN(blendedCost) || math.IsInf(blendedCost, 0) {
			blendedCost = priorCost
		}
		var blendedTok float64
		priorTokF := float64(priorTokens)
		if priorTokF > 0 && activeEst.activeTokEst != nil && !math.IsNaN(*activeEst.activeTokEst) && !math.IsInf(*activeEst.activeTokEst, 0) {
			blendedTok = w*(*activeEst.activeTokEst) + (1.0-w)*priorTokF
		} else if activeEst.activeTokEst != nil && !math.IsNaN(*activeEst.activeTokEst) && !math.IsInf(*activeEst.activeTokEst, 0) {
			blendedTok = *activeEst.activeTokEst
		} else {
			blendedTok = priorTokF
		}

		if dirty && canPersist && !e.readOnlyFutureVersion {
			e.saveLocked()
		}
		return &AGQuotaCapacityEstimate{
			FullCostUSD:        math.Max(blendedCost, liveSample.CostUSD),
			FullTokens:         max(safeAGRoundedInt64(blendedTok, priorTokens), liveSample.Tokens),
			IsBlendedWithPrior: true,
			SampleCount:        len(state.Samples),
		}
	}

	if dirty && canPersist && !e.readOnlyFutureVersion {
		e.saveLocked()
	}

	// Case 2: Cold-start (no historical prior yet)
	if liveSample != nil && activeEst != nil && activeEst.activeCostEst != nil && isFinitePos(*activeEst.activeCostEst) {
		qualifies := (liveSample.U >= agQuotaColdMinUsed && liveSample.Requests >= agQuotaColdMinReqs) ||
			liveSample.U >= agQuotaSoloMinUsed
		if qualifies {
			var estTok int64
			if activeEst.activeTokEst != nil {
				estTok = safeAGRoundedInt64(*activeEst.activeTokEst, 0)
			}
			return &AGQuotaCapacityEstimate{
				FullCostUSD: math.Max(*activeEst.activeCostEst, liveSample.CostUSD),
				FullTokens:  max(estTok, liveSample.Tokens),
				SampleCount: len(state.Samples),
			}
		}
	}

	return nil
}

func (e *AGQuotaEstimator) loadIfNeededLocked() bool {
	if e.loaded {
		return !e.readOnlyFutureVersion
	}
	if strings.TrimSpace(e.filePath) == "" {
		e.loaded = true
		return false
	}

	info, err := os.Lstat(e.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			e.loaded = true
			return true
		}
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false
	}

	data, err := os.ReadFile(e.filePath)
	if err != nil {
		return false
	}

	var decoded agQuotaCalibrationFile
	if err := json.Unmarshal(data, &decoded); err == nil && decoded.Version > 0 {
		if decoded.Version == 1 {
			if decoded.Windows != nil {
				for k, w := range decoded.Windows {
					w.PlanTier = NormalizeAGPlanTier(w.PlanTier)
					decoded.Windows[k] = w
				}
				e.windows = decoded.Windows
			}
			e.loaded = true
			return true
		}
		if decoded.Version > 1 {
			e.readOnlyFutureVersion = true
			e.loaded = true
			return false
		}
	} else {
		var probe versionProbe
		if err := json.Unmarshal(data, &probe); err == nil && probe.Version > 1 {
			e.readOnlyFutureVersion = true
			e.loaded = true
			return false
		}
	}

	backup := fmt.Sprintf("%s.corrupt-%d.bak", e.filePath, time.Now().Unix())
	_ = os.Rename(e.filePath, backup)
	e.loaded = true
	return true
}

func (e *AGQuotaEstimator) saveLocked() {
	if strings.TrimSpace(e.filePath) == "" {
		return
	}
	keys := make([]string, 0, len(e.windows))
	for k := range e.windows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	payload := agQuotaCalibrationFile{
		Version: 1,
		Windows: e.windows,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = writeAtomicCoreFile(e.filePath, data, 0o600)
}
