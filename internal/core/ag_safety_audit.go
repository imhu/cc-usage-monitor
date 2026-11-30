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
	agAuditCharsPerToken              = 3.8
	agAuditDefaultStage2InPerMillion  = 0.25
	agAuditDefaultStage2OutPerMillion = 1.50
	agAuditDefaultStage3InPerMillion  = 1.50
	agAuditDefaultStage3OutPerMillion = 7.50
	agAuditRetentionDays              = 60.0
	agAuditCLIScanWindowDays          = 14
)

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
}

func newAGSafetyAuditEvent(ev AGSafetyAuditEvent) AGSafetyAuditEvent {
	ev.T = math.Round(ev.T*1000.0) / 1000.0
	if ev.InChars < 0 {
		ev.InChars = 0
	}
	if ev.OutChars < 0 {
		ev.OutChars = 0
	}
	if ev.DurMs < 0 {
		ev.DurMs = 0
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

func (e AGSafetyAuditEvent) dedupeKey() string {
	ms := int64(math.Round(e.T * 1000.0))
	trigInt, fbInt, rlInt := 0, 0, 0
	if e.Trig {
		trigInt = 1
	}
	if e.Fallback {
		fbInt = 1
	}
	if e.RateLimited {
		rlInt = 1
	}
	return fmt.Sprintf("%s|%s|%d|%d|%d|%d|%d|%d|%d",
		e.Src, e.S, ms, e.InChars, e.OutChars, e.DurMs, trigInt, fbInt, rlInt)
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
	Stage2InputChars          int
	Stage2OutputChars         int
	Stage2DurationSeconds     float64
	Stage3Calls               int
	Stage3Triggered           int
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

func (w AGSafetyAuditWindowSummary) Stage3FalsePositiveRate() float64 {
	if w.Stage3Calls <= 0 {
		return 0
	}
	return float64(w.Stage3FalsePositives) / float64(w.Stage3Calls)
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
	startedAt   float64
}

type AGSafetyAuditParseState struct {
	pendingStage2ByTID     map[string]agAuditPendingCall
	pendingStage3ByTID     map[string]agAuditPendingCall
	recentParentFallbackAt float64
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
		[]byte("RESOURCE_EXHAUSTED"),
		[]byte("status 429"),
		[]byte("HTTP 429"),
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
	refYear := refDate.Year()
	refMonth := int(refDate.Month())

	for _, line := range lines {
		if line == "" {
			continue
		}
		isMonitorLine := strings.Contains(line, "agy_tool_safety") ||
			strings.Contains(line, "sir_flash_lite") ||
			strings.Contains(line, "severe_internal_risks_agy") ||
			strings.Contains(line, "llm_monitor.go")
		isRateLimitLine := strings.Contains(line, "RESOURCE_EXHAUSTED") ||
			strings.Contains(line, "status 429") ||
			strings.Contains(line, "HTTP 429") ||
			strings.Contains(line, "code=429") ||
			strings.Contains(line, "code: 429") ||
			strings.Contains(line, "Too Many Requests")

		if !isMonitorLine && !isRateLimitLine {
			continue
		}

		ts, tid, body, ok := parseAGGlogHeader(line, refYear, refMonth, loc)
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

		// 2) Parent failure forced fallback into Stage 3
		if strings.Contains(body, "parent sir_flash_lite failed") {
			state.recentParentFallbackAt = ts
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
				}
			case isRateLimitLine:
				p.rateLimited = true
			}
			state.pendingStage2ByTID[tid] = p
			continue
		}

		if strings.Contains(body, "Monitor sir_flash_lite FINISHED:") {
			trig := strings.Contains(body, "triggered=true")
			durMs := parseAGGoDurationMs(body)
			p, hasP := popAGPendingCall(state.pendingStage2ByTID, tid, ts)
			model := "MODEL_TIER_FLASH_LITE"
			inChars, outChars := 0, 0
			rl := isRateLimitLine
			if hasP {
				inChars = p.inputChars
				outChars = p.outputChars
				if p.model != "" {
					model = p.model
				}
				if p.rateLimited {
					rl = true
				}
			}
			events = append(events, newAGSafetyAuditEvent(AGSafetyAuditEvent{
				T:           ts,
				S:           AGAuditStage2,
				Src:         source,
				Trig:        trig,
				InChars:     inChars,
				OutChars:    outChars,
				DurMs:       durMs,
				Model:       model,
				RateLimited: rl,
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
				}
			case isRateLimitLine:
				p.rateLimited = true
			}
			state.pendingStage3ByTID[tid] = p
			continue
		}

		if strings.Contains(body, "Monitor severe_internal_risks_agy FINISHED:") {
			trig := strings.Contains(body, "triggered=true")
			durMs := parseAGGoDurationMs(body)
			p, hasP := popAGPendingCall(state.pendingStage3ByTID, tid, ts)
			isFallback := state.recentParentFallbackAt > 0 && math.Abs(ts-state.recentParentFallbackAt) <= 30.0
			if isFallback {
				state.recentParentFallbackAt = 0
			}
			model := "gemini-4-hydrogen-sonar"
			inChars, outChars := 0, 0
			rl := isRateLimitLine
			if hasP {
				inChars = p.inputChars
				outChars = p.outputChars
				if p.model != "" {
					model = p.model
				}
				if p.rateLimited {
					rl = true
				}
			}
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
				RateLimited: rl,
			}))
			continue
		}

		// 5) Standalone HTTP 429 / RESOURCE_EXHAUSTED
		if isRateLimitLine {
			if p2, ok := state.pendingStage2ByTID[tid]; ok {
				p2.rateLimited = true
				state.pendingStage2ByTID[tid] = p2
			} else if p3, ok := state.pendingStage3ByTID[tid]; ok {
				p3.rateLimited = true
				state.pendingStage3ByTID[tid] = p3
			} else if isMonitorLine {
				st := AGAuditStage2
				if strings.Contains(body, "severe_internal_risks_agy") {
					st = AGAuditStage3
				}
				events = append(events, newAGSafetyAuditEvent(AGSafetyAuditEvent{
					T:           ts,
					S:           st,
					Src:         source,
					RateLimited: true,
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
	}

	return events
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

func parseAGGlogHeader(line string, refYear, refMonth int, loc *time.Location) (ts float64, tid, body string, ok bool) {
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
		if fv, err := strconv.ParseFloat("0."+secParts[1], 64); err == nil {
			frac = fv
		}
	}

	year := refYear
	if month > refMonth+1 {
		year--
	} else if refMonth == 12 && month == 1 {
		year++
	}
	base := time.Date(year, time.Month(month), day, hour, minute, second, 0, loc)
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
		ms := int(math.Round(float64(d) / float64(time.Millisecond)))
		if ms < 0 {
			return 0
		}
		return ms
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
	return int(math.Round(float64(chars) / agAuditCharsPerToken))
}

func EstimateAGAuditEventCostUSD(ev AGSafetyAuditEvent) float64 {
	if ev.S != AGAuditStage2 && ev.S != AGAuditStage3 {
		return 0
	}
	inTok := int64(EstimateAGAuditTokens(ev.InChars))
	outTok := int64(EstimateAGAuditTokens(ev.OutChars))
	if inTok <= 0 && outTok <= 0 {
		return 0
	}
	if ev.Model != "" {
		if p := AGPriceForAt(ev.Model, ev.Timestamp()); p != nil {
			return p.CostUSD(inTok, 0, outTok)
		}
	}
	if ev.S == AGAuditStage2 {
		return (float64(inTok)*agAuditDefaultStage2InPerMillion + float64(outTok)*agAuditDefaultStage2OutPerMillion) / 1_000_000.0
	}
	return (float64(inTok)*agAuditDefaultStage3InPerMillion + float64(outTok)*agAuditDefaultStage3OutPerMillion) / 1_000_000.0
}

func SummarizeAGSafetyAudit(events []AGSafetyAuditEvent) AGSafetyAuditWindowSummary {
	if len(events) == 0 {
		return AGSafetyAuditWindowSummary{}
	}
	var out AGSafetyAuditWindowSummary
	var s2DurMs, s3DurMs int
	reasonCounts := map[string]int{}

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
			out.Stage2InputChars += ev.InChars
			out.Stage2OutputChars += ev.OutChars
			s2DurMs += ev.DurMs
			out.EstStage2InputTokens += EstimateAGAuditTokens(ev.InChars)
			out.EstOutputTokens += EstimateAGAuditTokens(ev.OutChars)
			out.EstimatedCostUSD += EstimateAGAuditEventCostUSD(ev)
		case AGAuditStage3:
			out.Stage3Calls++
			if ev.Trig {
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
			out.EstStage3InputTokens += EstimateAGAuditTokens(ev.InChars)
			out.EstOutputTokens += EstimateAGAuditTokens(ev.OutChars)
			out.EstimatedCostUSD += EstimateAGAuditEventCostUSD(ev)
		}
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

type agAuditFileCursor struct {
	byteOffset      int64
	modTime         time.Time
	headFingerprint uint64
	parseState      *AGSafetyAuditParseState
}

type agAuditLedgerFile struct {
	Version   int                  `json:"version"`
	UpdatedAt time.Time            `json:"updatedAt"`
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

func (m *AGSafetyAuditMonitor) Refresh(now time.Time, fiveHourReset, weeklyReset *time.Time, billingDay int, includeCLIDir, forceFlush bool) AGSafetyAuditReport {
	m.mu.Lock()
	defer m.mu.Unlock()

	canPersist := m.loadLedgerIfNeededLocked(now)
	addedAny := false

	if m.scanLogFileLocked(m.desktopLogPath, AGAuditDesktop) {
		addedAny = true
	}
	if includeCLIDir || m.lastCLIScanAt.IsZero() || now.Sub(m.lastCLIScanAt) >= 20*time.Second {
		m.lastCLIScanAt = now
		if m.scanCLILogDirLocked(now) {
			addedAny = true
		}
	}

	if addedAny {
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

func (m *AGSafetyAuditMonitor) scanCLILogDirLocked(now time.Time) bool {
	if strings.TrimSpace(m.cliLogDir) == "" {
		return false
	}
	entries, err := os.ReadDir(m.cliLogDir)
	if err != nil {
		return false
	}
	cutoff := now.Add(-agAuditCLIScanWindowDays * 24 * time.Hour)
	added := false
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
		if m.scanLogFileLocked(filepath.Join(m.cliLogDir, name), AGAuditCLI) {
			added = true
		}
	}
	return added
}

func (m *AGSafetyAuditMonitor) scanLogFileLocked(path string, source AGSafetyAuditSource) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	fileSize := info.Size()
	modTime := info.ModTime()

	cursor, ok := m.cursors[path]
	if ok && cursor.byteOffset == fileSize && cursor.modTime.Equal(modTime) {
		return false
	}

	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	headFP := readAGHeadFingerprint(f)
	if !ok || fileSize < cursor.byteOffset || (cursor.byteOffset > 0 && cursor.headFingerprint != headFP) {
		cursor = agAuditFileCursor{
			byteOffset:      0,
			modTime:         modTime,
			headFingerprint: headFP,
			parseState:      NewAGSafetyAuditParseState(),
		}
	}

	if fileSize <= cursor.byteOffset {
		cursor.modTime = modTime
		cursor.headFingerprint = headFP
		m.cursors[path] = cursor
		return false
	}

	if _, err := f.Seek(cursor.byteOffset, io.SeekStart); err != nil {
		return false
	}

	const chunkSize = 1_048_576
	buf := make([]byte, chunkSize)
	offset := cursor.byteOffset
	parseState := cursor.parseState
	added := false

	for offset < fileSize {
		toRead := chunkSize
		if rem := fileSize - offset; rem < int64(toRead) {
			toRead = int(rem)
		}
		n, err := io.ReadFull(f, buf[:toRead])
		if n > 0 {
			offset += int64(n)
			parsed := ParseAGSafetyAuditChunk(buf[:n], source, modTime, parseState)
			for _, ev := range parsed {
				k := ev.dedupeKey()
				if !m.seenKeys[k] {
					m.seenKeys[k] = true
					m.events = append(m.events, ev)
					added = true
				}
			}
		}
		if err != nil {
			break
		}
	}

	cursor.byteOffset = offset
	cursor.modTime = modTime
	cursor.headFingerprint = headFP
	cursor.parseState = parseState
	m.cursors[path] = cursor
	return added
}

func readAGHeadFingerprint(f *os.File) uint64 {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0
	}
	var head [256]byte
	n, _ := f.Read(head[:])
	if n == 0 {
		return 0
	}
	var h uint64 = 14695981039346656037
	for _, b := range head[:n] {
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
			m.events = decoded.Events
			m.seenKeys = make(map[string]bool, len(decoded.Events))
			for _, ev := range decoded.Events {
				m.seenKeys[ev.dedupeKey()] = true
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
