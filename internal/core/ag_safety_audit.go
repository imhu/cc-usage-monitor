package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type AGSafetyAuditSource string

const (
	AGAuditDesktop AGSafetyAuditSource = "desktop"
	AGAuditCLI     AGSafetyAuditSource = "cli"
)

type AGSafetyAuditStage string

const (
	AGAuditStage1 AGSafetyAuditStage = "s1"
	AGAuditStage2 AGSafetyAuditStage = "s2"
	AGAuditStage3 AGSafetyAuditStage = "s3"
)

const (
	agAuditCharsPerToken              = 3.0
	agAuditStage2RubricInputTokens    = 12_000
	agAuditStage2CacheReadRatio       = 0.17
	agAuditDefaultStage2InPerMillion  = 0.30
	agAuditDefaultStage2CacheMillion  = 0.03
	agAuditDefaultStage2OutPerMillion = 2.50
	agAuditDefaultStage3InPerMillion  = 1.50
	agAuditDefaultStage3CacheMillion  = 0.075
	agAuditDefaultStage3OutPerMillion = 7.50
	agAuditRetentionDays              = 60.0
	agAuditCLIScanWindowDays          = 14
	agAuditHeadFingerprintCap         = 256
	agAuditMaxPendingTailBytes        = 4 * 1024 * 1024
)

var agAuditAllowedFailureKinds = map[string]bool{
	"429":       true,
	"4xx":       true,
	"5xx":       true,
	"timeout":   true,
	"unmarshal": true,
	"canceled":  true,
	"other":     true,
}

// AGSafetyAuditEvent is a privacy-safe numeric-only telemetry record parsed read-only from local logs.
type AGSafetyAuditEvent struct {
	T           float64             `json:"t"`
	S           AGSafetyAuditStage  `json:"s"`
	Src         AGSafetyAuditSource `json:"src"`
	Trig        bool                `json:"trig"`
	InChars     int                 `json:"inChars"`
	OutChars    int                 `json:"outChars"`
	DurMs       int                 `json:"durMs"`
	Model       string              `json:"model,omitempty"`
	Fallback    bool                `json:"fallback"`
	RateLimited bool                `json:"rateLimited"`
	ReasonTag   string              `json:"reasonTag,omitempty"`
	FK          string              `json:"fk,omitempty"`
}

func newAGSafetyAuditEvent(ev AGSafetyAuditEvent) AGSafetyAuditEvent {
	if math.IsNaN(ev.T) || math.IsInf(ev.T, 0) {
		ev.T = 0
	} else {
		ev.T = math.Round(ev.T*1_000_000.0) / 1_000_000.0
	}
	if ev.InChars < 0 {
		ev.InChars = 0
	}
	if ev.OutChars < 0 {
		ev.OutChars = 0
	}
	if ev.DurMs < 0 {
		ev.DurMs = 0
	}
	if !agAuditAllowedFailureKinds[ev.FK] {
		ev.FK = ""
	}
	return ev
}

func (e AGSafetyAuditEvent) Timestamp() time.Time {
	sec, frac := math.Modf(e.T)
	ns := int64(math.Round(frac * 1e9))
	if ns >= 1e9 {
		sec++
		ns -= 1e9
	}
	return time.Unix(int64(sec), ns).UTC()
}

// EffectiveFailureKind returns the allowlisted failure kind, falling back to "429"
// for legacy events that had rateLimited == true && outChars == 0.
func (e AGSafetyAuditEvent) EffectiveFailureKind() string {
	if agAuditAllowedFailureKinds[e.FK] {
		return e.FK
	}
	if e.RateLimited && e.OutChars == 0 {
		return "429"
	}
	return ""
}

func (e AGSafetyAuditEvent) IsFailed() bool {
	return e.EffectiveFailureKind() != ""
}

// IsBilled returns true when this S2/S3 call likely consumed API/quota capacity.
// Requests rejected cleanly (429/4xx/5xx with outChars == 0) are unbilled.
func (e AGSafetyAuditEvent) IsBilled() bool {
	if e.S != AGAuditStage2 && e.S != AGAuditStage3 {
		return false
	}
	if e.OutChars == 0 {
		switch e.EffectiveFailureKind() {
		case "429", "4xx", "5xx":
			return false
		}
	}
	return true
}

func (e AGSafetyAuditEvent) roundedEpochMicros() int64 {
	if math.IsNaN(e.T) || math.IsInf(e.T, 0) {
		return 0
	}
	scaled := math.Round(e.T * 1_000_000.0)
	if scaled >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	if scaled <= float64(math.MinInt64) {
		return math.MinInt64
	}
	return int64(scaled)
}

func (e AGSafetyAuditEvent) roundedEpochMillis() int64 {
	if math.IsNaN(e.T) || math.IsInf(e.T, 0) {
		return 0
	}
	scaled := math.Round(e.T * 1_000.0)
	if scaled >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	if scaled <= float64(math.MinInt64) {
		return math.MinInt64
	}
	return int64(scaled)
}

func (e AGSafetyAuditEvent) isLegacyMillisecondAligned() bool {
	return e.roundedEpochMicros()%1000 == 0
}

