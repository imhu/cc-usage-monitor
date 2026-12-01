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
	ResetEpoch              float64         `json:"resetEpoch"`
	Samples                 []AGQuotaSample `json:"samples"`
	PriorCostUSD            *float64        `json:"priorCostUSD,omitempty"`
	PriorTokens             *int64          `json:"priorTokens,omitempty"`
	LastUsed                float64         `json:"lastUsed"`
	LastRequests            int             `json:"lastRequests"`
	LastCostUSD             float64         `json:"lastCostUSD"`
	LastTokens              int64           `json:"lastTokens"`
	AwaitingPostBounceSlope bool            `json:"awaitingPostBounceSlope,omitempty"`
}

type agQuotaCalibrationFile struct {
	Version int                           `json:"version"`
	Windows map[string]agQuotaWindowState `json:"windows"`
}

const (
	agQuotaMaxSamples          = 40
	agQuotaSampleMinStep       = 0.002
	agQuotaMidCycleBounceDelta = 0.005
	agQuotaResetShiftSeconds   = 120.0
	agQuotaShiftHighRatio      = 1.45
	agQuotaShiftLowRatio       = 0.68

	agQuotaColdMinUsed         = 0.02
	agQuotaColdMinReqs         = 5
	agQuotaSoloMinUsed         = 0.05
	agQuotaWarmMinUsed         = 0.01
	agQuotaPriorShrinkU0       = 0.025
	agQuotaSlopeMinSpan        = 0.02
	agQuotaSlopeMinPairDu      = 0.004
	agQuotaShiftMinUsed        = 0.03
	agQuotaShiftMinReqs        = 8
	agQuotaPriorUpdateMinUsed  = 0.08
	agQuotaPriorUpdateMinReqs  = 10
)

// AGQuotaEstimator calibrates full-week Gemini quota capacity using monotonic active-cycle
// sampling, Theil-Sen median slopes (Δvalue / Δu), and cross-cycle Empirical Bayes shrinkage.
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

