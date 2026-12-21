package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ParseAGISO8601 parses RFC3339/ISO8601 strings (with or without fractional seconds).
func ParseAGISO8601(s string) (time.Time, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return time.Time{}, false
	}
	if ts, ok := ParseTimestamp(trimmed); ok {
		sec, frac := math.Modf(ts)
		ns := int64(math.Round(frac * 1e9))
		if ns >= 1e9 {
			sec += 1
			ns -= 1e9
		}
		return time.Unix(int64(sec), ns).UTC(), true
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

type rawAGToolCallRef struct {
	Name string
}

func (r *rawAGToolCallRef) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		r.Name = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			r.Name = strings.TrimSpace(s)
		}
		return nil
	}
	var obj struct {
		Name     string `json:"name"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		if n := strings.TrimSpace(obj.Name); n != "" {
			r.Name = n
		} else if obj.Function != nil {
			r.Name = strings.TrimSpace(obj.Function.Name)
		}
	}
	return nil
}

type rawAGTranscriptLine struct {
	StepIndex       *int               `json:"step_index"`
	Source          string             `json:"source"`
	Type            string             `json:"type"`
	Status          string             `json:"status"`
	CreatedAt       string             `json:"created_at"`
	Model           string             `json:"model"`
	InputTokens     *int64             `json:"input_tokens"`
	CacheReadTokens *int64             `json:"cache_read_tokens"`
	OutputTokens    *int64             `json:"output_tokens"`
	ToolCalls       []rawAGToolCallRef `json:"tool_calls"`
}

type agPlanDirective uint8

const (
	agPlanDirEnter agPlanDirective = iota + 1
	agPlanDirExit
)

type agPendingSwitchState struct {
	UserInput     bool
	EnterPlanMode bool
	ExitPlanMode  bool
}

func (p *agPendingSwitchState) apply(dirs []agPlanDirective) {
	for _, d := range dirs {
		switch d {
		case agPlanDirEnter:
			p.EnterPlanMode = true
		case agPlanDirExit:
			p.ExitPlanMode = true
			p.EnterPlanMode = false
		}
	}
}

type agTranscriptEvent struct {
	Timestamp   time.Time
	Type        string
	Status      string
	HasToolCall bool
	WaitingUser bool
}

type agParsedLine struct {
	Rec             AGTranscriptRecord
	HasRec          bool
	Ev              agTranscriptEvent
	HasEv           bool
	ToolEvents      []AGToolCallEvent
	IsUserInput     bool
	AccountingOnly  bool
	PlanDirectives  []agPlanDirective
	HasEnterPlan    bool
	HasExitPlan     bool
}

func ParseAGTranscriptLine(line []byte, conversationID, fallbackModel string) (AGTranscriptRecord, bool) {
	p := parseAGTranscriptLineDetailed(line, conversationID, fallbackModel)
	return p.Rec, p.HasRec
}

func parseAGTranscriptLineDetailed(line []byte, conversationID, fallbackModel string) agParsedLine {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return agParsedLine{}
	}
	var raw rawAGTranscriptLine
	if err := json.Unmarshal(line, &raw); err != nil {
		return agParsedLine{}
	}

	typUpper := strings.ToUpper(strings.TrimSpace(raw.Type))
	srcUpper := strings.ToUpper(strings.TrimSpace(raw.Source))
	isUserInput := typUpper == "USER_INPUT" || srcUpper == "USER_EXPLICIT"
	accountingOnly := typUpper == "CHECKPOINT" || typUpper == "SYSTEM_MESSAGE" || typUpper == "ERROR_MESSAGE" || srcUpper == "SYSTEM"

	var toolNames []string
	var planDirs []agPlanDirective
	var hasEnter, hasExit bool
	for _, tc := range raw.ToolCalls {
		name := strings.TrimSpace(tc.Name)
		if name == "" {
			continue
		}
		toolNames = append(toolNames, name)
		switch strings.ToLower(name) {
		case "enter_plan_mode":
			hasEnter = true
			planDirs = append(planDirs, agPlanDirEnter)
		case "exit_plan_mode":
			hasExit = true
			planDirs = append(planDirs, agPlanDirExit)
		}
	}

	out := agParsedLine{
		IsUserInput:    isUserInput,
		AccountingOnly: accountingOnly,
		PlanDirectives: planDirs,
		HasEnterPlan:   hasEnter,
		HasExitPlan:    hasExit,
	}

	ts, ok := ParseAGISO8601(raw.CreatedAt)
	if ok && len(toolNames) > 0 {
		evs := make([]AGToolCallEvent, len(toolNames))
		for i, nm := range toolNames {
			evs[i] = AGToolCallEvent{Timestamp: ts, Name: nm}
		}
		out.ToolEvents = evs
	}

	if raw.Type != "" || raw.Status != "" || ok {
		waitingUser := false
		if len(toolNames) > 0 {
			waitingUser = true
			for _, nm := range toolNames {
				if !strings.EqualFold(nm, "ask_question") {
					waitingUser = false
					break
				}
			}
		}
		out.Ev = agTranscriptEvent{
			Timestamp:   ts,
			Type:        raw.Type,
			Status:      raw.Status,
			HasToolCall: len(toolNames) > 0,
			WaitingUser: waitingUser,
		}
		out.HasEv = true
	}

	if raw.InputTokens == nil && raw.OutputTokens == nil && raw.CacheReadTokens == nil {
		return out
	}
	if !ok {
		return out
	}
	resolved := resolveAGModelName(raw.Model, fallbackModel)

	var inTok, cacheTok, outTok int64
	if raw.InputTokens != nil && *raw.InputTokens > 0 {
		inTok = *raw.InputTokens
	}
	if raw.CacheReadTokens != nil && *raw.CacheReadTokens > 0 {
		cacheTok = *raw.CacheReadTokens
	}
	if raw.OutputTokens != nil && *raw.OutputTokens > 0 {
		outTok = *raw.OutputTokens
	}

	var stepIdx int
	var hasStep bool
	if raw.StepIndex != nil && *raw.StepIndex >= 0 {
		stepIdx = *raw.StepIndex
		hasStep = true
	}

	out.Rec = AGTranscriptRecord{
		Timestamp:       ts,
		Model:           resolved,
		InputTokens:     inTok,
		CacheReadTokens: cacheTok,
		OutputTokens:    outTok,
		ConversationID:  conversationID,
		StepIndex:       stepIdx,
		HasStepIndex:    hasStep,
	}
	out.HasRec = true
	return out
}

func resolveAGModelName(explicit, fallback string) string {
	ex := strings.TrimSpace(explicit)
	if ex != "" && !strings.EqualFold(ex, "unknown") {
		return ex
	}
	fb := strings.TrimSpace(fallback)
	if fb != "" && !strings.EqualFold(fb, "unknown") {
		return fb
	}
	return "unknown"
}

func ParseAGTranscriptBytes(data []byte, conversationID string, lastKnownModel *string) []AGTranscriptRecord {
	var pending agPendingSwitchState
	res := parseAGTranscriptBytesDetailed(data, conversationID, lastKnownModel, &pending)
	return res.Records
}

type agParsedBytesDelta struct {
	Records       []AGTranscriptRecord
	NominalModels []string
	TurnSignals   []AGTurnSwitchSignal
	ToolEvents    []AGToolCallEvent
	LastEvent     *agTranscriptEvent
}

func parseAGTranscriptBytesDetailed(data []byte, conversationID string, lastKnownModel *string, pending *agPendingSwitchState) agParsedBytesDelta {
	var out agParsedBytesDelta
	var known, firstKnown string
	if lastKnownModel != nil {
		known = *lastKnownModel
	}
	hasLeadingUnknown := false
	if pending == nil {
		pending = &agPendingSwitchState{}
	}

	start := 0
	for start < len(data) {
		idx := bytes.IndexByte(data[start:], '\n')
		var slice []byte
		if idx < 0 {
			slice = data[start:]
			start = len(data)
		} else {
			slice = data[start : start+idx]
			start += idx + 1
		}
		p := parseAGTranscriptLineDetailed(slice, conversationID, known)
		if p.HasEv {
			evCopy := p.Ev
			out.LastEvent = &evCopy
		}
		if len(p.ToolEvents) > 0 {
			out.ToolEvents = append(out.ToolEvents, p.ToolEvents...)
		}
		if p.IsUserInput {
			pending.UserInput = true
		}
		if p.HasRec {
			if !strings.EqualFold(p.Rec.Model, "unknown") {
				if firstKnown == "" {
					firstKnown = p.Rec.Model
				}
				known = p.Rec.Model
			} else {
				hasLeadingUnknown = true
			}
			sig := AGTurnSwitchSignal{
				PrecededByUserInput:     pending.UserInput,
				HasEnterPlanMode:        p.HasEnterPlan,
				HasExitPlanMode:         p.HasExitPlan,
				PrecededByEnterPlanMode: pending.EnterPlanMode,
				PrecededByExitPlanMode:  pending.ExitPlanMode,
			}
			out.Records = append(out.Records, p.Rec)
			out.NominalModels = append(out.NominalModels, p.Rec.Model)
			out.TurnSignals = append(out.TurnSignals, sig)
			if p.AccountingOnly {
				pending.apply(p.PlanDirectives)
			} else {
				*pending = agPendingSwitchState{}
			}
		} else {
			pending.apply(p.PlanDirectives)
		}
	}

	if hasLeadingUnknown && firstKnown != "" {
		for i := range out.Records {
			if strings.EqualFold(out.Records[i].Model, "unknown") {
				out.Records[i].Model = firstKnown
				out.NominalModels[i] = firstKnown
			}
		}
	}
	if lastKnownModel != nil {
		*lastKnownModel = known
	}
	return out
}

type agFileCursor struct {
	conversationID   string
	sourceID         string
	byteOffset       int64
	modTime          time.Time
	records          []AGTranscriptRecord
	nominalModels    []string
	turnSignals      []AGTurnSwitchSignal
	lastKnownModel   string
	pendingSignals   agPendingSwitchState
	lastEvent        *agTranscriptEvent
	recentToolEvents []AGToolCallEvent
	latestToolEvent  *AGToolCallEvent
	evidenceByKey    map[AGTurnEvidenceKey]AGTurnTelemetryEvidence
	lastEnrichedCnt  int
	lastEnrichedSig  string
	catalogGen       uint64
	derivedParentID  string
}

type agTimingCacheEntry struct {
	dbSize  int64
	dbMod   time.Time
	walSize int64
	walMod  time.Time
	timings map[int]AGStepTiming
}

type agGenMetadataCacheEntry struct {
	dbSignature         string
	rows                []AGConversationGenMetadataRow
	derivedParentID     string
	consecutiveFailures int
}

type AGTranscriptSourceKind string

const (
	AGSourceDesktop  AGTranscriptSourceKind = "desktop"
	AGSourceCLI      AGTranscriptSourceKind = "cli"
	AGSourceExternal AGTranscriptSourceKind = "external"
)

// AGTranscriptSource pairs one brain transcript root with its companion conversations DB folder.
type AGTranscriptSource struct {
	BrainDir                  string
	ConversationsDir          string
	SourceID                  string
	SourceKind                AGTranscriptSourceKind
	DisplayLabel              string
	IncludeInQuotaCalibration bool
}

// AGTranscriptIndex incrementally indexes desktop, CLI, and external brain/<id>/.system_generated/logs/transcript.jsonl.
type AGTranscriptIndex struct {
	mu               sync.Mutex
	sources          []AGTranscriptSource
	sourceGen        uint64
	ledger           *AGUsageLedger
	attribution      *AGSourceAttributionStore
	cursors          map[string]*agFileCursor
	timingCache      map[string]*agTimingCacheEntry
	genCache         map[string]*agGenMetadataCacheEntry
	evidenceRevision int
}

type AGTranscriptRefreshOutcome struct {
	Records                    []AGTranscriptRecord
	CalibrationEligibleRecords []AGTranscriptRecord
	ConversationCount          int
	SourceGeneration           uint64
	SourcesByConversationID    map[string]AGConversationSourceAttribution
}

func NewAGTranscriptIndex(brainDir string) *AGTranscriptIndex {
	var sources []AGTranscriptSource
	if strings.TrimSpace(brainDir) != "" {
		sources = []AGTranscriptSource{{
			BrainDir:         brainDir,
			ConversationsDir: filepath.Join(filepath.Dir(brainDir), "conversations"),
		}}
	}
	return NewAGTranscriptIndexWithSources(sources)
}

func NewAGTranscriptIndexWithSources(sources []AGTranscriptSource) *AGTranscriptIndex {
	return &AGTranscriptIndex{
		sources:     cloneAGTranscriptSources(sources),
		cursors:     map[string]*agFileCursor{},
		timingCache: map[string]*agTimingCacheEntry{},
		genCache:    map[string]*agGenMetadataCacheEntry{},
	}
}

func cloneAGTranscriptSources(in []AGTranscriptSource) []AGTranscriptSource {
	if len(in) == 0 {
		return nil
	}
	out := make([]AGTranscriptSource, 0, len(in))
	for _, s := range in {
		b := strings.TrimSpace(s.BrainDir)
		if b == "" {
			continue
		}
		c := strings.TrimSpace(s.ConversationsDir)
		if c == "" {
			c = filepath.Join(filepath.Dir(b), "conversations")
		}
		kind := s.SourceKind
		if kind == "" {
			kind = AGSourceDesktop
		}
		sid := strings.TrimSpace(s.SourceID)
		if sid == "" {
			sid = string(kind)
		}
		out = append(out, AGTranscriptSource{
			BrainDir:                  b,
			ConversationsDir:          c,
			SourceID:                  sid,
			SourceKind:                kind,
			DisplayLabel:              s.DisplayLabel,
			IncludeInQuotaCalibration: s.IncludeInQuotaCalibration,
		})
	}
	return out
}

func agSourcesEqual(a, b []AGTranscriptSource) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !AGPathsEqual(a[i].BrainDir, b[i].BrainDir) ||
			!AGPathsEqual(a[i].ConversationsDir, b[i].ConversationsDir) ||
			a[i].SourceID != b[i].SourceID ||
			a[i].SourceKind != b[i].SourceKind ||
			a[i].DisplayLabel != b[i].DisplayLabel ||
			a[i].IncludeInQuotaCalibration != b[i].IncludeInQuotaCalibration {
			return false
		}
	}
	return true
}

func (idx *AGTranscriptIndex) SetLedger(ledger *AGUsageLedger) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.ledger = ledger
}

func (idx *AGTranscriptIndex) SetAttributionStore(store *AGSourceAttributionStore) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.attribution = store
}

func (idx *AGTranscriptIndex) FlushLedger() {
	idx.mu.Lock()
	ledger := idx.ledger
	attr := idx.attribution
	idx.mu.Unlock()
	now := time.Now()
	if ledger != nil {
		ledger.Flush(now)
	}
	if attr != nil {
		attr.Flush(now)
	}
}

func (idx *AGTranscriptIndex) CloseAndFlush(now time.Time) {
	idx.mu.Lock()
	ledger := idx.ledger
	attr := idx.attribution
	idx.mu.Unlock()
	if ledger != nil {
		ledger.Flush(now)
	}
	if attr != nil {
		attr.CloseAndFlush(now)
	}
}

func (idx *AGTranscriptIndex) Reset() {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.cursors = map[string]*agFileCursor{}
	idx.timingCache = map[string]*agTimingCacheEntry{}
	idx.genCache = map[string]*agGenMetadataCacheEntry{}
	idx.evidenceRevision++
}

func (idx *AGTranscriptIndex) SetBrainDir(brainDir string) {
	var sources []AGTranscriptSource
	if strings.TrimSpace(brainDir) != "" {
		sources = []AGTranscriptSource{{
			BrainDir:                  brainDir,
			ConversationsDir:          filepath.Join(filepath.Dir(brainDir), "conversations"),
			SourceID:                  "desktop",
			SourceKind:                AGSourceDesktop,
			IncludeInQuotaCalibration: true,
		}}
	}
	idx.SetSources(sources)
}

func (idx *AGTranscriptIndex) SetSources(sources []AGTranscriptSource) {
	norm := cloneAGTranscriptSources(sources)
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if !agSourcesEqual(idx.sources, norm) {
		idx.sources = norm
		idx.sourceGen++
		idx.cursors = map[string]*agFileCursor{}
		idx.timingCache = map[string]*agTimingCacheEntry{}
		idx.genCache = map[string]*agGenMetadataCacheEntry{}
		idx.evidenceRevision++
	}
}

func agPruneToolEvents(evs []AGToolCallEvent) []AGToolCallEvent {
	if len(evs) == 0 {
		return nil
	}
	cutoff := evs[len(evs)-1].Timestamp.Add(-2 * time.Hour)
	keepFrom := 0
	for keepFrom < len(evs) && evs[keepFrom].Timestamp.Before(cutoff) {
		keepFrom++
	}
	if keepFrom == 0 {
		return evs
	}
	out := make([]AGToolCallEvent, len(evs)-keepFrom)
	copy(out, evs[keepFrom:])
	return out
}

func agEvidenceEqual(a, b map[AGTurnEvidenceKey]AGTurnTelemetryEvidence) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok ||
			va.MatchConfidence != vb.MatchConfidence ||
			va.NominalModel != vb.NominalModel ||
			va.ThinkingState != vb.ThinkingState ||
			va.ChatModelEnum != vb.ChatModelEnum ||
			va.UsageModelEnum != vb.UsageModelEnum ||
			va.ExecutionModelEnum != vb.ExecutionModelEnum ||
			va.RawModelID != vb.RawModelID ||
			va.DisplayModelName != vb.DisplayModelName ||
			!int64PtrEqual(va.ThinkingTokens, vb.ThinkingTokens) {
			return false
		}
		if (va.DBRowIdx == nil) != (vb.DBRowIdx == nil) || (va.DBRowIdx != nil && *va.DBRowIdx != *vb.DBRowIdx) {
			return false
		}
	}
	return true
}

func mergeAGTurnSwitchSignal(a, b AGTurnSwitchSignal) AGTurnSwitchSignal {
	return AGTurnSwitchSignal{
		PrecededByUserInput:     a.PrecededByUserInput || b.PrecededByUserInput,
		HasEnterPlanMode:        a.HasEnterPlanMode || b.HasEnterPlanMode,
		HasExitPlanMode:         a.HasExitPlanMode || b.HasExitPlanMode,
		PrecededByEnterPlanMode: a.PrecededByEnterPlanMode || b.PrecededByEnterPlanMode,
		PrecededByExitPlanMode:  a.PrecededByExitPlanMode || b.PrecededByExitPlanMode,
	}
}

func shouldPreferAGRecords(candidate, existing []AGTranscriptRecord) bool {
	if len(candidate) != len(existing) {
		return len(candidate) > len(existing)
	}
	var candLatest, existLatest time.Time
	if len(candidate) > 0 {
		candLatest = candidate[len(candidate)-1].Timestamp
	}
	if len(existing) > 0 {
		existLatest = existing[len(existing)-1].Timestamp
	}
	return candLatest.After(existLatest)
}

func filterAGVisibleAndCalibration(
	records []AGTranscriptRecord,
	sources []AGTranscriptSource,
	mergedAttr map[string]AGConversationSourceAttribution,
) (visibleRecs []AGTranscriptRecord, calRecs []AGTranscriptRecord, visibleAttr map[string]AGConversationSourceAttribution, convCount int) {
	liveLabelByID := map[string]string{}
	enabledExternalIDs := map[string]bool{}
	calAllowedIDs := map[string]bool{}
	for _, s := range sources {
		if s.DisplayLabel != "" {
			liveLabelByID[s.SourceID] = s.DisplayLabel
		}
		if s.IncludeInQuotaCalibration {
			calAllowedIDs[s.SourceID] = true
		}
		if s.SourceKind == AGSourceExternal && IsDirSymlinkFreeAllowingMissing(s.BrainDir) {
			enabledExternalIDs[s.SourceID] = true
		}
	}

	resolvedAttr := make(map[string]AGConversationSourceAttribution, len(mergedAttr))
	for cid, attr := range mergedAttr {
		if attr.Kind == AGSourceExternal {
			if lbl, ok := liveLabelByID[attr.SourceID]; ok {
				attr.Label = lbl
			}
		}
		resolvedAttr[cid] = attr
	}

	isVisibleConv := func(cid string) bool {
		attr, ok := resolvedAttr[cid]
		if !ok || attr.Kind != AGSourceExternal {
			return true
		}
		return enabledExternalIDs[attr.SourceID]
	}

	visibleAttr = make(map[string]AGConversationSourceAttribution, len(resolvedAttr))
	for cid, attr := range resolvedAttr {
		if isVisibleConv(cid) {
			visibleAttr[cid] = attr
		}
	}

	visibleRecs = make([]AGTranscriptRecord, 0, len(records))
	calRecs = make([]AGTranscriptRecord, 0, len(records))
	visibleConvs := map[string]bool{}
	for _, r := range records {
		if !isVisibleConv(r.ConversationID) {
			continue
		}
		visibleRecs = append(visibleRecs, r)
		if r.ConversationID != "" {
			visibleConvs[r.ConversationID] = true
		}
		attr, hasAttr := resolvedAttr[r.ConversationID]
		if !hasAttr || attr.Kind == AGSourceDesktop || attr.Kind == AGSourceCLI ||
			(attr.Kind == AGSourceExternal && calAllowedIDs[attr.SourceID]) {
			calRecs = append(calRecs, r)
		}
	}
	return visibleRecs, calRecs, visibleAttr, len(visibleConvs)
}

func (idx *AGTranscriptIndex) Refresh() (records []AGTranscriptRecord, conversationCount int) {
	out := idx.RefreshDetailed()
	return out.Records, out.ConversationCount
}

func (idx *AGTranscriptIndex) RefreshDetailed() AGTranscriptRefreshOutcome {
	return idx.RefreshDetailedWithCatalog(DefaultAGCatalogRegistry.Current())
}

func (idx *AGTranscriptIndex) RefreshDetailedWithCatalog(cat *AGCompiledCatalog) AGTranscriptRefreshOutcome {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()

	now := time.Now()
	if len(idx.sources) == 0 {
		if len(idx.cursors) > 0 {
			for _, cur := range idx.cursors {
				if len(cur.evidenceByKey) > 0 {
					idx.evidenceRevision++
					break
				}
			}
		}
		idx.cursors = map[string]*agFileCursor{}
		idx.timingCache = map[string]*agTimingCacheEntry{}
		idx.genCache = map[string]*agGenMetadataCacheEntry{}

		var allRecs []AGTranscriptRecord
		if idx.ledger != nil {
			allRecs, _ = idx.ledger.MergeAndPersist(nil, now, false)
		}
		var attrMap map[string]AGConversationSourceAttribution
		if idx.attribution != nil {
			attrMap = idx.attribution.MergeAndPersist(nil, now, false)
		}
		vis, cal, visAttr, cnt := filterAGVisibleAndCalibration(allRecs, idx.sources, attrMap)
		return AGTranscriptRefreshOutcome{
			Records:                    vis,
			CalibrationEligibleRecords: cal,
			ConversationCount:          cnt,
			SourceGeneration:           idx.sourceGen,
			SourcesByConversationID:    visAttr,
		}
	}

	if idx.timingCache == nil {
		idx.timingCache = map[string]*agTimingCacheEntry{}
	}
	if idx.genCache == nil {
		idx.genCache = map[string]*agGenMetadataCacheEntry{}
	}

	recentCutoff := now.Add(-2 * time.Hour)
	activePaths := make(map[string]bool)
	activeTimingKeys := make(map[string]bool)
	activeGenKeys := make(map[string]bool)

	type convCandidate struct {
		srcIdx      int
		source      AGTranscriptSource
		convDir     string
		baseRecords []AGTranscriptRecord
	}
	chosen := map[string]convCandidate{}

	for srcIdx, src := range idx.sources {
		entries, err := os.ReadDir(src.BrainDir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			name := ent.Name()
			if strings.HasPrefix(name, ".") || !ent.IsDir() {
				continue
			}
			transcriptPath := filepath.Join(src.BrainDir, name, ".system_generated", "logs", "transcript.jsonl")
			info, err := os.Stat(transcriptPath)
			if err != nil || info.IsDir() {
				continue
			}
			activePaths[transcriptPath] = true
			fileSize := info.Size()
			modTime := info.ModTime()

			cur, ok := idx.cursors[transcriptPath]
			if !ok {
				var lastModel string
				var pending agPendingSwitchState
				delta, newOff := readAGTranscriptSliceDetailed(transcriptPath, 0, name, &lastModel, &pending)
				cur = &agFileCursor{
					conversationID:   name,
					sourceID:         src.SourceID,
					byteOffset:       newOff,
					modTime:          modTime,
					records:          delta.Records,
					nominalModels:    delta.NominalModels,
					turnSignals:      delta.TurnSignals,
					lastKnownModel:   lastModel,
					pendingSignals:   pending,
					lastEvent:        delta.LastEvent,
					recentToolEvents: agPruneToolEvents(delta.ToolEvents),
				}
				if len(delta.ToolEvents) > 0 {
					lastT := delta.ToolEvents[len(delta.ToolEvents)-1]
					cur.latestToolEvent = &lastT
				}
				idx.cursors[transcriptPath] = cur
			} else if fileSize < cur.byteOffset {
				var lastModel string
				var pending agPendingSwitchState
				delta, newOff := readAGTranscriptSliceDetailed(transcriptPath, 0, name, &lastModel, &pending)
				cur.conversationID = name
				cur.sourceID = src.SourceID
				cur.byteOffset = newOff
				cur.modTime = modTime
				cur.records = delta.Records
				cur.nominalModels = delta.NominalModels
				cur.turnSignals = delta.TurnSignals
				cur.lastKnownModel = lastModel
				cur.pendingSignals = pending
				cur.lastEvent = delta.LastEvent
				cur.recentToolEvents = agPruneToolEvents(delta.ToolEvents)
				cur.latestToolEvent = nil
				if len(delta.ToolEvents) > 0 {
					lastT := delta.ToolEvents[len(delta.ToolEvents)-1]
					cur.latestToolEvent = &lastT
				}
				if len(cur.evidenceByKey) > 0 {
					cur.evidenceByKey = nil
					cur.lastEnrichedCnt = 0
					cur.lastEnrichedSig = ""
					idx.evidenceRevision++
				}
			} else if fileSize > cur.byteOffset || modTime.After(cur.modTime) {
				lastModel := cur.lastKnownModel
				pending := cur.pendingSignals
				delta, newOff := readAGTranscriptSliceDetailed(transcriptPath, cur.byteOffset, name, &lastModel, &pending)
				cur.conversationID = name
				cur.sourceID = src.SourceID
				cur.byteOffset = newOff
				cur.modTime = modTime
				cur.lastKnownModel = lastModel
				cur.pendingSignals = pending
				if delta.LastEvent != nil {
					cur.lastEvent = delta.LastEvent
				}
				if len(delta.ToolEvents) > 0 {
					lastT := delta.ToolEvents[len(delta.ToolEvents)-1]
					cur.latestToolEvent = &lastT
					cur.recentToolEvents = agPruneToolEvents(append(cur.recentToolEvents, delta.ToolEvents...))
				}
				if len(delta.Records) > 0 {
					var firstNewKnown string
					for _, r := range delta.Records {
						if !strings.EqualFold(r.Model, "unknown") && strings.TrimSpace(r.Model) != "" {
							firstNewKnown = r.Model
							break
						}
					}
					if firstNewKnown != "" {
						for i := range cur.records {
							if strings.EqualFold(cur.records[i].Model, "unknown") {
								cur.records[i].Model = firstNewKnown
								if i < len(cur.nominalModels) {
									cur.nominalModels[i] = firstNewKnown
								}
							}
						}
					}
					cur.records = append(cur.records, delta.Records...)
					cur.nominalModels = append(cur.nominalModels, delta.NominalModels...)
					cur.turnSignals = append(cur.turnSignals, delta.TurnSignals...)
				}
			}

			if len(cur.records) == 0 {
				continue
			}

			enriched := cur.records
			genKey := fmt.Sprintf("%d:%s", srcIdx, name)
			activeGenKeys[genKey] = true
			genRows, derivedParentID, genSig := idx.genMetadataWithSigLocked(genKey, src.ConversationsDir, name)
			cur.derivedParentID = derivedParentID
			catalogChanged := cur.catalogGen != cat.Generation
			if len(genRows) > 0 {
				var newEv map[AGTurnEvidenceKey]AGTurnTelemetryEvidence
				enriched, _, newEv = EnrichAGTranscriptRecordsWithEvidenceAndCatalog(cur.records, cur.nominalModels, genRows, agDefaultMatchLookahead, true, cat)
				modelChanged := false
				if catalogChanged && len(enriched) == len(cur.records) {
					for i := range enriched {
						if enriched[i].Model != cur.records[i].Model {
							modelChanged = true
							break
						}
					}
				}
				if modelChanged || !agEvidenceEqual(cur.evidenceByKey, newEv) {
					cur.evidenceByKey = newEv
					idx.evidenceRevision++
				}
				cur.lastEnrichedCnt = len(cur.records)
				cur.lastEnrichedSig = genSig
				cur.catalogGen = cat.Generation
			} else {
				if len(cur.evidenceByKey) > 0 {
					cur.evidenceByKey = nil
					cur.lastEnrichedCnt = len(cur.records)
					cur.lastEnrichedSig = genSig
					idx.evidenceRevision++
				}
				cur.catalogGen = cat.Generation
			}

			if existing, seen := chosen[name]; !seen || shouldPreferAGRecords(enriched, existing.baseRecords) {
				chosen[name] = convCandidate{
					srcIdx:      srcIdx,
					source:      src,
					convDir:     src.ConversationsDir,
					baseRecords: enriched,
				}
			}
		}
	}

	var rawRecords []AGTranscriptRecord
	liveByConv := make(map[string][]AGTranscriptRecord, len(chosen))
	liveAttr := make(map[string]AGConversationSourceAttribution, len(chosen))
	for name, cand := range chosen {
		liveByConv[name] = cand.baseRecords
		lbl := cand.source.DisplayLabel
		if cand.source.SourceKind != AGSourceExternal {
			lbl = ""
		}
		liveAttr[name] = AGConversationSourceAttribution{
			SourceID: cand.source.SourceID,
			Kind:     cand.source.SourceKind,
			Label:    lbl,
		}

		var timings map[int]AGStepTiming
		if agHasRecentRecord(cand.baseRecords, recentCutoff) {
			tKey := fmt.Sprintf("%d:%s", cand.srcIdx, name)
			activeTimingKeys[tKey] = true
			timings = idx.stepTimingsForLocked(tKey, cand.convDir, name)
		}
		if len(timings) > 0 {
			for _, rec := range cand.baseRecords {
				if rec.HasStepIndex {
					if tm, found := timings[rec.StepIndex]; found {
						if !rec.HasTTFT && tm.TTFTMs > 0 {
							rec.TTFTMs = tm.TTFTMs
						}
						if rec.DurationMs == 0 {
							rec.DurationMs = tm.DurationMs
						}
						if rec.DecodeMs == 0 {
							rec.DecodeMs = tm.DecodeMs
						}
					}
				}
				rawRecords = append(rawRecords, rec)
			}
		} else {
			rawRecords = append(rawRecords, cand.baseRecords...)
		}
	}

	for path, cur := range idx.cursors {
		if !activePaths[path] {
			if len(cur.evidenceByKey) > 0 {
				idx.evidenceRevision++
			}
			delete(idx.cursors, path)
		}
	}
	for tKey := range idx.timingCache {
		if !activeTimingKeys[tKey] {
			delete(idx.timingCache, tKey)
		}
	}
	for gKey := range idx.genCache {
		if !activeGenKeys[gKey] {
			delete(idx.genCache, gKey)
		}
	}

	if idx.ledger != nil {
		merged, _ := idx.ledger.MergeAndPersist(liveByConv, now, false)
		// Preserve live records' StepIndex / DecodeMs / DurationMs while appending archived conversations.
		for _, rec := range merged {
			if _, isLive := liveByConv[rec.ConversationID]; !isLive {
				rawRecords = append(rawRecords, rec)
			}
		}
	}

	mergedAttr := liveAttr
	if idx.attribution != nil {
		mergedAttr = idx.attribution.MergeAndPersist(liveAttr, now, false)
	}
	vis, cal, visAttr, cnt := filterAGVisibleAndCalibration(rawRecords, idx.sources, mergedAttr)
	return AGTranscriptRefreshOutcome{
		Records:                    vis,
		CalibrationEligibleRecords: cal,
		ConversationCount:          cnt,
		SourceGeneration:           idx.sourceGen,
		SourcesByConversationID:    visAttr,
	}
}

func (idx *AGTranscriptIndex) DerivedParentSnapshot() map[string]string {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	byConv := map[string]*agFileCursor{}
	for _, cur := range idx.cursors {
		if len(cur.records) == 0 || cur.conversationID == "" {
			continue
		}
		if existing, ok := byConv[cur.conversationID]; !ok || shouldPreferAGRecords(cur.records, existing.records) {
			byConv[cur.conversationID] = cur
		}
	}
	out := make(map[string]string)
	for cid, cur := range byConv {
		if cur.derivedParentID != "" {
			out[cid] = cur.derivedParentID
		}
	}
	return out
}

func (idx *AGTranscriptIndex) genMetadataWithSigLocked(cacheKey, convDir, convID string) ([]AGConversationGenMetadataRow, string, string) {
	if convDir == "" || !isValidAGConversationID(convID) {
		return nil, "", ""
	}
	dbPath := filepath.Join(convDir, convID+".db")
	sig, _, ok := agConversationDBSignature(dbPath)
	if !ok {
		delete(idx.genCache, cacheKey)
		return nil, "", ""
	}
	cached := idx.genCache[cacheKey]
	if cached != nil && cached.dbSignature == sig {
		if cached.consecutiveFailures >= 3 || len(cached.rows) > 0 || cached.consecutiveFailures == 0 {
			return cached.rows, cached.derivedParentID, cached.dbSignature
		}
	}

	rows, derivedParentID, readSig, transientErr := ReadAGConversationGenMetadataWithParent(dbPath, convID)
	if transientErr {
		fails := 1
		var prevRows []AGConversationGenMetadataRow
		var prevParent string
		if cached != nil && cached.dbSignature == readSig {
			fails = cached.consecutiveFailures + 1
			prevRows = cached.rows
			prevParent = cached.derivedParentID
		}
		idx.genCache[cacheKey] = &agGenMetadataCacheEntry{
			dbSignature:         readSig,
			rows:                prevRows,
			derivedParentID:     prevParent,
			consecutiveFailures: fails,
		}
		return prevRows, prevParent, readSig
	}
	idx.genCache[cacheKey] = &agGenMetadataCacheEntry{
		dbSignature:         readSig,
		rows:                rows,
		derivedParentID:     derivedParentID,
		consecutiveFailures: 0,
	}
	return rows, derivedParentID, readSig
}

var (
	agEditToolNames = map[string]bool{
		"edit_file":                 true,
		"write_file":                true,
		"replace_file_content":      true,
		"multi_replace_file_content": true,
	}
	agCommandToolNames = map[string]bool{
		"run_command":        true,
		"command_status":     true,
		"send_command_input": true,
	}
	agReadToolNames = map[string]bool{
		"read_file":         true,
		"view_file":         true,
		"view_file_outline": true,
		"view_code_item":    true,
		"find_by_name":      true,
		"grep_search":       true,
		"list_dir":          true,
	}
)

// ToolActivitySnapshot returns per-conversation latest tool name/timestamp and 1h coarse tool counts.
func (idx *AGTranscriptIndex) ToolActivitySnapshot(now time.Time) map[string]AGConversationToolActivity {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	byConv := map[string]*agFileCursor{}
	for _, cur := range idx.cursors {
		cid := cur.conversationID
		if cid == "" {
			continue
		}
		prev, ok := byConv[cid]
		if !ok {
			byConv[cid] = cur
			continue
		}
		var prevT, curT time.Time
		if prev.latestToolEvent != nil {
			prevT = prev.latestToolEvent.Timestamp
		}
		if cur.latestToolEvent != nil {
			curT = cur.latestToolEvent.Timestamp
		}
		if curT.After(prevT) || (curT.Equal(prevT) && len(cur.records) > len(prev.records)) {
			byConv[cid] = cur
		}
	}

	cutoff := now.Add(-1 * time.Hour)
	out := map[string]AGConversationToolActivity{}
	for cid, cur := range byConv {
		var edits, cmds, reads int
		for _, ev := range cur.recentToolEvents {
			if ev.Timestamp.Before(cutoff) || ev.Timestamp.After(now) {
				continue
			}
			lower := strings.ToLower(strings.TrimSpace(ev.Name))
			switch {
			case agEditToolNames[lower]:
				edits++
			case agCommandToolNames[lower]:
				cmds++
			case agReadToolNames[lower]:
				reads++
			}
		}
		if cur.latestToolEvent == nil && edits == 0 && cmds == 0 && reads == 0 {
			continue
		}
		var act AGConversationToolActivity
		if cur.latestToolEvent != nil {
			act.LatestToolName = cur.latestToolEvent.Name
			t := cur.latestToolEvent.Timestamp
			act.LatestToolAt = &t
		}
		act.Recent1hEditCount = edits
		act.Recent1hCommandCount = cmds
		act.Recent1hReadCount = reads
		out[cid] = act
	}
	return out
}

// TelemetryEvidenceSnapshot returns a deep-enough copy of DB telemetry evidence keyed by
// conversationID -> TurnEvidenceKey, along with a monotonic revision counter.
func (idx *AGTranscriptIndex) TelemetryEvidenceSnapshot() (map[string]map[AGTurnEvidenceKey]AGTurnTelemetryEvidence, int) {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	winners := map[string]*agFileCursor{}
	for _, cur := range idx.cursors {
		cid := cur.conversationID
		if cid == "" {
			continue
		}
		prev, ok := winners[cid]
		if !ok || shouldPreferAGRecords(cur.records, prev.records) {
			winners[cid] = cur
		}
	}

	out := make(map[string]map[AGTurnEvidenceKey]AGTurnTelemetryEvidence)
	for cid, cur := range winners {
		if len(cur.evidenceByKey) == 0 {
			continue
		}
		m := make(map[AGTurnEvidenceKey]AGTurnTelemetryEvidence, len(cur.evidenceByKey))
		for k, v := range cur.evidenceByKey {
			m[k] = v
		}
		out[cid] = m
	}
	return out, idx.evidenceRevision
}

// TurnSwitchSignalsSnapshot returns non-empty per-turn Plan Mode and User Input signals
// keyed by conversationID -> TurnEvidenceKey.
func (idx *AGTranscriptIndex) TurnSwitchSignalsSnapshot() map[string]map[AGTurnEvidenceKey]AGTurnSwitchSignal {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	winners := map[string]*agFileCursor{}
	for _, cur := range idx.cursors {
		cid := cur.conversationID
		if cid == "" {
			continue
		}
		prev, ok := winners[cid]
		if !ok || shouldPreferAGRecords(cur.records, prev.records) {
			winners[cid] = cur
		}
	}

	out := make(map[string]map[AGTurnEvidenceKey]AGTurnSwitchSignal)
	for cid, cur := range winners {
		if len(cur.records) == 0 || len(cur.turnSignals) != len(cur.records) {
			continue
		}
		var convMap map[AGTurnEvidenceKey]AGTurnSwitchSignal
		for i, rec := range cur.records {
			sig := cur.turnSignals[i]
			if sig.IsEmpty() {
				continue
			}
			if convMap == nil {
				convMap = make(map[AGTurnEvidenceKey]AGTurnSwitchSignal)
			}
			k := NewAGTurnEvidenceKey(rec)
			if existing, exists := convMap[k]; exists {
				convMap[k] = mergeAGTurnSwitchSignal(existing, sig)
			} else {
				convMap[k] = sig
			}
		}
		if len(convMap) > 0 {
			out[cid] = convMap
		}
	}
	return out
}

// BrainDirs returns the configured brain directories in priority order.
func (idx *AGTranscriptIndex) BrainDirs() []string {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	out := make([]string, 0, len(idx.sources))
	for _, s := range idx.sources {
		out = append(out, s.BrainDir)
	}
	return out
}

func agHasRecentRecord(recs []AGTranscriptRecord, cutoff time.Time) bool {
	for i := len(recs) - 1; i >= 0; i-- {
		if !recs[i].Timestamp.Before(cutoff) {
			return true
		}
	}
	return false
}

func (idx *AGTranscriptIndex) stepTimingsForLocked(cacheKey, convDir, convID string) map[int]AGStepTiming {
	if convDir == "" || convID == "" {
		return nil
	}
	dbPath := filepath.Join(convDir, convID+".db")
	dbInfo, err := os.Stat(dbPath)
	if err != nil || dbInfo.IsDir() {
		return nil
	}
	var walSize int64
	var walMod time.Time
	if walInfo, err := os.Stat(dbPath + "-wal"); err == nil && !walInfo.IsDir() {
		walSize = walInfo.Size()
		walMod = walInfo.ModTime()
	}

	if cached, ok := idx.timingCache[cacheKey]; ok &&
		cached.dbSize == dbInfo.Size() && cached.dbMod.Equal(dbInfo.ModTime()) &&
		cached.walSize == walSize && cached.walMod.Equal(walMod) {
		return cached.timings
	}

	timings, err := ReadAGConversationStepTimings(dbPath)
	if err != nil {
		if cached, ok := idx.timingCache[cacheKey]; ok {
			return cached.timings
		}
		return nil
	}
	idx.timingCache[cacheKey] = &agTimingCacheEntry{
		dbSize:  dbInfo.Size(),
		dbMod:   dbInfo.ModTime(),
		walSize: walSize,
		walMod:  walMod,
		timings: timings,
	}
	return timings
}

// ExecutionState inspects the latest transcript step across all indexed conversations
// to determine whether Antigravity is currently executing an AI turn.
func (idx *AGTranscriptIndex) ExecutionState(now time.Time) AGExecutionState {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	var best AGExecutionState
	for _, cur := range idx.cursors {
		if cur.lastEvent == nil {
			continue
		}
		cand := evaluateAGTranscriptEvent(cur.conversationID, *cur.lastEvent, cur.modTime, now)
		if !cand.IsExecuting {
			continue
		}
		if !best.IsExecuting || cand.ActiveUntil.After(best.ActiveUntil) ||
			(cand.ActiveUntil.Equal(best.ActiveUntil) && cand.LastEventAt.After(best.LastEventAt)) {
			best = cand
		}
	}
	return best
}

func evaluateAGTranscriptEvent(convID string, ev agTranscriptEvent, fileMod, now time.Time) AGExecutionState {
	eventAt := ev.Timestamp
	if eventAt.IsZero() {
		eventAt = fileMod
	} else if fileMod.After(eventAt) && fileMod.Sub(eventAt) <= 10*time.Minute {
		eventAt = fileMod
	}
	if eventAt.After(now) {
		eventAt = now
	}

	typ := strings.ToUpper(strings.TrimSpace(ev.Type))
	st := strings.ToUpper(strings.TrimSpace(ev.Status))

	switch st {
	case "CANCELLED", "CANCELED", "ERROR", "FAILED", "ABORTED", "STOPPED", "WAITING", "WAITING_FOR_USER", "BLOCKED", "PAUSED":
		return AGExecutionState{}
	}

	var activeUntil time.Time
	switch st {
	case "RUNNING", "IN_PROGRESS", "STREAMING", "EXECUTING", "PENDING":
		activeUntil = eventAt.Add(5 * time.Minute)
	default:
		switch typ {
		case "USER_INPUT":
			activeUntil = eventAt.Add(3 * time.Minute)
		case "PLANNER_RESPONSE":
			if ev.HasToolCall && !ev.WaitingUser {
				activeUntil = eventAt.Add(3 * time.Minute)
			} else {
				return AGExecutionState{}
			}
		case "GENERIC":
			activeUntil = eventAt.Add(3 * time.Minute)
		case "SYSTEM_MESSAGE":
			activeUntil = eventAt.Add(2 * time.Minute)
		default:
			return AGExecutionState{}
		}
	}

	if !now.Before(activeUntil) {
		return AGExecutionState{}
	}
	return AGExecutionState{
		IsExecuting:    true,
		ActiveUntil:    activeUntil,
		LastEventAt:    eventAt,
		ConversationID: convID,
	}
}

func readAGTranscriptSliceDetailed(path string, offset int64, conversationID string, lastKnownModel *string, pending *agPendingSwitchState) (agParsedBytesDelta, int64) {
	if pending == nil {
		pending = &agPendingSwitchState{}
	}
	f, err := os.Open(path)
	if err != nil {
		return agParsedBytesDelta{}, offset
	}
	defer f.Close()

	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return agParsedBytesDelta{}, offset
		}
	}
	data, err := io.ReadAll(f)
	if err != nil || len(data) == 0 {
		return agParsedBytesDelta{}, offset
	}

	lastNL := bytes.LastIndexByte(data, '\n')
	if lastNL >= 0 {
		completeLen := lastNL + 1
		delta := parseAGTranscriptBytesDetailed(data[:completeLen], conversationID, lastKnownModel, pending)
		return delta, offset + int64(completeLen)
	}

	pendingCopy := *pending
	modelCopy := ""
	if lastKnownModel != nil {
		modelCopy = *lastKnownModel
	}
	delta := parseAGTranscriptBytesDetailed(data, conversationID, &modelCopy, &pendingCopy)
	if len(delta.Records) > 0 || len(delta.ToolEvents) > 0 || pendingCopy != *pending {
		*pending = pendingCopy
		if lastKnownModel != nil {
			*lastKnownModel = modelCopy
		}
		return delta, offset + int64(len(data))
	}
	return agParsedBytesDelta{}, offset
}