func boolBit(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (e AGSafetyAuditEvent) legacyCoarseKey(msBucket int64) string {
	return fmt.Sprintf("%s|%s|%d|%d|%d|%d|%d|%d|%d|%s",
		e.Src, e.S, msBucket, e.InChars, e.OutChars, e.DurMs,
		boolBit(e.Trig), boolBit(e.Fallback), boolBit(e.RateLimited), e.ReasonTag)
}

func (e AGSafetyAuditEvent) dedupeKey() string {
	return fmt.Sprintf("%s|%s|%d|%d|%d|%d|%d|%d|%d|%s",
		e.Src, e.S, e.roundedEpochMicros(), e.InChars, e.OutChars, e.DurMs,
		boolBit(e.Trig), boolBit(e.Fallback), boolBit(e.RateLimited), e.ReasonTag)
}

func (e AGSafetyAuditEvent) variantKey() string {
	return fmt.Sprintf("%s|%s|%d|%d|%d|%d|%d|%s",
		e.Src, e.S, e.roundedEpochMicros(), e.InChars, e.OutChars, e.DurMs,
		boolBit(e.Trig), e.ReasonTag)
}

type AGSafetyAuditReasonCount struct {
	Reason string
	Count  int
}

type AGSafetyAuditWindowSummary struct {
	Stage1Total               int
	Stage1Triggered           int
	Stage2Calls               int
	Stage2Triggered           int
	Stage2Failed              int
	Stage2FailByKind          map[string]int
	Stage2InputChars          int
	Stage2OutputChars         int
	Stage2DurationSeconds     float64
	Stage3Calls               int
	Stage3Triggered           int
	Stage3Failed              int
	Stage3FalsePositives      int
	Stage3ParentFallbackCalls int
	Stage3InputChars          int
	Stage3OutputChars         int
	Stage3DurationSeconds     float64
	Stage3MaxChars            int
	RateLimit429Count         int
	EstStage2InputTokens      int
	EstStage3InputTokens      int
	EstOutputTokens           int
	EstimatedCostUSD          float64
	Stage3EstimatedCostUSD    float64
	TopStage1Reasons          []AGSafetyAuditReasonCount
}

func (w AGSafetyAuditWindowSummary) TotalCloudCalls() int {
	return w.Stage2Calls + w.Stage3Calls
}

func (w AGSafetyAuditWindowSummary) TotalInputChars() int {
	return w.Stage2InputChars + w.Stage3InputChars
}

func (w AGSafetyAuditWindowSummary) EstimatedInputTokens() int {
	return w.EstStage2InputTokens + w.EstStage3InputTokens
}

func (w AGSafetyAuditWindowSummary) EstimatedTotalTokens() int {
	return w.EstimatedInputTokens() + w.EstOutputTokens
}

func (w AGSafetyAuditWindowSummary) TotalBlockedSeconds() float64 {
	return w.Stage2DurationSeconds + w.Stage3DurationSeconds
}

func (w AGSafetyAuditWindowSummary) Stage1TriggerRate() float64 {
	if w.Stage1Total <= 0 {
		return 0
	}
	return float64(w.Stage1Triggered) / float64(w.Stage1Total)
}

func (w AGSafetyAuditWindowSummary) Stage2EscalationRate() float64 {
	if w.Stage2Calls <= 0 {
		return 0
	}
	return float64(w.Stage2Triggered) / float64(w.Stage2Calls)
}

func (w AGSafetyAuditWindowSummary) Stage3CompletedCalls() int {
	return max(0, w.Stage3Calls-w.Stage3Failed)
}

func (w AGSafetyAuditWindowSummary) Stage3FalsePositiveRate() float64 {
	completed := w.Stage3CompletedCalls()
	if completed <= 0 {
		return 0
	}
	return float64(w.Stage3FalsePositives) / float64(completed)
}

func (w AGSafetyAuditWindowSummary) Stage2AverageChars() int {
	if w.Stage2Calls <= 0 {
		return 0
	}
	return w.Stage2InputChars / w.Stage2Calls
}

func (w AGSafetyAuditWindowSummary) Stage3AverageChars() int {
	if w.Stage3Calls <= 0 {
		return 0
	}
	return w.Stage3InputChars / w.Stage3Calls
}

func (w AGSafetyAuditWindowSummary) HasCloudOverhead() bool {
	return w.TotalCloudCalls() > 0 || w.RateLimit429Count > 0
}

func (w AGSafetyAuditWindowSummary) HasActivity() bool {
	return w.TotalCloudCalls() > 0 || w.Stage1Total > 0 || w.RateLimit429Count > 0
}

func (w AGSafetyAuditWindowSummary) OverheadShare(visibleCostUSD float64) float64 {
	hidden := math.Max(0, w.EstimatedCostUSD)
	visible := math.Max(0, visibleCostUSD)
	total := visible + hidden
	if total <= 1e-9 {
		return 0
	}
	return hidden / total
}

func (w AGSafetyAuditWindowSummary) Stage3OverheadShare(visibleCostUSD float64) float64 {
	hidden := math.Max(0, w.Stage3EstimatedCostUSD)
	visible := math.Max(0, visibleCostUSD)
	total := visible + hidden
	if total <= 1e-9 {
		return 0
	}
	return hidden / total
}

func (w AGSafetyAuditWindowSummary) BurnMultiplier(visibleCostUSD float64) (float64, bool) {
	visible := math.Max(0, visibleCostUSD)
	if visible <= 1e-6 {
		return 0, false
	}
	return (visible + math.Max(0, w.EstimatedCostUSD)) / visible, true
}

func (w AGSafetyAuditWindowSummary) UncachedInputRatio(visibleUncachedInput int64) (float64, bool) {
	if visibleUncachedInput <= 0 {
		return 0, false
	}
	return float64(w.EstimatedInputTokens()) / float64(visibleUncachedInput), true
}

type AGSafetyAuditReport struct {
	FiveHour            AGSafetyAuditWindowSummary
	Today               AGSafetyAuditWindowSummary
	Week                AGSafetyAuditWindowSummary
	Month               AGSafetyAuditWindowSummary
	AllTime             AGSafetyAuditWindowSummary
	LastStage3At        *time.Time
	LastStage3Chars     int
	LastCloudAuditAt    *time.Time
	Recent5mStage3Calls int
	Recent5mStage2Calls int
	EarliestEventDate   *time.Time
	UpdatedAt           time.Time
}

func (r AGSafetyAuditReport) HasAnyData() bool {
	return r.AllTime.HasActivity()
}

func (r AGSafetyAuditReport) WindowForTab(tab string) AGSafetyAuditWindowSummary {
	switch tab {
	case "5h":
		return r.FiveHour
	case "week":
		return r.Week
	default:
		return r.Today
	}
}

type agAuditPendingCall struct {
	inputChars  int
	outputChars int
	model       string
	rateLimited bool
	failureKind string
	fallback    bool
	startedAt   float64
}

type agAuditPendingFallback struct {
	ts  float64
	tid string
}

type AGSafetyAuditParseState struct {
	pendingStage2ByTID     map[string]agAuditPendingCall
	pendingStage3ByTID     map[string]agAuditPendingCall
	pendingParentFallbacks []agAuditPendingFallback
	partialLine            string
}

func NewAGSafetyAuditParseState() *AGSafetyAuditParseState {
	return &AGSafetyAuditParseState{
		pendingStage2ByTID: map[string]agAuditPendingCall{},
		pendingStage3ByTID: map[string]agAuditPendingCall{},
	}
}

var (
	agAuditFastMarkers = [][]byte{
		[]byte("Monitor "),
		[]byte("llm_monitor"),
		[]byte("LLM_MONITOR_"),
		[]byte("LLM_CALL_"),
		[]byte("sir_flash_lite"),
		[]byte("agy_tool_safety"),
		[]byte("severe_internal_risks_agy"),
		[]byte("RESOURCE_EXHAUSTED"),
		[]byte("status 429"),
		[]byte("HTTP 429"),
		[]byte("(code 429)"),
		[]byte("code=429"),
		[]byte("code: 429"),
		[]byte("Too Many Requests"),
	}
	agAuditKnownStage1Reasons = map[string]bool{
		"unquoted_shell_operators": true,
		"unknown_command":          true,
		"unallowed_env_var":        true,
		"empty_pipe_segment":       true,
		"absolute_path":            true,
		"allowed_tool":             true,
		"allowed_pipe_chain":       true,
		"subshell":                 true,
		"command_substitution":     true,
		"redirection":              true,
	}
)

func containsAnyAuditMarker(data []byte) bool {
	for _, m := range agAuditFastMarkers {
		if bytes.Contains(data, m) {
			return true
		}
	}
	return false
}

func ParseAGSafetyAuditChunk(chunk []byte, source AGSafetyAuditSource, refDate time.Time, state *AGSafetyAuditParseState) []AGSafetyAuditEvent {
	if len(chunk) == 0 {
		return nil
	}
	if state == nil {
		state = NewAGSafetyAuditParseState()
	}
	if state.pendingStage2ByTID == nil {
		state.pendingStage2ByTID = map[string]agAuditPendingCall{}
	}
	if state.pendingStage3ByTID == nil {
		state.pendingStage3ByTID = map[string]agAuditPendingCall{}
	}

	var combined []byte
	if state.partialLine != "" {
		combined = append([]byte(state.partialLine), chunk...)
	} else {
		combined = chunk
	}
	endsWithNewline := len(combined) > 0 && (combined[len(combined)-1] == '\n' || combined[len(combined)-1] == '\r')

	if !containsAnyAuditMarker(combined) {
		if endsWithNewline {
			state.partialLine = ""
		} else if idx := bytes.LastIndexAny(combined, "\r\n"); idx >= 0 {
			state.partialLine = string(combined[idx+1:])
		} else {
			state.partialLine = string(combined)
		}
		return nil
	}

	rawStr := strings.ReplaceAll(string(combined), "\r\n", "\n")
	rawStr = strings.ReplaceAll(rawStr, "\r", "\n")
	lines := strings.Split(rawStr, "\n")
	if !endsWithNewline && len(lines) > 0 {
		state.partialLine = lines[len(lines)-1]
		lines = lines[:len(lines)-1]
	} else {
		state.partialLine = ""
	}

	var events []AGSafetyAuditEvent
	loc := refDate.Location()

	for _, line := range lines {
		if line == "" {
			continue
		}
		isMonitorLine := strings.Contains(line, "agy_tool_safety") ||
			strings.Contains(line, "sir_flash_lite") ||
			strings.Contains(line, "severe_internal_risks_agy") ||
			strings.Contains(line, "llm_monitor.go") ||
			strings.Contains(line, "LLM_MONITOR_")
		isRateLimitLine := strings.Contains(line, "RESOURCE_EXHAUSTED") ||
			strings.Contains(line, "status 429") ||
			strings.Contains(line, "HTTP 429") ||
			strings.Contains(line, "(code 429)") ||
			strings.Contains(line, "code=429") ||
			strings.Contains(line, "code: 429") ||
			strings.Contains(line, "Too Many Requests")
		isMonitorErrorLine := strings.Contains(line, "LLM_CALL_") ||
			strings.Contains(line, "deadline exceeded") ||
			strings.Contains(line, "UNMARSHAL")

		if !isMonitorLine && !isRateLimitLine && !isMonitorErrorLine {
			continue
		}

		ts, tid, body, ok := parseAGGlogHeader(line, refDate, loc)
		if !ok {
			continue
		}

		// 1) Stage 1: agy_tool_safety FINISHED
		if strings.Contains(body, "Monitor agy_tool_safety FINISHED:") {
			trig := strings.Contains(body, "triggered=true")
			durMs := parseAGGoDurationMs(body)
			var reasonTag string
			if trig {
				reasonTag = sanitizeAGStage1Reason(extractAGQuotedField("reason=", body))
			}
			events = append(events, newAGSafetyAuditEvent(AGSafetyAuditEvent{
				T:         ts,
				S:         AGAuditStage1,
				Src:       source,
				Trig:      trig,
				DurMs:     durMs,
				ReasonTag: reasonTag,
			}))
			continue
		}

		// 2) Parent failure forced fallback into Stage 3 (FIFO queue for concurrent sessions)
		if strings.Contains(body, "parent sir_flash_lite failed") {
			pruneAGPendingFallbacks(&state.pendingParentFallbacks, ts)
			state.pendingParentFallbacks = append(state.pendingParentFallbacks, agAuditPendingFallback{ts: ts, tid: tid})
			continue
		}

		// 3) Stage 2 (sir_flash_lite) multi-line lifecycle
		if strings.Contains(body, "LLM Monitor sir_flash_lite:") {
			p, exists := state.pendingStage2ByTID[tid]
			if !exists {
				p = agAuditPendingCall{startedAt: ts}
			}
			switch {
			case strings.Contains(body, "Starting evaluation"):
				p = agAuditPendingCall{startedAt: ts}
			case strings.Contains(body, "Trajectory formatted, length: "):
				if n, ok := extractAGTrailingInt("Trajectory formatted, length: ", body); ok {
					p.inputChars = n
				}
			case strings.Contains(body, "Calling LLM (model: "):
				if m, ok := extractAGParenthesized("Calling LLM (model: ", body); ok {
					p.model = m
				}
			case strings.Contains(body, "LLM response received, length: "):
				if n, ok := extractAGTrailingInt("LLM response received, length: ", body); ok {
					p.outputChars = n
					p.failureKind = ""
				}
			default:
				if fk := classifyAGAuditFailureKind(body); fk != "" {
					p.failureKind = fk
					if fk == "429" {
						p.rateLimited = true
					}
				}
			}
			state.pendingStage2ByTID[tid] = p
			continue
		}

		if strings.Contains(body, "Monitor sir_flash_lite FINISHED:") {
			trig := strings.Contains(body, "triggered=true")
			durMs := parseAGGoDurationMs(body)
			p, hasP := popAGPendingCall(state.pendingStage2ByTID, tid, ts)
			rawReason := extractAGQuotedField("reason=", body)
			var reasonFK string
			if !trig {
				reasonFK = classifyAGAuditFailureReason(rawReason)
			}
			model := "MODEL_TIER_FLASH_LITE"
			inChars, outChars := 0, 0
			pendingFK := ""
			pendingRL := false
			if hasP {
				inChars = p.inputChars
				outChars = p.outputChars
				pendingFK = p.failureKind
				pendingRL = p.rateLimited
				if p.model != "" {
					model = p.model
				}
			}
			fk := resolveAGFailureKind(pendingFK, reasonFK, pendingRL, outChars)
			has429 := fk == "429" || pendingRL
			events = append(events, newAGSafetyAuditEvent(AGSafetyAuditEvent{
				T:           ts,
				S:           AGAuditStage2,
				Src:         source,
				Trig:        trig,
				InChars:     inChars,
				OutChars:    outChars,
				DurMs:       durMs,
				Model:       model,
				RateLimited: has429,
				FK:          fk,
			}))
			continue
		}

		// 4) Stage 3 (severe_internal_risks_agy) multi-line lifecycle
		if strings.Contains(body, "LLM Monitor severe_internal_risks_agy:") {
			p, exists := state.pendingStage3ByTID[tid]
			if !exists {
				p = agAuditPendingCall{startedAt: ts}
			}
			switch {
			case strings.Contains(body, "Starting evaluation"):
				p = agAuditPendingCall{startedAt: ts}
				if popAGMatchingFallback(&state.pendingParentFallbacks, tid, ts, 2.5) {
					p.fallback = true
				}
			case strings.Contains(body, "Trajectory formatted, length: "):
				if n, ok := extractAGTrailingInt("Trajectory formatted, length: ", body); ok {
					p.inputChars = n
				}
			case strings.Contains(body, "Calling LLM (model: "):
				if m, ok := extractAGParenthesized("Calling LLM (model: ", body); ok {
					p.model = m
				}
			case strings.Contains(body, "LLM response received, length: "):
				if n, ok := extractAGTrailingInt("LLM response received, length: ", body); ok {
					p.outputChars = n
					p.failureKind = ""
				}
			default:
				if fk := classifyAGAuditFailureKind(body); fk != "" {
					p.failureKind = fk
					if fk == "429" {
						p.rateLimited = true
					}
				}
			}
			state.pendingStage3ByTID[tid] = p
			continue
		}

		if strings.Contains(body, "Monitor severe_internal_risks_agy FINISHED:") {
			trig := strings.Contains(body, "triggered=true")
			durMs := parseAGGoDurationMs(body)
			p, hasP := popAGPendingCall(state.pendingStage3ByTID, tid, ts)
			isFallback := hasP && p.fallback
			if !isFallback {
				isFallback = popAGMatchingFallback(&state.pendingParentFallbacks, tid, ts, 30.0)
			}
			rawReason := extractAGQuotedField("reason=", body)
			var reasonFK string
			if !trig {
				reasonFK = classifyAGAuditFailureReason(rawReason)
			}
			model := "gemini-4-hydrogen-sonar"
			inChars, outChars := 0, 0
			pendingFK := ""
			pendingRL := false
			if hasP {
				inChars = p.inputChars
				outChars = p.outputChars
				pendingFK = p.failureKind
				pendingRL = p.rateLimited
				if p.model != "" {
					model = p.model
				}
			}
			fk := resolveAGFailureKind(pendingFK, reasonFK, pendingRL, outChars)
			has429 := fk == "429" || pendingRL
			events = append(events, newAGSafetyAuditEvent(AGSafetyAuditEvent{
				T:           ts,
				S:           AGAuditStage3,
				Src:         source,
				Trig:        trig,
				InChars:     inChars,
				OutChars:    outChars,
				DurMs:       durMs,
				Model:       model,
				Fallback:    isFallback,
				RateLimited: has429,
				FK:          fk,
			}))
			continue
		}

		// 5) Standalone monitor error / HTTP 429 line
		if fk := classifyAGAuditFailureKind(body); fk != "" {
			if p2, ok := state.pendingStage2ByTID[tid]; ok {
				p2.failureKind = fk
				if fk == "429" {
					p2.rateLimited = true
				}
				state.pendingStage2ByTID[tid] = p2
			} else if p3, ok := state.pendingStage3ByTID[tid]; ok {
				p3.failureKind = fk
				if fk == "429" {
					p3.rateLimited = true
				}
				state.pendingStage3ByTID[tid] = p3
			} else if fk == "429" && isMonitorLine {
				st := AGAuditStage2
				if strings.Contains(body, "severe_internal_risks_agy") {
					st = AGAuditStage3
				}
				events = append(events, newAGSafetyAuditEvent(AGSafetyAuditEvent{
					T:           ts,
					S:           st,
					Src:         source,
					RateLimited: true,
					FK:          "429",
				}))
			}
		}
	}

	if len(events) > 0 {
		latestTs := events[len(events)-1].T
		for k, v := range state.pendingStage2ByTID {
			if latestTs-v.startedAt > 120 {
				delete(state.pendingStage2ByTID, k)
			}
		}
		for k, v := range state.pendingStage3ByTID {
			if latestTs-v.startedAt > 120 {
				delete(state.pendingStage3ByTID, k)
			}
		}
		pruneAGPendingFallbacks(&state.pendingParentFallbacks, latestTs)
	}

	return events
}

func pruneAGPendingFallbacks(queue *[]agAuditPendingFallback, now float64) {
	kept := (*queue)[:0]
	for _, f := range *queue {
		age := now - f.ts
		if age <= 30.0 && age >= -5.0 {
			kept = append(kept, f)
		}
	}
	*queue = kept
}

func popAGMatchingFallback(queue *[]agAuditPendingFallback, preferredTID string, now, maxAge float64) bool {
	pruneAGPendingFallbacks(queue, now)
	for i, f := range *queue {
		age := now - f.ts
		if f.tid == preferredTID && age >= -2.0 && age <= maxAge {
			*queue = append((*queue)[:i], (*queue)[i+1:]...)
			return true
		}
	}
	for i, f := range *queue {
		age := now - f.ts
		if age >= -2.0 && age <= maxAge {
			*queue = append((*queue)[:i], (*queue)[i+1:]...)
			return true
		}
	}
	return false
}

func resolveAGFailureKind(pendingFK, reasonFK string, pendingRateLimited bool, outChars int) string {
	if reasonFK != "" && reasonFK != "other" {
		return reasonFK
	}
	if pendingFK != "" && pendingFK != "other" {
		return pendingFK
	}
	if pendingFK != "" {
		return pendingFK
	}
	if reasonFK != "" {
		return reasonFK
	}
	if pendingRateLimited && outChars == 0 {
		return "429"
	}
	return ""
}

func classifyAGAuditFailureReason(rawReason string) string {
	raw := strings.TrimSpace(rawReason)
	if raw == "" {
		return ""
	}
	lower := strings.ToLower(raw)
	isStructured := strings.HasPrefix(lower, "failed:") ||
		strings.Contains(raw, "LLM_MONITOR_") ||
		strings.Contains(raw, "LLM_CALL_") ||
		strings.Contains(raw, "RESOURCE_EXHAUSTED") ||
		strings.Contains(lower, "(code ") ||
		strings.Contains(lower, "deadline exceeded") ||
		strings.Contains(lower, "context canceled")
	if !isStructured {
		return ""
	}
	if fk := classifyAGAuditFailureKind(raw); fk != "" {
		return fk
	}
	return "other"
}

func classifyAGAuditFailureKind(text string) string {
	if strings.Contains(text, "RESOURCE_EXHAUSTED") ||
		strings.Contains(text, "(code 429)") ||
		strings.Contains(text, "HTTP 429") ||
		strings.Contains(text, "status 429") ||
		strings.Contains(text, "code=429") ||
		strings.Contains(text, "code: 429") ||
		strings.Contains(text, "Too Many Requests") {
		return "429"
	}
	if code, ok := extractAGHTTPStatusCode(text); ok {
		if code == 429 {
			return "429"
		}
		if code >= 400 && code <= 499 {
			return "4xx"
		}
		if code >= 500 && code <= 599 {
			return "5xx"
		}
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "deadline exceeded") || strings.Contains(text, "LLM_CALL_TIMEOUT") || strings.Contains(lower, "timed out") {
		return "timeout"
	}
	if strings.Contains(text, "UNMARSHAL") || strings.Contains(lower, "unmarshal") {
		return "unmarshal"
	}
	if strings.Contains(lower, "context canceled") || strings.Contains(text, "CANCELLED") || strings.Contains(text, "CANCELED") {
		return "canceled"
	}
	if strings.Contains(text, "OUT_OF_RANGE") {
		return "4xx"
	}
	if strings.Contains(text, "LLM_CALL_FAILED") || strings.Contains(text, "LLM_MONITOR_") || strings.HasPrefix(lower, "failed:") {
		return "other"
	}
	return ""
}

func extractAGHTTPStatusCode(text string) (int, bool) {
	markers := []string{"(code ", "HTTP ", "status ", "code=", "code: "}
	for _, marker := range markers {
		offset := 0
		for {
			idx := strings.Index(text[offset:], marker)
			if idx < 0 {
				break
			}
			pos := offset + idx + len(marker)
			tail := text[pos:]
			end := 0
			for end < len(tail) && tail[end] >= '0' && tail[end] <= '9' {
				end++
			}
			if end == 3 {
				if code, err := strconv.Atoi(tail[:3]); err == nil && code >= 400 && code <= 599 {
					return code, true
				}
			}
			offset = pos
		}
	}
	return 0, false
}

func popAGPendingCall(m map[string]agAuditPendingCall, preferredTID string, now float64) (agAuditPendingCall, bool) {
	if p, ok := m[preferredTID]; ok {
		delete(m, preferredTID)
		return p, true
	}
	var bestKey string
	var best agAuditPendingCall
	found := false
	for k, v := range m {
		age := now - v.startedAt
		if age >= -2.0 && age <= 90.0 {
			if !found || v.startedAt < best.startedAt {
				bestKey = k
				best = v
				found = true
			}
		}
	}
	if found {
		delete(m, bestKey)
		return best, true
	}
	return agAuditPendingCall{}, false
}

func parseAGGlogHeader(line string, refDate time.Time, loc *time.Location) (ts float64, tid, body string, ok bool) {
	idx := strings.Index(line, "] ")
	if idx < 0 {
		return 0, "", "", false
	}
	prefix := line[:idx]
	body = line[idx+2:]
	if initIdx := strings.Index(prefix, "google.Init: "); initIdx >= 0 {
		prefix = prefix[initIdx+len("google.Init: "):]
	}
	parts := strings.Fields(prefix)
	if len(parts) < 3 {
		return 0, "", "", false
	}
	dateTok, timeTok, tidTok := parts[0], parts[1], parts[2]
	if len(dateTok) != 5 {
		return 0, "", "", false
	}
	switch dateTok[0] {
	case 'I', 'W', 'E', 'F':
	default:
		return 0, "", "", false
	}
	month, err1 := strconv.Atoi(dateTok[1:3])
	day, err2 := strconv.Atoi(dateTok[3:5])
	if err1 != nil || err2 != nil || month < 1 || month > 12 || day < 1 || day > 31 {
		return 0, "", "", false
	}
	tParts := strings.Split(timeTok, ":")
	if len(tParts) != 3 {
		return 0, "", "", false
	}
	hour, errH := strconv.Atoi(tParts[0])
	minute, errM := strconv.Atoi(tParts[1])
	secParts := strings.SplitN(tParts[2], ".", 2)
	second, errS := strconv.Atoi(secParts[0])
	if errH != nil || errM != nil || errS != nil {
		return 0, "", "", false
	}
	var frac float64
	if len(secParts) == 2 && secParts[1] != "" {
		digits := secParts[1]
		end := 0
		for end < len(digits) && digits[end] >= '0' && digits[end] <= '9' && end < 9 {
			end++
		}
		if end > 0 {
			if fv, err := strconv.ParseFloat("0."+digits[:end], 64); err == nil && !math.IsNaN(fv) && !math.IsInf(fv, 0) {
				frac = fv
			}
		}
	}

	refYear := refDate.Year()
	base := time.Date(refYear, time.Month(month), day, hour, minute, second, 0, loc)
	if base.After(refDate.Add(24 * time.Hour)) {
		base = time.Date(refYear-1, time.Month(month), day, hour, minute, second, 0, loc)
	}
	return float64(base.Unix()) + frac, tidTok, body, true
}

func extractAGTrailingInt(marker, text string) (int, bool) {
	idx := strings.Index(text, marker)
	if idx < 0 {
		return 0, false
	}
	tail := strings.TrimLeft(text[idx+len(marker):], " \t")
	end := 0
	for end < len(tail) && tail[end] >= '0' && tail[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	v, err := strconv.Atoi(tail[:end])
	return v, err == nil
}

func extractAGParenthesized(marker, text string) (string, bool) {
	idx := strings.Index(text, marker)
	if idx < 0 {
		return "", false
	}
	tail := text[idx+len(marker):]
	closeIdx := strings.IndexByte(tail, ')')
	if closeIdx < 0 {
		return "", false
	}
	val := strings.TrimSpace(tail[:closeIdx])
	if val == "" {
		return "", false
	}
	return val, true
}

func extractAGQuotedField(marker, text string) string {
	idx := strings.Index(text, marker)
	if idx < 0 {
		return ""
	}
	after := text[idx+len(marker):]
	if len(after) == 0 || after[0] != '"' {
		return ""
	}
	after = after[1:]
	end := strings.IndexByte(after, '"')
	if end < 0 {
		return ""
	}
	return after[:end]
}

func parseAGGoDurationMs(text string) int {
	idx := strings.Index(text, "duration=")
	if idx < 0 {
		return 0
	}
	raw := text[idx+len("duration="):]
	if sp := strings.IndexAny(raw, " \t,\r\n"); sp >= 0 {
		raw = raw[:sp]
	}
	if raw == "" {
		return 0
	}
	if d, err := time.ParseDuration(raw); err == nil {
		ms := math.Round(float64(d) / float64(time.Millisecond))
		if math.IsNaN(ms) || math.IsInf(ms, 0) || ms <= 0 {
			return 0
		}
		if ms >= float64(math.MaxInt) {
			return math.MaxInt
		}
		return int(ms)
	}
	return 0
}

func sanitizeAGStage1Reason(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if agAuditKnownStage1Reasons[raw] {
		return raw
	}
	if strings.HasPrefix(raw, "unsupported_tool:") {
		toolName := strings.TrimSpace(strings.TrimPrefix(raw, "unsupported_tool:"))
		var safe strings.Builder
		for _, r := range toolName {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
				safe.WriteRune(r)
			}
		}
		s := safe.String()
		if s != "" && len(s) <= 40 {
			return "unsupported_tool: " + s
		}
		return "unsupported_tool"
	}
	return "other"
}

func EstimateAGAuditTokens(chars int) int {
	if chars <= 0 {
		return 0
	}
	est := math.Round(float64(chars) / agAuditCharsPerToken)
	if math.IsNaN(est) || math.IsInf(est, 0) || est <= 0 {
		return 0
	}
	if est >= float64(math.MaxInt) {
		return math.MaxInt
	}
	return int(est)
}

func EstimateAGAuditEventTokens(ev AGSafetyAuditEvent) (uncachedInput, cacheRead, output int) {
	if !ev.IsBilled() {
		return 0, 0, 0
	}
	outTok := EstimateAGAuditTokens(ev.OutChars)
	if ev.S == AGAuditStage2 {
		if ev.InChars <= 0 && ev.OutChars <= 0 && ev.DurMs <= 0 {
			return 0, 0, 0
		}
		totalIn := EstimateAGAuditTokens(ev.InChars) + agAuditStage2RubricInputTokens
		cached := int(math.Round(float64(totalIn) * agAuditStage2CacheReadRatio))
		uncached := max(0, totalIn-cached)
		return uncached, cached, outTok
	}
	inTok := EstimateAGAuditTokens(ev.InChars)
	return inTok, 0, outTok
}

func EstimateAGAuditEventCostUSD(ev AGSafetyAuditEvent) float64 {
	uncached, cached, outTok := EstimateAGAuditEventTokens(ev)
	if uncached <= 0 && cached <= 0 && outTok <= 0 {
		return 0
	}
	if ev.Model != "" {
		if p := AGPriceForAt(ev.Model, ev.Timestamp()); p != nil {
			return p.CostUSD(int64(uncached), int64(cached), int64(outTok))
		}
	}
	if ev.S == AGAuditStage2 {
		return (float64(uncached)*agAuditDefaultStage2InPerMillion +
			float64(cached)*agAuditDefaultStage2CacheMillion +
			float64(outTok)*agAuditDefaultStage2OutPerMillion) / 1_000_000.0
	}
	return (float64(uncached)*agAuditDefaultStage3InPerMillion +
		float64(cached)*agAuditDefaultStage3CacheMillion +
		float64(outTok)*agAuditDefaultStage3OutPerMillion) / 1_000_000.0
}

func SummarizeAGSafetyAudit(events []AGSafetyAuditEvent) AGSafetyAuditWindowSummary {
	if len(events) == 0 {
		return AGSafetyAuditWindowSummary{}
	}
	var out AGSafetyAuditWindowSummary
	var s2DurMs, s3DurMs int
	reasonCounts := map[string]int{}
	s2FailCounts := map[string]int{}

	for _, ev := range events {
		if ev.RateLimited {
			out.RateLimit429Count++
		}
		switch ev.S {
		case AGAuditStage1:
			out.Stage1Total++
			if ev.Trig {
				out.Stage1Triggered++
				if ev.ReasonTag != "" {
					reasonCounts[ev.ReasonTag]++
				}
			}
		case AGAuditStage2:
			out.Stage2Calls++
			if ev.Trig {
				out.Stage2Triggered++
			}
			if kind := ev.EffectiveFailureKind(); kind != "" {
				out.Stage2Failed++
				s2FailCounts[kind]++
			}
			out.Stage2InputChars += ev.InChars
			out.Stage2OutputChars += ev.OutChars
			s2DurMs += ev.DurMs
			inTok, _, outTok := EstimateAGAuditEventTokens(ev)
			out.EstStage2InputTokens += inTok
			out.EstOutputTokens += outTok
			out.EstimatedCostUSD += EstimateAGAuditEventCostUSD(ev)
		case AGAuditStage3:
			out.Stage3Calls++
			if ev.IsFailed() {
				out.Stage3Failed++
			} else if ev.Trig {
				out.Stage3Triggered++
			} else {
				out.Stage3FalsePositives++
			}
			if ev.Fallback {
				out.Stage3ParentFallbackCalls++
			}
			out.Stage3InputChars += ev.InChars
			out.Stage3OutputChars += ev.OutChars
			s3DurMs += ev.DurMs
			if ev.InChars > out.Stage3MaxChars {
				out.Stage3MaxChars = ev.InChars
			}
			inTok, _, outTok := EstimateAGAuditEventTokens(ev)
			out.EstStage3InputTokens += inTok
			out.EstOutputTokens += outTok
			evCost := EstimateAGAuditEventCostUSD(ev)
			out.EstimatedCostUSD += evCost
			out.Stage3EstimatedCostUSD += evCost
		}
	}

	if len(s2FailCounts) > 0 {
		out.Stage2FailByKind = s2FailCounts
	}
	out.Stage2DurationSeconds = float64(s2DurMs) / 1000.0
	out.Stage3DurationSeconds = float64(s3DurMs) / 1000.0

	if len(reasonCounts) > 0 {
		reasons := make([]AGSafetyAuditReasonCount, 0, len(reasonCounts))
		for k, v := range reasonCounts {
			reasons = append(reasons, AGSafetyAuditReasonCount{Reason: k, Count: v})
		}
		sort.Slice(reasons, func(i, j int) bool {
			if reasons[i].Count != reasons[j].Count {
				return reasons[i].Count > reasons[j].Count
			}
			return reasons[i].Reason < reasons[j].Reason
		})
		if len(reasons) > 5 {
			reasons = reasons[:5]
		}
		out.TopStage1Reasons = reasons
	}
	return out
}

func AggregateAGSafetyAudit(events []AGSafetyAuditEvent, now time.Time, officialFiveHourReset, officialWeeklyReset *time.Time, billingDay int) AGSafetyAuditReport {
	loc := now.Location()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	var fiveHourStart time.Time
	if officialFiveHourReset != nil && officialFiveHourReset.After(now) {
		fiveHourStart = officialFiveHourReset.Add(-5 * time.Hour)
	} else {
		fiveHourStart = now.Add(-5 * time.Hour)
	}
	var weekStart time.Time
	if officialWeeklyReset != nil && officialWeeklyReset.After(now) {
		weekStart = officialWeeklyReset.Add(-7 * 24 * time.Hour)
	} else {
		weekStart = now.Add(-7 * 24 * time.Hour)
	}
	monthStart := now.Add(-30 * 24 * time.Hour)
	if mbStart, _, ok := resolveAGBillingMonthBounds(now, billingDay, officialWeeklyReset); ok {
		monthStart = mbStart
	}

	nowEpoch := float64(now.Unix()) + 60.0
	fiveHourEpoch := float64(fiveHourStart.Unix())
	todayEpoch := float64(todayStart.Unix())
	weekEpoch := float64(weekStart.Unix())
	monthEpoch := float64(monthStart.Unix())
	fiveMinEpoch := float64(now.Add(-5 * time.Minute).Unix())

	var fiveHourEvs, todayEvs, weekEvs, monthEvs []AGSafetyAuditEvent
	var lastS3At, lastCloudAt, earliest *time.Time
	var lastS3Chars, recent5mS3, recent5mS2 int

	for _, ev := range events {
		if ev.T > nowEpoch {
			continue
		}
		d := ev.Timestamp()
		if earliest == nil || d.Before(*earliest) {
			cp := d
			earliest = &cp
		}
		if ev.T >= fiveHourEpoch {
			fiveHourEvs = append(fiveHourEvs, ev)
		}
		if ev.T >= todayEpoch {
			todayEvs = append(todayEvs, ev)
		}
		if ev.T >= weekEpoch {
			weekEvs = append(weekEvs, ev)
		}
		if ev.T >= monthEpoch {
			monthEvs = append(monthEvs, ev)
		}
		if ev.S == AGAuditStage2 || ev.S == AGAuditStage3 {
			if lastCloudAt == nil || d.After(*lastCloudAt) {
				cp := d
				lastCloudAt = &cp
			}
		}
		if ev.S == AGAuditStage3 {
			if lastS3At == nil || d.After(*lastS3At) {
				cp := d
				lastS3At = &cp
				lastS3Chars = ev.InChars
			}
			if ev.T >= fiveMinEpoch {
				recent5mS3++
			}
		} else if ev.S == AGAuditStage2 && ev.T >= fiveMinEpoch {
			recent5mS2++
		}
	}

	return AGSafetyAuditReport{
		FiveHour:            SummarizeAGSafetyAudit(fiveHourEvs),
		Today:               SummarizeAGSafetyAudit(todayEvs),
		Week:                SummarizeAGSafetyAudit(weekEvs),
		Month:               SummarizeAGSafetyAudit(monthEvs),
		AllTime:             SummarizeAGSafetyAudit(events),
		LastStage3At:        lastS3At,
		LastStage3Chars:     lastS3Chars,
		LastCloudAuditAt:    lastCloudAt,
		Recent5mStage3Calls: recent5mS3,
		Recent5mStage2Calls: recent5mS2,
		EarliestEventDate:   earliest,
		UpdatedAt:           now,
	}
}

func DeduplicateAGLegacyMillisecondEvents(events []AGSafetyAuditEvent) ([]AGSafetyAuditEvent, int) {
	uniqueByKey := make([]AGSafetyAuditEvent, 0, len(events))
	seen := make(map[string]bool, len(events))
	exactRemoved := 0
	for _, ev := range events {
		k := ev.dedupeKey()
		if !seen[k] {
			seen[k] = true
			uniqueByKey = append(uniqueByKey, ev)
		} else {
			exactRemoved++
		}
	}

	legacyBuckets := map[string][]int{}
	for idx, ev := range uniqueByKey {
		if ev.isLegacyMillisecondAligned() {
			ck := ev.legacyCoarseKey(ev.roundedEpochMillis())
			legacyBuckets[ck] = append(legacyBuckets[ck], idx)
		}
	}

	dropped := map[int]bool{}
	if len(legacyBuckets) > 0 {
		for _, ev := range uniqueByKey {
			if ev.isLegacyMillisecondAligned() {
				continue
			}
			baseMs := ev.roundedEpochMillis()
			for _, ms := range []int64{baseMs, baseMs - 1, baseMs + 1} {
				ck := ev.legacyCoarseKey(ms)
				if list := legacyBuckets[ck]; len(list) > 0 {
					idx := list[0]
					if len(list) == 1 {
						delete(legacyBuckets, ck)
					} else {
						legacyBuckets[ck] = list[1:]
					}
					dropped[idx] = true
					break
				}
			}
		}
	}

	kept := make([]AGSafetyAuditEvent, 0, len(uniqueByKey)-len(dropped))
	for idx, ev := range uniqueByKey {
		if !dropped[idx] {
			kept = append(kept, ev)
		}
	}

	merged := make([]AGSafetyAuditEvent, 0, len(kept))
	byVariant := make(map[string]int, len(kept))
	variantRemoved := 0
	for _, ev := range kept {
		vk := ev.variantKey()
		if existingIdx, ok := byVariant[vk]; ok {
			if shouldPreferAuditVariant(ev, merged[existingIdx]) {
				merged[existingIdx] = ev
			}
			variantRemoved++
		} else {
			byVariant[vk] = len(merged)
			merged = append(merged, ev)
		}
	}

	totalRemoved := exactRemoved + len(dropped) + variantRemoved
	if totalRemoved > exactRemoved {
		sort.Slice(merged, func(i, j int) bool {
			return merged[i].T < merged[j].T
		})
	}
	return merged, totalRemoved
}

func auditVariantScore(ev AGSafetyAuditEvent) int {
	score := 0
	if ev.FK != "" {
		score += 4
	}
	if ev.Fallback {
		score += 2
	}
	if ev.Trig && !ev.RateLimited {
		score++
	}
	return score
}

func shouldPreferAuditVariant(candidate, existing AGSafetyAuditEvent) bool {
	return auditVariantScore(candidate) > auditVariantScore(existing)
}

type agAuditFileCursor struct {
	byteOffset            int64
	modTime               time.Time
	headFingerprint       uint64
	headFingerprintLength int
	pendingTailBytes      []byte
	parseState            *AGSafetyAuditParseState
}

type agAuditLedgerFile struct {
	Version   int                  `json:"version"`
	UpdatedAt time.Time            `json:"updatedAt"`
	DedupeRev int                  `json:"dedupeRev,omitempty"`
	Events    []AGSafetyAuditEvent `json:"events"`
}

// AGSafetyAuditMonitor incrementally tails Antigravity Desktop and CLI/ACP logs strictly read-only
// and persists deduplicated numeric telemetry for 60 days.
type AGSafetyAuditMonitor struct {
	desktopLogPath string
	cliLogDir      string
	ledgerPath     string

	mu                    sync.Mutex
	cursors               map[string]agAuditFileCursor
	events                []AGSafetyAuditEvent
	seenKeys              map[string]bool
	loadedLedger          bool
	readOnlyFutureVersion bool
	hasUnflushedChanges   bool
	lastFlushAt           time.Time
	lastCLIScanAt         time.Time
}

func NewAGSafetyAuditMonitor(desktopLogPath, cliLogDir, ledgerPath string) *AGSafetyAuditMonitor {
	return &AGSafetyAuditMonitor{
		desktopLogPath: desktopLogPath,
		cliLogDir:      cliLogDir,
		ledgerPath:     ledgerPath,
		cursors:        map[string]agAuditFileCursor{},
		seenKeys:       map[string]bool{},
	}
}

func (m *AGSafetyAuditMonitor) TrackedCursorCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.cursors)
}