// ComputeTheilSenSlope returns median(Δv / Δu) over pairs with du > 0 && du >= minPairDu.
func ComputeAGTheilSenSlope(samples []AGQuotaSample, livePoint *AGQuotaSample, minSpan, minPairDu float64, valueFn func(AGQuotaSample) float64) *float64 {
	if minSpan <= 0 {
		minSpan = agQuotaSlopeMinSpan
	}
	if minPairDu <= 0 {
		minPairDu = agQuotaSlopeMinPairDu
	}
	pts := make([]AGQuotaSample, 0, len(samples)+1)
	for _, s := range samples {
		if isFinitePos(s.U) && isFinitePos(valueFn(s)) {
			pts = append(pts, s)
		}
	}
	if livePoint != nil && isFinitePos(livePoint.U) && isFinitePos(valueFn(*livePoint)) {
		if len(pts) == 0 || livePoint.U > pts[len(pts)-1].U+1e-6 {
			pts = append(pts, *livePoint)
		}
	}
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
		resetEpoch = float64(resetTime.UnixNano()) / 1e9
	}

	dirty := false
	state, exists := e.windows[key]
	if !exists {
		state = agQuotaWindowState{ResetEpoch: resetEpoch}
		if fallbackPriorCostUSD > 0 {
			v := fallbackPriorCostUSD
			state.PriorCostUSD = &v
		}
		if fallbackPriorTokens > 0 {
			v := fallbackPriorTokens
			state.PriorTokens = &v
		}
	}

	if state.PriorCostUSD == nil && fallbackPriorCostUSD > 0 {
		v := fallbackPriorCostUSD
		state.PriorCostUSD = &v
		if fallbackPriorTokens > 0 {
			t := fallbackPriorTokens
			state.PriorTokens = &t
		}
		dirty = true
	}

	// Ignore late out-of-order observations from an older cycle.
	if resetEpoch > 0 && state.ResetEpoch > 0 && resetEpoch < state.ResetEpoch-agQuotaResetShiftSeconds {
		if state.PriorCostUSD != nil && *state.PriorCostUSD > 0 {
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

	// Forward cycle rollover -> archive previous cycle into Empirical Bayes prior.
	if recordObservation && resetEpoch > 0 && state.ResetEpoch > 0 && resetEpoch > state.ResetEpoch+agQuotaResetShiftSeconds {
		if state.LastUsed >= agQuotaPriorUpdateMinUsed && state.LastRequests >= agQuotaPriorUpdateMinReqs && state.LastCostUSD > 0 {
			prevSlope := ComputeAGTheilSenSlope(state.Samples, nil, agQuotaSlopeMinSpan, agQuotaSlopeMinPairDu, func(s AGQuotaSample) float64 { return s.CostUSD })
			prevCostEst := state.LastCostUSD / state.LastUsed
			if prevSlope != nil {
				prevCostEst = *prevSlope
			}
			prevTokSlope := ComputeAGTheilSenSlope(state.Samples, nil, agQuotaSlopeMinSpan, agQuotaSlopeMinPairDu, func(s AGQuotaSample) float64 { return float64(s.Tokens) })
			prevTokEst := float64(state.LastTokens) / state.LastUsed
			if prevTokSlope != nil {
				prevTokEst = *prevTokSlope
			}
			if isFinitePos(prevCostEst) {
				var newPrior float64
				if state.PriorCostUSD != nil && *state.PriorCostUSD > 0 {
					newPrior = 0.5*(*state.PriorCostUSD) + 0.5*prevCostEst
				} else {
					newPrior = prevCostEst
				}
				state.PriorCostUSD = &newPrior
				if isFinitePos(prevTokEst) {
					var newTok int64
					if state.PriorTokens != nil && *state.PriorTokens > 0 {
						newTok = int64(math.Round(0.5*float64(*state.PriorTokens) + 0.5*prevTokEst))
					} else {
						newTok = int64(math.Round(prevTokEst))
					}
					state.PriorTokens = &newTok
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
		dirty = true
	} else if recordObservation && resetEpoch > 0 && state.ResetEpoch == 0 {
		state.ResetEpoch = resetEpoch
		dirty = true
	}

	var liveSample *AGQuotaSample
	if isFinitePos(usedFraction) && usedFraction <= 1.0 && isFinitePos(spentCostUSD) {
		sample := AGQuotaSample{
			U:        usedFraction,
			CostUSD:  spentCostUSD,
			Tokens:   max(int64(0), spentTokens),
			Requests: max(0, requestCount),
		}
		liveSample = &sample
		if recordObservation {
			n := len(state.Samples)
			if n > 0 && sample.U < state.Samples[n-1].U-agQuotaMidCycleBounceDelta {
				// Mid-cycle bounce: restart slope sampling and persist suppression until multi-point slope forms.
				state.Samples = []AGQuotaSample{sample}
				state.AwaitingPostBounceSlope = true
				dirty = true
			} else if n == 0 || (sample.U >= state.Samples[n-1].U+agQuotaSampleMinStep && sample.CostUSD >= state.Samples[n-1].CostUSD) {
				state.Samples = append(state.Samples, sample)
				if len(state.Samples) > agQuotaMaxSamples {
					state.Samples = ThinAGQuotaSamples(state.Samples, agQuotaMaxSamples)
				}
				dirty = true
			}

			if sample.U != state.LastUsed || sample.Requests != state.LastRequests || math.Abs(sample.CostUSD-state.LastCostUSD) > 0.01 {
				state.LastUsed = sample.U
				state.LastRequests = sample.Requests
				state.LastCostUSD = sample.CostUSD
				state.LastTokens = sample.Tokens
				dirty = true
			}
		}
	}

	var slopeCost *float64
	var activeCostEst, activeTokEst *float64
	if liveSample != nil {
		var liveArg *AGQuotaSample
		if recordObservation {
			liveArg = liveSample
		}
		slopeCost = ComputeAGTheilSenSlope(state.Samples, liveArg, agQuotaSlopeMinSpan, agQuotaSlopeMinPairDu, func(s AGQuotaSample) float64 { return s.CostUSD })
		if slopeCost != nil && state.AwaitingPostBounceSlope {
			state.AwaitingPostBounceSlope = false
			dirty = true
		}
		if slopeCost != nil {
			v := *slopeCost
			activeCostEst = &v
		} else if !state.AwaitingPostBounceSlope {
			v := liveSample.CostUSD / liveSample.U
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				activeCostEst = &v
			}
		}

		slopeTok := ComputeAGTheilSenSlope(state.Samples, liveArg, agQuotaSlopeMinSpan, agQuotaSlopeMinPairDu, func(s AGQuotaSample) float64 { return float64(s.Tokens) })
		if slopeTok != nil {
			v := *slopeTok
			activeTokEst = &v
		} else if !state.AwaitingPostBounceSlope {
			v := float64(liveSample.Tokens) / liveSample.U
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				activeTokEst = &v
			}
		}
	}

	e.windows[key] = state
	if dirty && canPersist && !e.readOnlyFutureVersion {
		e.saveLocked()
	}

	// Case 1: Warm-start (historical prior available)
	if state.PriorCostUSD != nil && *state.PriorCostUSD > 0 {
		priorCost := *state.PriorCostUSD
		var priorTokens int64
		if state.PriorTokens != nil {
			priorTokens = *state.PriorTokens
		}
		if liveSample == nil || activeCostEst == nil || liveSample.U < agQuotaWarmMinUsed {
			return &AGQuotaCapacityEstimate{
				FullCostUSD:   priorCost,
				FullTokens:    priorTokens,
				UsedPriorOnly: true,
				SampleCount:   len(state.Samples),
			}
		}

		if slopeCost != nil {
			ratio := *slopeCost / priorCost
			isRegimeShift := liveSample.U >= agQuotaShiftMinUsed &&
				liveSample.Requests >= agQuotaShiftMinReqs &&
				(ratio > agQuotaShiftHighRatio || ratio < agQuotaShiftLowRatio)
			if isRegimeShift {
				estTok := priorTokens
				if activeTokEst != nil {
					estTok = int64(math.Round(*activeTokEst))
				}
				return &AGQuotaCapacityEstimate{
					FullCostUSD: math.Max(*slopeCost, liveSample.CostUSD),
					FullTokens:  max(estTok, liveSample.Tokens),
					SampleCount: len(state.Samples),
				}
			}
		} else if (*activeCostEst / priorCost) < agQuotaShiftLowRatio {
			return &AGQuotaCapacityEstimate{
				FullCostUSD:        math.Max(priorCost, liveSample.CostUSD),
				FullTokens:         max(priorTokens, liveSample.Tokens),
				IsBlendedWithPrior: true,
				SampleCount:        len(state.Samples),
			}
		}

		rawW := liveSample.U / (liveSample.U + agQuotaPriorShrinkU0)
		w := rawW
		if slopeCost == nil {
			w = math.Min(rawW, 0.35)
		}
		blendedCost := w*(*activeCostEst) + (1.0-w)*priorCost
		var blendedTok float64
		priorTokF := float64(priorTokens)
		if priorTokF > 0 && activeTokEst != nil {
			blendedTok = w*(*activeTokEst) + (1.0-w)*priorTokF
		} else if activeTokEst != nil {
			blendedTok = *activeTokEst
		} else {
			blendedTok = priorTokF
		}
		return &AGQuotaCapacityEstimate{
			FullCostUSD:        math.Max(blendedCost, liveSample.CostUSD),
			FullTokens:         max(int64(math.Round(blendedTok)), liveSample.Tokens),
			IsBlendedWithPrior: true,
			SampleCount:        len(state.Samples),
		}
	}

	// Case 2: Cold-start (no historical prior yet)
	if liveSample != nil && activeCostEst != nil {
		qualifies := (liveSample.U >= agQuotaColdMinUsed && liveSample.Requests >= agQuotaColdMinReqs) ||
			liveSample.U >= agQuotaSoloMinUsed
		if qualifies {
			var estTok int64
			if activeTokEst != nil {
				estTok = int64(math.Round(*activeTokEst))
			}
			return &AGQuotaCapacityEstimate{
				FullCostUSD: math.Max(*activeCostEst, liveSample.CostUSD),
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