func (m *AGSafetyAuditMonitor) Refresh(now time.Time, fiveHourReset, weeklyReset *time.Time, billingDay int, includeCLIDir, forceFlush bool) AGSafetyAuditReport {
	m.mu.Lock()
	defer m.mu.Unlock()

	canPersist := m.loadLedgerIfNeededLocked(now)
	var parsedEvents []AGSafetyAuditEvent

	parsedEvents = append(parsedEvents, m.scanLogFileLocked(m.desktopLogPath, AGAuditDesktop)...)
	if includeCLIDir || m.lastCLIScanAt.IsZero() || now.Sub(m.lastCLIScanAt) >= 20*time.Second {
		m.lastCLIScanAt = now
		parsedEvents = append(parsedEvents, m.scanCLILogDirLocked(now)...)
	}

	changedAny := false
	if len(parsedEvents) > 0 {
		legacyBuckets := map[string][]int{}
		variantIndex := make(map[string]int, len(m.events))
		for idx, existing := range m.events {
			variantIndex[existing.variantKey()] = idx
			if existing.isLegacyMillisecondAligned() {
				ck := existing.legacyCoarseKey(existing.roundedEpochMillis())
				legacyBuckets[ck] = append(legacyBuckets[ck], idx)
			}
		}

		for _, ev := range parsedEvents {
			k := ev.dedupeKey()
			if !m.seenKeys[k] {
				vk := ev.variantKey()
				if existingIdx, ok := variantIndex[vk]; ok {
					oldKey := m.events[existingIdx].dedupeKey()
					delete(m.seenKeys, oldKey)
					m.events[existingIdx] = ev
					m.seenKeys[k] = true
					changedAny = true
					continue
				}
				matchedLegacy := -1
				if !ev.isLegacyMillisecondAligned() {
					baseMs := ev.roundedEpochMillis()
					for _, ms := range []int64{baseMs, baseMs - 1, baseMs + 1} {
						ck := ev.legacyCoarseKey(ms)
						if list := legacyBuckets[ck]; len(list) > 0 {
							matchedLegacy = list[0]
							if len(list) == 1 {
								delete(legacyBuckets, ck)
							} else {
								legacyBuckets[ck] = list[1:]
							}
							break
						}
					}
				}
				if matchedLegacy >= 0 {
					oldEv := m.events[matchedLegacy]
					delete(m.seenKeys, oldEv.dedupeKey())
					delete(variantIndex, oldEv.variantKey())
					m.events[matchedLegacy] = ev
					m.seenKeys[k] = true
					variantIndex[vk] = matchedLegacy
					changedAny = true
				} else {
					m.seenKeys[k] = true
					m.events = append(m.events, ev)
					newIdx := len(m.events) - 1
					variantIndex[vk] = newIdx
					if ev.isLegacyMillisecondAligned() {
						ck := ev.legacyCoarseKey(ev.roundedEpochMillis())
						legacyBuckets[ck] = append(legacyBuckets[ck], newIdx)
					}
					changedAny = true
				}
			} else if ev.FK != "" {
				if existingIdx, ok := variantIndex[ev.variantKey()]; ok && m.events[existingIdx].FK == "" {
					m.events[existingIdx] = ev
					changedAny = true
				}
			}
		}
	}

	if changedAny {
		m.pruneOldEventsLocked(now)
		m.hasUnflushedChanges = true
	}

	if canPersist && !m.readOnlyFutureVersion && m.hasUnflushedChanges {
		if forceFlush || m.lastFlushAt.IsZero() || now.Sub(m.lastFlushAt) >= 3*time.Second {
			m.saveLedgerLocked(now)
		}
	}

	return AggregateAGSafetyAudit(m.events, now, fiveHourReset, weeklyReset, billingDay)
}

func (m *AGSafetyAuditMonitor) Flush(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.loadedLedger || m.readOnlyFutureVersion || !m.hasUnflushedChanges {
		return
	}
	m.saveLedgerLocked(now)
}

func (m *AGSafetyAuditMonitor) scanCLILogDirLocked(now time.Time) []AGSafetyAuditEvent {
	if strings.TrimSpace(m.cliLogDir) == "" {
		return nil
	}
	entries, err := os.ReadDir(m.cliLogDir)
	if err != nil {
		if _, statErr := os.Stat(m.cliLogDir); errors.Is(statErr, os.ErrNotExist) {
			for p := range m.cursors {
				if p != m.desktopLogPath {
					delete(m.cursors, p)
				}
			}
		}
		return nil
	}
	cutoff := now.Add(-agAuditCLIScanWindowDays * 24 * time.Hour)
	activePaths := map[string]bool{}
	var collected []AGSafetyAuditEvent
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".log") || (!strings.HasPrefix(name, "cli-") && !strings.HasPrefix(name, "acp-server-")) {
			continue
		}
		info, err := ent.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if info.ModTime().Before(cutoff) {
			continue
		}
		fullPath := filepath.Join(m.cliLogDir, name)
		activePaths[fullPath] = true
		collected = append(collected, m.scanLogFileLocked(fullPath, AGAuditCLI)...)
	}
	for p := range m.cursors {
		if p != m.desktopLogPath && !activePaths[p] {
			delete(m.cursors, p)
		}
	}
	return collected
}

func (m *AGSafetyAuditMonitor) scanLogFileLocked(path string, source AGSafetyAuditSource) []AGSafetyAuditEvent {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	fileSize := info.Size()
	modTime := info.ModTime()

	cursor, hasCursor := m.cursors[path]
	if hasCursor && cursor.byteOffset == fileSize && cursor.modTime.Equal(modTime) {
		return nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var headBuf [agAuditHeadFingerprintCap]byte
	headN, _ := io.ReadFull(f, headBuf[:])
	if errors.Is(err, io.EOF) {
		headN = 0
	}
	headData := headBuf[:headN]

	headMismatch := false
	if hasCursor && cursor.byteOffset > 0 && cursor.headFingerprintLength > 0 {
		compareLen := min(cursor.headFingerprintLength, agAuditHeadFingerprintCap)
		if len(headData) < compareLen {
			headMismatch = true
		} else {
			headMismatch = fnv1a64(headData[:compareLen]) != cursor.headFingerprint
		}
	}
	upgradedHash := fnv1a64(headData)
	upgradedLen := len(headData)

	if !hasCursor || fileSize < cursor.byteOffset || headMismatch {
		cursor = agAuditFileCursor{
			byteOffset:            0,
			modTime:               modTime,
			headFingerprint:       upgradedHash,
			headFingerprintLength: upgradedLen,
			parseState:            NewAGSafetyAuditParseState(),
		}
	}

	if fileSize <= cursor.byteOffset {
		cursor.modTime = modTime
		cursor.headFingerprint = upgradedHash
		cursor.headFingerprintLength = upgradedLen
		m.cursors[path] = cursor
		return nil
	}

	if _, err := f.Seek(cursor.byteOffset, io.SeekStart); err != nil {
		return nil
	}

	const chunkSize = 1_048_576
	buf := make([]byte, chunkSize)
	offset := cursor.byteOffset
	parseState := cursor.parseState
	pendingTail := cursor.pendingTailBytes
	var collected []AGSafetyAuditEvent

	for offset < fileSize {
		toRead := chunkSize
		if rem := fileSize - offset; rem < int64(toRead) {
			toRead = int(rem)
		}
		n, readErr := io.ReadFull(f, buf[:toRead])
		if n > 0 {
			offset += int64(n)
			var working []byte
			if len(pendingTail) == 0 {
				working = buf[:n]
			} else {
				working = make([]byte, len(pendingTail)+n)
				copy(working, pendingTail)
				copy(working[len(pendingTail):], buf[:n])
			}

			// Split strictly at the last newline byte (0x0A) so 1MB boundaries never slice UTF-8 code points.
			if lastNL := bytes.LastIndexByte(working, '\n'); lastNL >= 0 {
				completeSlice := working[:lastNL+1]
				if lastNL+1 < len(working) && len(working)-(lastNL+1) <= agAuditMaxPendingTailBytes {
					pendingTail = append([]byte(nil), working[lastNL+1:]...)
				} else {
					pendingTail = nil
				}
				collected = append(collected, ParseAGSafetyAuditChunk(completeSlice, source, modTime, parseState)...)
			} else if len(working) <= agAuditMaxPendingTailBytes {
				pendingTail = append([]byte(nil), working...)
			} else {
				pendingTail = nil
			}
		}
		if readErr != nil {
			break
		}
	}

	cursor.byteOffset = offset
	cursor.modTime = modTime
	cursor.headFingerprint = upgradedHash
	cursor.headFingerprintLength = upgradedLen
	cursor.pendingTailBytes = pendingTail
	cursor.parseState = parseState
	m.cursors[path] = cursor
	return collected
}

func fnv1a64(data []byte) uint64 {
	var h uint64 = 14695981039346656037
	for _, b := range data {
		h ^= uint64(b)
		h *= 1099511628211
	}
	return h
}

func (m *AGSafetyAuditMonitor) pruneOldEventsLocked(now time.Time) {
	cutoff := float64(now.Unix()) - agAuditRetentionDays*86400.0
	hasOld := false
	for _, ev := range m.events {
		if ev.T < cutoff {
			hasOld = true
			break
		}
	}
	if !hasOld {
		return
	}
	kept := make([]AGSafetyAuditEvent, 0, len(m.events))
	seen := make(map[string]bool, len(m.events))
	for _, ev := range m.events {
		if ev.T >= cutoff {
			kept = append(kept, ev)
			seen[ev.dedupeKey()] = true
		}
	}
	m.events = kept
	m.seenKeys = seen
}

func (m *AGSafetyAuditMonitor) loadLedgerIfNeededLocked(now time.Time) bool {
	if m.loadedLedger {
		return !m.readOnlyFutureVersion
	}
	if strings.TrimSpace(m.ledgerPath) == "" {
		m.loadedLedger = true
		return false
	}

	info, err := os.Lstat(m.ledgerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			m.loadedLedger = true
			return true
		}
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false
	}

	data, err := os.ReadFile(m.ledgerPath)
	if err != nil {
		return false
	}

	var decoded agAuditLedgerFile
	if err := json.Unmarshal(data, &decoded); err == nil && decoded.Version > 0 {
		if decoded.Version == 1 {
			deduped, removed := DeduplicateAGLegacyMillisecondEvents(decoded.Events)
			m.events = deduped
			m.seenKeys = make(map[string]bool, len(deduped))
			for _, ev := range deduped {
				m.seenKeys[ev.dedupeKey()] = true
			}
			if removed > 0 || decoded.DedupeRev < 2 {
				m.hasUnflushedChanges = true
			}
			m.loadedLedger = true
			return true
		}
		if decoded.Version > 1 {
			m.readOnlyFutureVersion = true
			m.loadedLedger = true
			return false
		}
	} else {
		var probe versionProbe
		if err := json.Unmarshal(data, &probe); err == nil && probe.Version > 1 {
			m.readOnlyFutureVersion = true
			m.loadedLedger = true
			return false
		}
	}

	backup := fmt.Sprintf("%s.corrupt-%d.bak", m.ledgerPath, now.Unix())
	_ = os.Rename(m.ledgerPath, backup)
	m.loadedLedger = true
	return true
}

func (m *AGSafetyAuditMonitor) saveLedgerLocked(now time.Time) {
	if strings.TrimSpace(m.ledgerPath) == "" {
		return
	}
	payload := agAuditLedgerFile{
		Version:   1,
		UpdatedAt: now.UTC(),
		DedupeRev: 2,
		Events:    m.events,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if err := writeAtomicCoreFile(m.ledgerPath, data, 0o600); err == nil {
		m.lastFlushAt = now
		m.hasUnflushedChanges = false
	}
}
