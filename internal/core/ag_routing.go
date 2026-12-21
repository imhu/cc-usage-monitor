package core

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	agRoutingRuleVersion         = 1
	agBaselineWindowMs           = int64(30) * 86_400 * 1000
	agBaselineMaxSamplesPerModel = 500
	agBaselineMinSamples         = 20
	agMaxChainGapMs              = int64(30) * 60 * 1000
	agCacheCliffMaxGapMs         = int64(180) * 1000
	agMaxRealisticTps            = 2000.0
	agDriftMaxThinkingTokens     = int64(120)
	agCompactionMinPrevTokens    = int64(60_000)
	agCompactionMinDropTokens    = int64(35_000)
	agSummaryRecentWindowMs      = int64(24) * 3600 * 1000
)

type AGFieldMismatchMatch struct {
	LeftSource  string
	LeftLabel   string
	RightSource string
	RightLabel  string
}

func agFieldSourceLabel(src string, zh bool) string {
	switch src {
	case "chatEnum":
		if zh {
			return "请求模型"
		}
		return "Requested model"
	case "usageEnum":
		if zh {
			return "计费返回模型"
		}
		return "Billed model"
	case "execEnum":
		if zh {
			return "执行模型"
		}
		return "Executed model"
	case "rawModelId":
		if zh {
			return "后端模型 ID"
		}
		return "Backend model ID"
	case "displayName":
		if zh {
			return "界面显示模型"
		}
		return "Displayed model"
	case "transcript":
		if zh {
			return "会话日志模型"
		}
		return "Transcript model"
	default:
		return src
	}
}

// DetectAGFieldMismatch checks same-turn model metadata consistency using strict short-circuit precedence.
func DetectAGFieldMismatch(ev AGTurnTelemetryEvidence) *AGFieldMismatchMatch {
	return detectAGFieldMismatch(ev, false, DefaultAGCatalogRegistry.Current())
}

func detectAGFieldMismatch(ev AGTurnTelemetryEvidence, ignorePlanExecConfig bool, cat *AGCompiledCatalog) *AGFieldMismatchMatch {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	if ev.MatchConfidence == AGTelemetryUnmatched {
		return nil
	}
	chatId := resolveAGIdentityFromEnumWithCatalog(ev.ChatModelEnum, cat)
	usageId := resolveAGIdentityFromEnumWithCatalog(ev.UsageModelEnum, cat)
	execId := resolveAGIdentityFromEnumWithCatalog(ev.ExecutionModelEnum, cat)
	rawId := cat.ParseStrictModelIdentity(ev.RawModelID)
	dispId := cat.ParseStrictModelIdentity(ev.DisplayModelName)
	nominalId := AGUnknownModelIdentity
	if ev.MatchConfidence == AGTelemetryExactUnique {
		nominalId = cat.ParseStrictModelIdentity(ev.NominalModel)
	}

	isOrchTurn := chatId.IsOrchestratorWrapper || nominalId.IsOrchestratorWrapper || dispId.IsOrchestratorWrapper
	mk := func(ls string, lid AGStrictModelIdentity, rs string, rid AGStrictModelIdentity) *AGFieldMismatchMatch {
		return &AGFieldMismatchMatch{
			LeftSource:  ls,
			LeftLabel:   lid.CanonicalLabel,
			RightSource: rs,
			RightLabel:  rid.CanonicalLabel,
		}
	}

	if AGIdentitiesConflict(chatId, usageId) {
		return mk("chatEnum", chatId, "usageEnum", usageId)
	}
	if !ignorePlanExecConfig && !isOrchTurn && AGIdentitiesConflict(chatId, execId) && CompareAGModelTier(chatId, execId) != -1 {
		return mk("chatEnum", chatId, "execEnum", execId)
	}
	if AGIdentitiesConflict(rawId, dispId) {
		return mk("rawModelId", rawId, "displayName", dispId)
	}
	if !isOrchTurn {
		if AGIdentitiesConflict(rawId, chatId) {
			return mk("rawModelId", rawId, "chatEnum", chatId)
		}
		if AGIdentitiesConflict(dispId, chatId) {
			return mk("displayName", dispId, "chatEnum", chatId)
		}
		if AGIdentitiesConflict(rawId, usageId) {
			return mk("rawModelId", rawId, "usageEnum", usageId)
		}
	}
	if ev.MatchConfidence == AGTelemetryExactUnique && !isOrchTurn {
		checks := []struct {
			src string
			id  AGStrictModelIdentity
		}{
			{"usageEnum", usageId},
			{"chatEnum", chatId},
			{"rawModelId", rawId},
			{"displayName", dispId},
		}
		for _, chk := range checks {
			if AGIdentitiesConflict(nominalId, chk.id) {
				return mk("transcript", nominalId, chk.src, chk.id)
			}
		}
	}
	return nil
}

// --- 30-Day Personal Baseline Index ---

type agBaselineSample struct {
	tsMs   int64
	convID string
	val    float64
}

type agBaselineSeries struct {
	samples      []agBaselineSample
	prevOtherIdx []int
}

func (s *agBaselineSeries) finalize() {
	n := len(s.samples)
	s.prevOtherIdx = make([]int, n)
	var lastRunStart int
	for i := 0; i < n; i++ {
		if i > 0 && s.samples[i].convID != s.samples[i-1].convID {
			lastRunStart = i
		}
		s.prevOtherIdx[i] = lastRunStart - 1
	}
}

func (s *agBaselineSeries) upperBound(beforeTsMs int64) int {
	return sort.Search(len(s.samples), func(i int) bool {
		return s.samples[i].tsMs >= beforeTsMs
	})
}

func (s *agBaselineSeries) collectExcluding(beforeTsMs int64, excludeConvID string) (endIdx int, vals []float64) {
	end := s.upperBound(beforeTsMs)
	if end == 0 {
		return 0, nil
	}
	out := make([]float64, 0, min(end, agBaselineMaxSamplesPerModel))
	idx := end - 1
	for idx >= 0 && len(out) < agBaselineMaxSamplesPerModel {
		smp := s.samples[idx]
		if smp.convID == excludeConvID {
			idx = s.prevOtherIdx[idx]
			continue
		}
		out = append(out, smp.val)
		idx--
	}
	return end, out
}

type agBaselineBucket struct {
	thinkShares agBaselineSeries
	tps         agBaselineSeries
	ttft        agBaselineSeries
}

type agBaselinePercentiles struct {
	thinkP10 *float64
	thinkP25 *float64
	thinkP50 *float64
	tpsP10   *float64
	tpsP50   *float64
	tpsP75   *float64
	tpsP90   *float64
	ttftP10  *float64
	ttftP25  *float64
	ttftP50  *float64
	ttftP90  *float64
}

type agBaselineCacheKey struct {
	baselineKey   string
	excludeConvID string
	thinkEnd      int
	tpsEnd        int
	ttftEnd       int
}

type AGModelBaselineIndex struct {
	buckets    map[string]*agBaselineBucket
	identities []AGStrictModelIdentity
	Revision   string
	cache      map[agBaselineCacheKey]agBaselinePercentiles
}

func agNearestPercentile(sorted []float64, p float64) *float64 {
	n := len(sorted)
	if n < agBaselineMinSamples {
		return nil
	}
	idx := int(math.Floor(float64(n-1) * p))
	if idx < 0 {
		idx = 0
	} else if idx >= n {
		idx = n - 1
	}
	v := sorted[idx]
	return &v
}

// BuildAGModelBaselineIndex builds a per-model 30-day baseline over recent telemetry for
// cold-start-guarded drift comparisons (excluding the inspected conversation & future turns).
func BuildAGModelBaselineIndex(
	records []AGTranscriptRecord,
	evidenceByConv map[string]map[AGTurnEvidenceKey]AGTurnTelemetryEvidence,
	now time.Time,
) *AGModelBaselineIndex {
	return BuildAGModelBaselineIndexWithCatalog(records, evidenceByConv, now, DefaultAGCatalogRegistry.Current())
}

func BuildAGModelBaselineIndexWithCatalog(
	records []AGTranscriptRecord,
	evidenceByConv map[string]map[AGTurnEvidenceKey]AGTurnTelemetryEvidence,
	now time.Time,
	cat *AGCompiledCatalog,
) *AGModelBaselineIndex {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	nowMs := now.UnixNano() / 1e6
	minMs := nowMs - agBaselineWindowMs
	maxMs := nowMs + 60_000

	type indexedRec struct {
		rec  AGTranscriptRecord
		tsMs int64
		orig int
	}
	filtered := make([]indexedRec, 0, len(records))
	for i, r := range records {
		tsMs := int64(math.Round(float64(r.Timestamp.UnixNano()) / 1e6))
		if tsMs < minMs || tsMs > maxMs {
			continue
		}
		filtered = append(filtered, indexedRec{rec: r, tsMs: tsMs, orig: i})
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].tsMs != filtered[j].tsMs {
			return filtered[i].tsMs < filtered[j].tsMs
		}
		return filtered[i].orig < filtered[j].orig
	})

	buckets := map[string]*agBaselineBucket{}
	identityByKey := map[string]AGStrictModelIdentity{}
	totalSamples := 0

	for _, item := range filtered {
		r := item.rec
		var ev *AGTurnTelemetryEvidence
		if m, ok := evidenceByConv[r.ConversationID]; ok {
			if e, found := m[NewAGTurnEvidenceKey(r)]; found {
				ev = &e
			}
		}
		id := resolveAGEffectiveIdentityWithCatalog(r, ev, cat)
		if id.Family == "unknown" || id.IsOrchestratorWrapper {
			continue
		}
		b := buckets[id.BaselineKey]
		if b == nil {
			b = &agBaselineBucket{}
			buckets[id.BaselineKey] = b
			identityByKey[id.BaselineKey] = id
		}
		outTok := max(int64(0), r.OutputTokens)
		if outTok >= 80 {
			tk := r.ThinkingTokens
			if tk == 0 && ev != nil && ev.ThinkingTokens != nil {
				tk = *ev.ThinkingTokens
			}
			if tk > 0 && tk <= outTok {
				b.thinkShares.samples = append(b.thinkShares.samples, agBaselineSample{
					tsMs: item.tsMs, convID: r.ConversationID, val: float64(tk) / float64(outTok),
				})
				totalSamples++
			} else if ev != nil && ev.ThinkingState == AGThinkingExplicitZero {
				b.thinkShares.samples = append(b.thinkShares.samples, agBaselineSample{
					tsMs: item.tsMs, convID: r.ConversationID, val: 0.0,
				})
				totalSamples++
			}
		}
		if outTok >= 80 && r.StreamingMs >= 1000 {
			rate := float64(outTok) / (float64(r.StreamingMs) / 1000.0)
			if !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate > 0 && rate <= agMaxRealisticTps {
				b.tps.samples = append(b.tps.samples, agBaselineSample{
					tsMs: item.tsMs, convID: r.ConversationID, val: rate,
				})
				totalSamples++
			}
		}
		if (r.HasTTFT || r.TTFTMs > 0) && r.TTFTMs >= 0 {
			b.ttft.samples = append(b.ttft.samples, agBaselineSample{
				tsMs: item.tsMs, convID: r.ConversationID, val: float64(r.TTFTMs),
			})
			totalSamples++
		}
	}

	identities := make([]AGStrictModelIdentity, 0, len(identityByKey))
	for _, id := range identityByKey {
		identities = append(identities, id)
	}
	sort.Slice(identities, func(i, j int) bool {
		return identities[i].BaselineKey < identities[j].BaselineKey
	})

	for _, b := range buckets {
		b.thinkShares.finalize()
		b.tps.finalize()
		b.ttft.finalize()
	}

	rev := fmt.Sprintf("v%d:m%d:s%d", agRoutingRuleVersion, len(buckets), totalSamples)
	return &AGModelBaselineIndex{
		buckets:    buckets,
		identities: identities,
		Revision:   rev,
		cache:      map[agBaselineCacheKey]agBaselinePercentiles{},
	}
}

func (idx *AGModelBaselineIndex) query(baselineKey, excludingConvID string, beforeTsMs int64) agBaselinePercentiles {
	if idx == nil {
		return agBaselinePercentiles{}
	}
	b := idx.buckets[baselineKey]
	if b == nil {
		return agBaselinePercentiles{}
	}

	thinkEnd := b.thinkShares.upperBound(beforeTsMs)
	tpsEnd := b.tps.upperBound(beforeTsMs)
	ttftEnd := b.ttft.upperBound(beforeTsMs)

	ck := agBaselineCacheKey{
		baselineKey:   baselineKey,
		excludeConvID: excludingConvID,
		thinkEnd:      thinkEnd,
		tpsEnd:        tpsEnd,
		ttftEnd:       ttftEnd,
	}
	if cached, ok := idx.cache[ck]; ok {
		return cached
	}

	_, thinkVals := b.thinkShares.collectExcluding(beforeTsMs, excludingConvID)
	_, tpsVals := b.tps.collectExcluding(beforeTsMs, excludingConvID)
	_, ttftVals := b.ttft.collectExcluding(beforeTsMs, excludingConvID)

	var out agBaselinePercentiles
	if len(thinkVals) >= agBaselineMinSamples {
		sort.Float64s(thinkVals)
		out.thinkP10 = agNearestPercentile(thinkVals, 0.10)
		out.thinkP25 = agNearestPercentile(thinkVals, 0.25)
		out.thinkP50 = agNearestPercentile(thinkVals, 0.50)
	}
	if len(tpsVals) >= agBaselineMinSamples {
		sort.Float64s(tpsVals)
		out.tpsP10 = agNearestPercentile(tpsVals, 0.10)
		out.tpsP50 = agNearestPercentile(tpsVals, 0.50)
		out.tpsP75 = agNearestPercentile(tpsVals, 0.75)
		out.tpsP90 = agNearestPercentile(tpsVals, 0.90)
	}
	if len(ttftVals) >= agBaselineMinSamples {
		sort.Float64s(ttftVals)
		out.ttftP10 = agNearestPercentile(ttftVals, 0.10)
		out.ttftP25 = agNearestPercentile(ttftVals, 0.25)
		out.ttftP50 = agNearestPercentile(ttftVals, 0.50)
		out.ttftP90 = agNearestPercentile(ttftVals, 0.90)
	}
	idx.cache[ck] = out
	return out
}

// DetectAGCompactionTurnSet returns 1-based turn indices representing context compaction drops.
func DetectAGCompactionTurnSet(ordered []AGTranscriptRecord) map[int]bool {
	n := len(ordered)
	out := map[int]bool{}
	if n < 2 {
		return out
	}
	ctx := make([]int64, n)
	for i, r := range ordered {
		ctx[i] = max(int64(0), r.InputTokens) + max(int64(0), r.CacheReadTokens)
	}
	for i := 1; i < n; i++ {
		prev := ctx[i-1]
		cur := ctx[i]
		next := cur
		if i+1 < n {
			next = ctx[i+1]
		}
		if prev >= agCompactionMinPrevTokens &&
			prev-cur >= agCompactionMinDropTokens &&
			cur*100 <= prev*70 &&
			next*100 <= prev*85 {
			out[i+1] = true
		}
	}
	return out
}

type agSessionRoutingAnalysis struct {
	Health       AGSessionRoutingHealth
	Events       []AGRoutingEvent
	EventsByTurn map[int]AGRoutingEvent
}

func agMedian3(a, b, c float64) float64 {
	s := []float64{a, b, c}
	sort.Float64s(s)
	return s[1]
}

func matchAGSuspectedTargetModel(
	currentIdentity AGStrictModelIdentity,
	baseThinkP50 float64,
	baseTpsP50 *float64,
	baseTtftP50 *float64,
	winThink float64,
	winTps *float64,
	winTtft *float64,
	speedSpiked, ttftDropped bool,
	baselineIndex *AGModelBaselineIndex,
	convID string,
	beforeTsMs int64,
	cat *AGCompiledCatalog,
) string {
	if (!speedSpiked && !ttftDropped) || baselineIndex == nil {
		return ""
	}
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}

	type scoredCandidate struct {
		label      string
		score      float64
		familyRank int
	}
	bestByLabel := map[string]scoredCandidate{}

	for _, cand := range baselineIndex.identities {
		if cand.BaselineKey == currentIdentity.BaselineKey {
			continue
		}
		if cand.Family == "unknown" || cand.IsOrchestratorWrapper {
			continue
		}
		if cand.TierGroup != currentIdentity.TierGroup {
			continue
		}
		if CompareAGModelTier(currentIdentity, cand) != 1 {
			continue
		}

		cs := baselineIndex.query(cand.BaselineKey, convID, beforeTsMs)

		if speedSpiked {
			if winTps == nil || *winTps <= 0 || baseTpsP50 == nil || *baseTpsP50 <= 0 ||
				cs.tpsP50 == nil || *cs.tpsP50 <= 0 || cs.tpsP10 == nil || cs.tpsP90 == nil {
				continue
			}
			wt, bt, ct := *winTps, *baseTpsP50, *cs.tpsP50
			if !(ct > bt*1.15) || wt < *cs.tpsP10 || wt > *cs.tpsP90 {
				continue
			}
			if !(math.Abs(math.Log(wt/ct)) < math.Abs(math.Log(wt/bt))*0.65) {
				continue
			}
		}

		if ttftDropped {
			if winTtft == nil || baseTtftP50 == nil || cs.ttftP50 == nil || cs.ttftP10 == nil || cs.ttftP90 == nil {
				continue
			}
			wf, bf, cf := *winTtft, *baseTtftP50, *cs.ttftP50
			if !(cf < bf*0.85) || wf < *cs.ttftP10 || wf > *cs.ttftP90 {
				continue
			}
			if !(math.Abs(math.Log((wf+100.0)/(cf+100.0))) < math.Abs(math.Log((wf+100.0)/(bf+100.0)))*0.65) {
				continue
			}
		}

		// Contradiction guards on non-triggering metrics.
		if !ttftDropped && winTtft != nil && cs.ttftP90 != nil && *winTtft > *cs.ttftP90*1.25 {
			continue
		}
		if !speedSpiked && winTps != nil && cs.tpsP10 != nil && cs.tpsP90 != nil {
			if *winTps < *cs.tpsP10*0.75 || *winTps > *cs.tpsP90*1.25 {
				continue
			}
		}
		if cs.thinkP25 != nil && cs.thinkP10 != nil && *cs.thinkP25 > baseThinkP50*1.1 && winThink < *cs.thinkP10*0.5 {
			continue
		}

		weightedSum := 0.0
		totalWeight := 0.0
		if winTps != nil && *winTps > 0 && cs.tpsP50 != nil && *cs.tpsP50 > 0 {
			w := 0.5
			if speedSpiked {
				w = 1.0
			}
			weightedSum += math.Abs(math.Log(*winTps / *cs.tpsP50)) * w
			totalWeight += w
		}
		if winTtft != nil && cs.ttftP50 != nil {
			w := 0.5
			if ttftDropped {
				w = 1.0
			}
			weightedSum += math.Abs(math.Log((*winTtft+100.0)/(*cs.ttftP50+100.0))) * w
			totalWeight += w
		}
		if cs.thinkP50 != nil {
			w := 0.35
			weightedSum += math.Abs(winThink-*cs.thinkP50) * w
			totalWeight += w
		}
		if totalWeight <= 0 {
			continue
		}
		score := weightedSum / totalWeight
		if score > 0.45 {
			continue
		}

		// Cross-family matches collapse to family label; same-family keeps effort label.
		displayLabel := cand.CanonicalLabel
		if cand.Family != currentIdentity.Family {
			if famLabel, ok := cat.FamilyLabel(cand.Family); ok && famLabel != "" {
				displayLabel = famLabel
			}
		}

		if existing, ok := bestByLabel[displayLabel]; !ok || score < existing.score {
			bestByLabel[displayLabel] = scoredCandidate{
				label:      displayLabel,
				score:      score,
				familyRank: cand.FamilyRank,
			}
		}
	}

	if len(bestByLabel) == 0 {
		return ""
	}
	ranked := make([]scoredCandidate, 0, len(bestByLabel))
	for _, sc := range bestByLabel {
		ranked = append(ranked, sc)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if math.Abs(ranked[i].score-ranked[j].score) >= 1e-9 {
			return ranked[i].score < ranked[j].score
		}
		if ranked[i].familyRank != ranked[j].familyRank {
			return ranked[i].familyRank > ranked[j].familyRank
		}
		return ranked[i].label < ranked[j].label
	})
	best := ranked[0]
	if len(ranked) >= 2 {
		second := ranked[1]
		if second.score <= best.score*1.15 && (second.score-best.score) < 0.08 {
			return ""
		}
	}
	return best.label
}

// AnalyzeAGSessionRouting analyzes one conversation chronologically for deterministic hard routing
// anomalies, intentional model switches, and correlated 3-turn telemetry drift.
func AnalyzeAGSessionRouting(
	convID string,
	records []AGTranscriptRecord,
	evidenceByKey map[AGTurnEvidenceKey]AGTurnTelemetryEvidence,
	switchSignals map[AGTurnEvidenceKey]AGTurnSwitchSignal,
	baselineIndex *AGModelBaselineIndex,
	evidenceRevision int,
) agSessionRoutingAnalysis {
	return AnalyzeAGSessionRoutingWithCatalog(convID, records, evidenceByKey, switchSignals, baselineIndex, evidenceRevision, DefaultAGCatalogRegistry.Current())
}

func AnalyzeAGSessionRoutingWithCatalog(
	convID string,
	records []AGTranscriptRecord,
	evidenceByKey map[AGTurnEvidenceKey]AGTurnTelemetryEvidence,
	switchSignals map[AGTurnEvidenceKey]AGTurnSwitchSignal,
	baselineIndex *AGModelBaselineIndex,
	evidenceRevision int,
	cat *AGCompiledCatalog,
) agSessionRoutingAnalysis {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	baseRev := fmt.Sprintf("%d|0|cat%d", evidenceRevision, cat.Generation)
	if baselineIndex != nil && baselineIndex.Revision != "" {
		baseRev = fmt.Sprintf("%d|%s|cat%d", evidenceRevision, baselineIndex.Revision, cat.Generation)
	}
	if len(records) == 0 {
		return agSessionRoutingAnalysis{
			Health: AGSessionRoutingHealth{
				Status:           AGRoutingOK,
				EvidenceRevision: baseRev,
			},
			EventsByTurn: map[int]AGRoutingEvent{},
		}
	}

	type sortItem struct {
		rec  AGTranscriptRecord
		tsMs int64
		orig int
	}
	sortedItems := make([]sortItem, len(records))
	for i, r := range records {
		sortedItems[i] = sortItem{
			rec:  r,
			tsMs: int64(math.Round(float64(r.Timestamp.UnixNano()) / 1e6)),
			orig: i,
		}
	}
	sort.Slice(sortedItems, func(i, j int) bool {
		if sortedItems[i].tsMs != sortedItems[j].tsMs {
			return sortedItems[i].tsMs < sortedItems[j].tsMs
		}
		return sortedItems[i].orig < sortedItems[j].orig
	})

	n := len(sortedItems)
	ordered := make([]AGTranscriptRecord, n)
	orderedTs := make([]int64, n)
	evidences := make([]*AGTurnTelemetryEvidence, n)
	signals := make([]*AGTurnSwitchSignal, n)
	identities := make([]AGStrictModelIdentity, n)
	for i, it := range sortedItems {
		ordered[i] = it.rec
		orderedTs[i] = it.tsMs
		key := NewAGTurnEvidenceKey(it.rec)
		if evidenceByKey != nil {
			if e, ok := evidenceByKey[key]; ok {
				cp := e
				evidences[i] = &cp
			}
		}
		if switchSignals != nil {
			if s, ok := switchSignals[key]; ok {
				cp := s
				signals[i] = &cp
			}
		}
		identities[i] = resolveAGEffectiveIdentityWithCatalog(it.rec, evidences[i], cat)
	}

	compactions := DetectAGCompactionTurnSet(ordered)
	inPlanModeBefore := make([]bool, n)
	planActive := false
	for i := 0; i < n; i++ {
		if signals[i] != nil && signals[i].PrecededByExitPlanMode {
			planActive = false
		}
		if signals[i] != nil && signals[i].PrecededByEnterPlanMode {
			planActive = true
		}
		inPlanModeBefore[i] = planActive
		if signals[i] != nil && signals[i].HasEnterPlanMode {
			planActive = true
		}
		if signals[i] != nil && signals[i].HasExitPlanMode {
			planActive = false
		}
	}

	inPlanExecPhase := make([]bool, n)
	execPhase := false
	for i := 0; i < n; i++ {
		if signals[i] != nil {
			if signals[i].PrecededByUserInput || signals[i].PrecededByEnterPlanMode {
				execPhase = false
			}
			if signals[i].PrecededByExitPlanMode {
				execPhase = true
			}
		}
		inPlanExecPhase[i] = execPhase
		if signals[i] != nil {
			if signals[i].HasEnterPlanMode {
				execPhase = false
			}
			if signals[i].HasExitPlanMode {
				execPhase = true
			}
		}
	}

	var events []AGRoutingEvent
	hardTurnSet := map[int]bool{}

	// Rule 1: Same-turn model field mismatch.
	for i := 0; i < n; i++ {
		ev := evidences[i]
		if ev == nil || ev.MatchConfidence == AGTelemetryUnmatched {
			continue
		}
		if m := detectAGFieldMismatch(*ev, true, cat); m != nil {
			tIdx := i + 1
			hardTurnSet[tIdx] = true
			events = append(events, AGRoutingEvent{
				Severity:          AGRoutingSeverityHard,
				Kind:              AGRoutingModelFieldMismatch,
				TurnIndex:         tIdx,
				AffectedTurns:     []int{tIdx},
				AnchorTimestampMs: orderedTs[i],
				ModelKey:          identities[i].BaselineKey,
				SummaryZh:         fmt.Sprintf("同轮模型不一致：%s ≠ %s", m.LeftLabel, m.RightLabel),
				SummaryEn:         fmt.Sprintf("Model mismatch: %s ≠ %s", m.LeftLabel, m.RightLabel),
				DetailZh:          fmt.Sprintf("%s（%s）与%s（%s）不一致", agFieldSourceLabel(m.LeftSource, true), m.LeftLabel, agFieldSourceLabel(m.RightSource, true), m.RightLabel),
				DetailEn:          fmt.Sprintf("%s (%s) disagrees with %s (%s)", agFieldSourceLabel(m.LeftSource, false), m.LeftLabel, agFieldSourceLabel(m.RightSource, false), m.RightLabel),
			})
		}
	}

	// Rule 2: Gemini non-Low reasoning model thinking-token dropped to explicit 0.
	streakStart := -1
	streakEnd := -1
	flushZeroStreak := func() {
		if streakStart < 0 || streakEnd < streakStart {
			streakStart, streakEnd = -1, -1
			return
		}
		slen := streakEnd - streakStart + 1
		var maxOut int64
		for k := streakStart; k <= streakEnd; k++ {
			if ordered[k].OutputTokens > maxOut {
				maxOut = ordered[k].OutputTokens
			}
		}
		if slen >= 2 || maxOut >= 200 {
			id := identities[streakStart]
			affected := make([]int, 0, slen)
			for k := streakStart; k <= streakEnd; k++ {
				affected = append(affected, k+1)
				hardTurnSet[k+1] = true
			}
			confirmIdx := streakStart + 1
			if ordered[streakStart].OutputTokens >= 200 || confirmIdx >= n {
				confirmIdx = streakStart
			}
			var sumZh, sumEn string
			if slen > 1 {
				sumZh = fmt.Sprintf("推理模型连续 %d 轮思考归零（%s）", slen, id.CanonicalLabel)
				sumEn = fmt.Sprintf("Reasoning model emitted 0 thinking tokens for %d consecutive turns (%s)", slen, id.CanonicalLabel)
			} else {
				sumZh = fmt.Sprintf("推理模型长输出思考归零（%s，输出 %d tok）", id.CanonicalLabel, maxOut)
				sumEn = fmt.Sprintf("Reasoning model emitted 0 thinking tokens on long reply (%s, %d tok)", id.CanonicalLabel, maxOut)
			}
			events = append(events, AGRoutingEvent{
				Severity:          AGRoutingSeverityHard,
				Kind:              AGRoutingThinkingDropped,
				TurnIndex:         streakStart + 1,
				AffectedTurns:     affected,
				AnchorTimestampMs: orderedTs[confirmIdx],
				ModelKey:          id.BaselineKey,
				SummaryZh:         sumZh,
				SummaryEn:         sumEn,
				DetailZh:          fmt.Sprintf("本地 DB 确认思考 Token 为 0，最大输出 %d tok", maxOut),
				DetailEn:          fmt.Sprintf("Local DB confirmed 0 thinking tokens (max output %d tok)", maxOut),
			})
		}
		streakStart, streakEnd = -1, -1
	}

	for i := 0; i < n; i++ {
		id := identities[i]
		ev := evidences[i]
		outTok := max(int64(0), ordered[i].OutputTokens)
		qualifies := !inPlanExecPhase[i] &&
			id.Family != "unknown" &&
			!id.IsOrchestratorWrapper &&
			id.TierGroup == "gemini" &&
			id.IsReasoningModel &&
			id.Effort != AGModelEffortLow &&
			ev != nil &&
			ev.MatchConfidence == AGTelemetryExactUnique &&
			ev.ThinkingState == AGThinkingExplicitZero &&
			outTok >= 100

		if !qualifies {
			flushZeroStreak()
			continue
		}
		if streakStart >= 0 {
			gapMs := orderedTs[i] - orderedTs[i-1]
			if identities[i-1].Family != id.Family || gapMs < 0 || gapMs > agMaxChainGapMs || compactions[i+1] {
				flushZeroStreak()
			}
		}
		if streakStart < 0 {
			streakStart = i
		}
		streakEnd = i
	}
	flushZeroStreak()

	// Rule 3: Short-term low-tier dip (1-2 turns) vs neutral model switch.
	type modelRun struct {
		startIdx          int
		endIdx            int
		identity          AGStrictModelIdentity
		hadUnknownGapPre  bool
		isDip             bool
		skipSwitch        bool
	}
	var runs []modelRun
	sawUnknownGap := false
	for i := 0; i < n; i++ {
		id := identities[i]
		if id.Family == "unknown" || id.IsOrchestratorWrapper {
			sawUnknownGap = true
			continue
		}
		if len(runs) > 0 && !sawUnknownGap &&
			runs[len(runs)-1].identity.Family == id.Family &&
			runs[len(runs)-1].identity.Effort == id.Effort {
			runs[len(runs)-1].endIdx = i
		} else {
			runs = append(runs, modelRun{
				startIdx:         i,
				endIdx:           i,
				identity:         id,
				hadUnknownGapPre: sawUnknownGap,
			})
			sawUnknownGap = false
		}
	}

	for m := 1; m < len(runs); m++ {
		prev := runs[m-1]
		cur := runs[m]
		var next *modelRun
		if m+1 < len(runs) {
			next = &runs[m+1]
		}

		isDipCandidate := false
		if !cur.hadUnknownGapPre && next != nil && !next.hadUnknownGapPre {
			runLen := cur.endIdx - cur.startIdx + 1
			if runLen <= 2 &&
				prev.identity.Family == next.identity.Family &&
				prev.identity.Effort == next.identity.Effort &&
				CompareAGModelTier(prev.identity, cur.identity) == 1 {

				curStartSig := signals[cur.startIdx]
				nextStartSig := signals[next.startIdx]
				entryByUser := curStartSig != nil && curStartSig.PrecededByUserInput
				exitByUser := nextStartSig != nil && nextStartSig.PrecededByUserInput
				entryByPlan := inPlanModeBefore[cur.startIdx] || inPlanExecPhase[cur.startIdx] || (curStartSig != nil && (curStartSig.HasEnterPlanMode || curStartSig.PrecededByExitPlanMode))
				exitByPlan := nextStartSig != nil && (nextStartSig.PrecededByExitPlanMode || nextStartSig.PrecededByEnterPlanMode)
				if !exitByPlan {
					for idx := cur.startIdx; idx <= cur.endIdx; idx++ {
						s := signals[idx]
						if s == nil {
							continue
						}
						if s.HasEnterPlanMode || s.HasExitPlanMode || (idx > cur.startIdx && s.PrecededByExitPlanMode && !inPlanModeBefore[idx]) {
							exitByPlan = true
							break
						}
					}
				}
				intentionalBoundary := (entryByUser || entryByPlan) && (exitByUser || exitByPlan)
				if !intentionalBoundary {
					chainValid := true
					for k := cur.startIdx; k <= next.startIdx; k++ {
						gapMs := orderedTs[k] - orderedTs[k-1]
						if gapMs < 0 || gapMs > agMaxChainGapMs {
							chainValid = false
							break
						}
					}
					isDipCandidate = chainValid
				}
			}
		}

		if isDipCandidate && next != nil {
			runs[m].isDip = true
			runs[m+1].skipSwitch = true
			runLen := cur.endIdx - cur.startIdx + 1
			affected := make([]int, 0, runLen)
			for idx := cur.startIdx; idx <= cur.endIdx; idx++ {
				affected = append(affected, idx+1)
				hardTurnSet[idx+1] = true
			}
			turnSpan := fmt.Sprintf("%d", cur.startIdx+1)
			if runLen > 1 {
				turnSpan = fmt.Sprintf("%d–%d", cur.startIdx+1, cur.endIdx+1)
			}
			turnPlural := ""
			if runLen > 1 {
				turnPlural = "s"
			}
			events = append(events, AGRoutingEvent{
				Severity:          AGRoutingSeverityHard,
				Kind:              AGRoutingTransientDowngradeDip,
				TurnIndex:         cur.startIdx + 1,
				AffectedTurns:     affected,
				AnchorTimestampMs: orderedTs[next.startIdx],
				ModelKey:          prev.identity.BaselineKey + "->" + cur.identity.BaselineKey,
				SummaryZh:         fmt.Sprintf("突发短时回落：%s → %s（%d 轮后回切）", prev.identity.CanonicalLabel, cur.identity.CanonicalLabel, runLen),
				SummaryEn:         fmt.Sprintf("Transient downgrade dip: %s → %s (%d turn%s)", prev.identity.CanonicalLabel, cur.identity.CanonicalLabel, runLen, turnPlural),
				DetailZh:          fmt.Sprintf("第 %s 轮短暂落至低档位后又切回原模型", turnSpan),
				DetailEn:          fmt.Sprintf("Briefly dropped to lower tier on turn %s before returning", turnSpan),
			})
		} else if !runs[m].isDip && !runs[m].skipSwitch {
			if cur.identity.Family != prev.identity.Family ||
				(cur.identity.Effort != AGModelEffortUnspecified && prev.identity.Effort != AGModelEffortUnspecified && cur.identity.Effort != prev.identity.Effort) {
				tIdx := cur.startIdx + 1
				events = append(events, AGRoutingEvent{
					Severity:          AGRoutingSeveritySwitch,
					Kind:              AGRoutingModelSwitch,
					TurnIndex:         tIdx,
					AffectedTurns:     []int{tIdx},
					AnchorTimestampMs: orderedTs[cur.startIdx],
					ModelKey:          prev.identity.BaselineKey + "->" + cur.identity.BaselineKey,
					SummaryZh:         fmt.Sprintf("会中切模型：%s → %s", prev.identity.CanonicalLabel, cur.identity.CanonicalLabel),
					SummaryEn:         fmt.Sprintf("Mid-session model switch: %s → %s", prev.identity.CanonicalLabel, cur.identity.CanonicalLabel),
				})
			}
		}
	}

	// Rule 4: Suspected telemetry drift against 30-day personal baseline.
	if baselineIndex != nil {
		type driftTurnInfo struct {
			idx         int
			identity    AGStrictModelIdentity
			thinkTokens int64
			thinkShare  float64
			tps         *float64
			ttft        *float64
		}
		var candRun []driftTurnInfo

		hasCacheCliffAround := func(startIdx int) bool {
			lo := max(1, startIdx-1)
			hi := min(n-1, startIdx+1)
			for k := lo; k <= hi; k++ {
				if compactions[k+1] {
					continue
				}
				gapMs := orderedTs[k] - orderedTs[k-1]
				if gapMs < 0 || gapMs > agCacheCliffMaxGapMs {
					continue
				}
				prev := ordered[k-1]
				cur := ordered[k]
				prevCtx := max(int64(0), prev.InputTokens) + max(int64(0), prev.CacheReadTokens)
				curCtx := max(int64(0), cur.InputTokens) + max(int64(0), cur.CacheReadTokens)
				if prevCtx < 30_000 || float64(curCtx) < float64(prevCtx)*0.8 {
					continue
				}
				prevHit := float64(max(int64(0), prev.CacheReadTokens)) / float64(prevCtx)
				curHit := 0.0
				if curCtx > 0 {
					curHit = float64(max(int64(0), cur.CacheReadTokens)) / float64(curCtx)
				}
				if prevHit >= 0.7 && curHit < 0.15 {
					return true
				}
			}
			return false
		}

		type driftWinStats struct {
			winThink    float64
			baseThink   float64
			winTps      *float64
			baseTps     *float64
			speedSpiked bool
			winTtft     *float64
			baseTtft    *float64
			ttftDropped bool
		}

		flushCandRun := func() {
			if len(candRun) < 3 {
				candRun = candRun[:0]
				return
			}
			var mergedStart, mergedEnd = -1, -1
			var bestStats *driftWinStats

			emitMerged := func() {
				if mergedStart < 0 || bestStats == nil {
					mergedStart, mergedEnd, bestStats = -1, -1, nil
					return
				}
				firstInfo := candRun[mergedStart]
				affected := make([]int, 0, mergedEnd-mergedStart+1)
				for k := mergedStart; k <= mergedEnd; k++ {
					affected = append(affected, candRun[k].idx+1)
				}
				withCliff := hasCacheCliffAround(firstInfo.idx)
				thinkPct := int(math.Round(bestStats.winThink * 100.0))
				baseThinkPct := int(math.Round(bestStats.baseThink * 100.0))

				detailZhParts := []string{fmt.Sprintf("思考占比 %d%%（平时 %d%%）", thinkPct, baseThinkPct)}
				detailEnParts := []string{fmt.Sprintf("thinking %d%% (typical %d%%)", thinkPct, baseThinkPct)}
				if bestStats.speedSpiked && bestStats.winTps != nil && bestStats.baseTps != nil {
					detailZhParts = append(detailZhParts, fmt.Sprintf("速度 %.0f tok/s（平时 %.0f）", *bestStats.winTps, *bestStats.baseTps))
					detailEnParts = append(detailEnParts, fmt.Sprintf("speed %.0f tok/s (typical %.0f)", *bestStats.winTps, *bestStats.baseTps))
				}
				if bestStats.ttftDropped && bestStats.winTtft != nil && bestStats.baseTtft != nil {
					detailZhParts = append(detailZhParts, fmt.Sprintf("首字 %.1fs（平时 %.1fs）", *bestStats.winTtft/1000.0, *bestStats.baseTtft/1000.0))
					detailEnParts = append(detailEnParts, fmt.Sprintf("TTFT %.1fs (typical %.1fs)", *bestStats.winTtft/1000.0, *bestStats.baseTtft/1000.0))
				}
				if withCliff {
					detailZhParts = append(detailZhParts, "缓存突然失效")
					detailEnParts = append(detailEnParts, "cache dropped")
				}
				var cliffPtr *bool
				if withCliff {
					v := true
					cliffPtr = &v
				}
				suspectedTarget := matchAGSuspectedTargetModel(
					firstInfo.identity,
					bestStats.baseThink,
					bestStats.baseTps,
					bestStats.baseTtft,
					bestStats.winThink,
					bestStats.winTps,
					bestStats.winTtft,
					bestStats.speedSpiked,
					bestStats.ttftDropped,
					baselineIndex,
					convID,
					orderedTs[firstInfo.idx],
					cat,
				)
				sumZh := fmt.Sprintf("连续 %d 轮与 %s 平时表现不符", len(affected), firstInfo.identity.CanonicalLabel)
				sumEn := fmt.Sprintf("%d turns diverged from typical %s behavior", len(affected), firstInfo.identity.CanonicalLabel)
				if suspectedTarget != "" {
					sumZh = fmt.Sprintf("%s 连续 %d 轮表现接近 %s", firstInfo.identity.CanonicalLabel, len(affected), suspectedTarget)
					sumEn = fmt.Sprintf("%s behaved like %s for %d turns", firstInfo.identity.CanonicalLabel, suspectedTarget, len(affected))
				}
				events = append(events, AGRoutingEvent{
					Severity:             AGRoutingSeveritySuspected,
					Kind:                 AGRoutingTelemetryDrift,
					TurnIndex:            firstInfo.idx + 1,
					AffectedTurns:        affected,
					AnchorTimestampMs:    orderedTs[firstInfo.idx],
					ModelKey:             firstInfo.identity.BaselineKey,
					SummaryZh:            sumZh,
					SummaryEn:            sumEn,
					DetailZh:             strings.Join(detailZhParts, " · "),
					DetailEn:             strings.Join(detailEnParts, " · "),
					WithCacheCliff:       cliffPtr,
					SuspectedTargetModel: suspectedTarget,
				})
				mergedStart, mergedEnd, bestStats = -1, -1, nil
			}

			for w := 0; w <= len(candRun)-3; w++ {
				a, b, c := candRun[w], candRun[w+1], candRun[w+2]
				maxThink := max(a.thinkShare, max(b.thinkShare, c.thinkShare))
				if maxThink >= 0.2 || a.thinkTokens >= agDriftMaxThinkingTokens || b.thinkTokens >= agDriftMaxThinkingTokens || c.thinkTokens >= agDriftMaxThinkingTokens {
					continue
				}
				base := baselineIndex.query(a.identity.BaselineKey, convID, orderedTs[a.idx])
				if base.thinkP25 == nil || base.thinkP50 == nil || (base.tpsP75 == nil && base.ttftP25 == nil) {
					continue
				}
				thinkThreshold := min(*base.thinkP25*0.55, 0.2)
				if maxThink >= thinkThreshold {
					continue
				}
				winThink := agMedian3(a.thinkShare, b.thinkShare, c.thinkShare)
				var winTps *float64
				if a.tps != nil && b.tps != nil && c.tps != nil {
					v := agMedian3(*a.tps, *b.tps, *c.tps)
					winTps = &v
				}
				var winTtft *float64
				if a.ttft != nil && b.ttft != nil && c.ttft != nil {
					v := agMedian3(*a.ttft, *b.ttft, *c.ttft)
					winTtft = &v
				}
				speedSpiked := base.tpsP75 != nil && winTps != nil && *winTps > *base.tpsP75*1.35
				ttftDropped := base.ttftP25 != nil && winTtft != nil && *winTtft < *base.ttftP25*0.6
				if !speedSpiked && !ttftDropped {
					continue
				}

				if mergedStart < 0 {
					mergedStart = w
					mergedEnd = w + 2
					bestStats = &driftWinStats{
						winThink:    winThink,
						baseThink:   *base.thinkP50,
						winTps:      winTps,
						baseTps:     base.tpsP50,
						speedSpiked: speedSpiked,
						winTtft:     winTtft,
						baseTtft:    base.ttftP50,
						ttftDropped: ttftDropped,
					}
				} else if w <= mergedEnd+1 {
					mergedEnd = max(mergedEnd, w+2)
				} else {
					emitMerged()
					mergedStart = w
					mergedEnd = w + 2
					bestStats = &driftWinStats{
						winThink:    winThink,
						baseThink:   *base.thinkP50,
						winTps:      winTps,
						baseTps:     base.tpsP50,
						speedSpiked: speedSpiked,
						winTtft:     winTtft,
						baseTtft:    base.ttftP50,
						ttftDropped: ttftDropped,
					}
				}
			}
			emitMerged()
			candRun = candRun[:0]
		}

		for i := 0; i < n; i++ {
			id := identities[i]
			ev := evidences[i]
			outTok := max(int64(0), ordered[i].OutputTokens)
			var thinkPtr *int64
			if ordered[i].ThinkingTokens > 0 {
				v := ordered[i].ThinkingTokens
				thinkPtr = &v
			} else if ev != nil && ev.ThinkingTokens != nil {
				thinkPtr = ev.ThinkingTokens
			}
			hasKnownThink := (thinkPtr != nil && *thinkPtr > 0 && *thinkPtr <= outTok) ||
				(ev != nil && ev.ThinkingState == AGThinkingExplicitZero)

			qualifies := !hardTurnSet[i+1] &&
				id.Family != "unknown" &&
				!id.IsOrchestratorWrapper &&
				id.TierGroup == "gemini" &&
				id.IsReasoningModel &&
				outTok >= 80 &&
				hasKnownThink

			if !qualifies {
				flushCandRun()
				continue
			}
			if len(candRun) > 0 {
				last := candRun[len(candRun)-1]
				gapMs := orderedTs[i] - orderedTs[last.idx]
				if last.idx != i-1 || last.identity.BaselineKey != id.BaselineKey ||
					gapMs < 0 || gapMs > agMaxChainGapMs || compactions[i+1] {
					flushCandRun()
				}
			}

			var tkVal int64
			if thinkPtr != nil && *thinkPtr > 0 {
				tkVal = *thinkPtr
			}
			var tpsPtr, ttftPtr *float64
			if ordered[i].StreamingMs >= 1000 {
				rate := float64(outTok) / (float64(ordered[i].StreamingMs) / 1000.0)
				if !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate > 0 && rate <= agMaxRealisticTps {
					tpsPtr = &rate
				}
			}
			if (ordered[i].HasTTFT || ordered[i].TTFTMs > 0) && ordered[i].TTFTMs >= 0 {
				v := float64(ordered[i].TTFTMs)
				ttftPtr = &v
			}
			candRun = append(candRun, driftTurnInfo{
				idx:         i,
				identity:    id,
				thinkTokens: tkVal,
				thinkShare:  float64(tkVal) / float64(outTok),
				tps:         tpsPtr,
				ttft:        ttftPtr,
			})
		}
		flushCandRun()
	}

	sort.Slice(events, func(i, j int) bool {
		if events[i].TurnIndex != events[j].TurnIndex {
			return events[i].TurnIndex < events[j].TurnIndex
		}
		return events[i].Severity.priority() > events[j].Severity.priority()
	})

	eventsByTurn := map[int]AGRoutingEvent{}
	for _, ev := range events {
		for _, t := range ev.AffectedTurns {
			if existing, ok := eventsByTurn[t]; !ok || ev.Severity.priority() > existing.Severity.priority() {
				eventsByTurn[t] = ev
			}
		}
	}

	var hardCnt, suspCnt, switchCnt int
	var latestHard, latestSusp *AGRoutingEvent
	for i := range events {
		ev := events[i]
		switch ev.Severity {
		case AGRoutingSeverityHard:
			hardCnt++
			if latestHard == nil || ev.AnchorTimestampMs > latestHard.AnchorTimestampMs ||
				(ev.AnchorTimestampMs == latestHard.AnchorTimestampMs && ev.TurnIndex >= latestHard.TurnIndex) {
				cp := ev
				latestHard = &cp
			}
		case AGRoutingSeveritySuspected:
			suspCnt++
			if latestSusp == nil || ev.AnchorTimestampMs > latestSusp.AnchorTimestampMs ||
				(ev.AnchorTimestampMs == latestSusp.AnchorTimestampMs && ev.TurnIndex >= latestSusp.TurnIndex) {
				cp := ev
				latestSusp = &cp
			}
		case AGRoutingSeveritySwitch:
			switchCnt++
		}
	}

	status := AGRoutingOK
	if hardCnt > 0 {
		status = AGRoutingHard
	} else if suspCnt > 0 {
		status = AGRoutingSuspected
	}
	latest := latestHard
	if latest == nil {
		latest = latestSusp
	}

	return agSessionRoutingAnalysis{
		Health: AGSessionRoutingHealth{
			Status:           status,
			HardCount:        hardCnt,
			SuspectedCount:   suspCnt,
			SwitchCount:      switchCnt,
			LatestAnomaly:    latest,
			EvidenceRevision: baseRev,
		},
		Events:       events,
		EventsByTurn: eventsByTurn,
	}
}

type agRoutingSessionSummaryInput struct {
	ConversationID string
	Title          string
	LastUpdatedMs  int64
	Health         AGSessionRoutingHealth
}

func summarizeAGDashboardRouting(sessions []agRoutingSessionSummaryInput, nowMs int64) *AGDashboardRoutingSummary {
	cutoff := nowMs - agSummaryRecentWindowMs
	var hardCnt, suspCnt, affected int
	var bestSessionID, bestSessionTitle string
	var bestAnomaly *AGRoutingEvent

	for _, s := range sessions {
		if s.Health.Status == AGRoutingOK || s.LastUpdatedMs < cutoff {
			continue
		}
		affected++
		hardCnt += s.Health.HardCount
		suspCnt += s.Health.SuspectedCount
		if ev := s.Health.LatestAnomaly; ev != nil {
			replace := bestAnomaly == nil ||
				ev.Severity.priority() > bestAnomaly.Severity.priority() ||
				(ev.Severity.priority() == bestAnomaly.Severity.priority() && ev.AnchorTimestampMs > bestAnomaly.AnchorTimestampMs)
			if replace {
				cp := *ev
				bestAnomaly = &cp
				bestSessionID = s.ConversationID
				bestSessionTitle = s.Title
			}
		}
	}

	status := AGRoutingOK
	if hardCnt > 0 {
		status = AGRoutingHard
	} else if suspCnt > 0 {
		status = AGRoutingSuspected
	}
	return &AGDashboardRoutingSummary{
		Status:               status,
		HardCount:            hardCnt,
		SuspectedCount:       suspCnt,
		AffectedSessionCount: affected,
		LatestSessionID:      bestSessionID,
		LatestSessionTitle:   bestSessionTitle,
		LatestAnomaly:        bestAnomaly,
	}
}

// AGRoutingEventKey returns the stable event identity key shared across notification dedup and UI read state.
func AGRoutingEventKey(conversationID string, ev AGRoutingEvent) string {
	return fmt.Sprintf("v%d|%s|%s|%d|%s",
		agRoutingRuleVersion,
		conversationID,
		string(ev.Kind),
		ev.AnchorTimestampMs,
		ev.ModelKey,
	)
}

// UnreadAGDashboardRoutingSummary filters 24h dashboard anomalies strictly by unread event keys.
func UnreadAGDashboardRoutingSummary(candidates []AGRoutingAlertCandidate, readKeys map[string]bool, nowMs int64) AGUnreadDashboardRoutingSummary {
	cutoffMs := nowMs - agSummaryRecentWindowMs
	var hardCnt, suspCnt int
	affected := map[string]bool{}
	var best *AGRoutingAlertCandidate
	var unreadKeys []string
	seenKeys := map[string]bool{}

	for i := range candidates {
		cand := candidates[i]
		ev := cand.Event
		if ev.Severity != AGRoutingSeverityHard && ev.Severity != AGRoutingSeveritySuspected {
			continue
		}
		if ev.AnchorTimestampMs < cutoffMs {
			continue
		}
		key := AGRoutingEventKey(cand.ConversationID, ev)
		if readKeys[key] {
			continue
		}
		if ev.Severity == AGRoutingSeverityHard {
			hardCnt++
		} else {
			suspCnt++
		}
		affected[cand.ConversationID] = true
		if !seenKeys[key] {
			seenKeys[key] = true
			unreadKeys = append(unreadKeys, key)
		}
		if best == nil {
			cp := cand
			best = &cp
		} else {
			cp := ev.Severity.priority()
			bp := best.Event.Severity.priority()
			if cp > bp ||
				(cp == bp && ev.AnchorTimestampMs > best.Event.AnchorTimestampMs) ||
				(cp == bp && ev.AnchorTimestampMs == best.Event.AnchorTimestampMs && ev.TurnIndex >= best.Event.TurnIndex) {
				cpCand := cand
				best = &cpCand
			}
		}
	}

	status := AGRoutingOK
	if hardCnt > 0 {
		status = AGRoutingHard
	} else if suspCnt > 0 {
		status = AGRoutingSuspected
	}
	summary := AGDashboardRoutingSummary{
		Status:               status,
		HardCount:            hardCnt,
		SuspectedCount:       suspCnt,
		AffectedSessionCount: len(affected),
	}
	if best != nil {
		summary.LatestSessionID = best.ConversationID
		summary.LatestSessionTitle = best.Title
		evCopy := best.Event
		summary.LatestAnomaly = &evCopy
	}
	return AGUnreadDashboardRoutingSummary{
		Summary:         summary,
		UnreadEventKeys: unreadKeys,
	}
}

// UnreadAGSessionRoutingHealth projects unread routing health for a single session.
func UnreadAGSessionRoutingHealth(conversationID string, events []AGRoutingEvent, readKeys map[string]bool, cutoffMs *int64, evidenceRevision string) *AGSessionRoutingHealth {
	var hardCnt, suspCnt int
	var latestHard, latestSusp *AGRoutingEvent
	for i := range events {
		ev := events[i]
		if ev.Severity != AGRoutingSeverityHard && ev.Severity != AGRoutingSeveritySuspected {
			continue
		}
		if cutoffMs != nil && ev.AnchorTimestampMs < *cutoffMs {
			continue
		}
		key := AGRoutingEventKey(conversationID, ev)
		if readKeys[key] {
			continue
		}
		if ev.Severity == AGRoutingSeverityHard {
			hardCnt++
			if latestHard == nil || ev.AnchorTimestampMs > latestHard.AnchorTimestampMs ||
				(ev.AnchorTimestampMs == latestHard.AnchorTimestampMs && ev.TurnIndex >= latestHard.TurnIndex) {
				cp := ev
				latestHard = &cp
			}
		} else {
			suspCnt++
			if latestSusp == nil || ev.AnchorTimestampMs > latestSusp.AnchorTimestampMs ||
				(ev.AnchorTimestampMs == latestSusp.AnchorTimestampMs && ev.TurnIndex >= latestSusp.TurnIndex) {
				cp := ev
				latestSusp = &cp
			}
		}
	}
	if hardCnt == 0 && suspCnt == 0 {
		return nil
	}
	status := AGRoutingSuspected
	if hardCnt > 0 {
		status = AGRoutingHard
	}
	latest := latestHard
	if latest == nil {
		latest = latestSusp
	}
	return &AGSessionRoutingHealth{
		Status:           status,
		HardCount:        hardCnt,
		SuspectedCount:   suspCnt,
		LatestAnomaly:    latest,
		EvidenceRevision: evidenceRevision,
	}
}

func analyzeAGAllSessionsRouting(
	records []AGTranscriptRecord,
	evidenceByConv map[string]map[AGTurnEvidenceKey]AGTurnTelemetryEvidence,
	switchSignalsByConv map[string]map[AGTurnEvidenceKey]AGTurnSwitchSignal,
	evidenceRevision int,
	titles map[string]string,
	now time.Time,
	cat *AGCompiledCatalog,
) (*AGDashboardRoutingSummary, []AGRoutingAlertCandidate, map[string]AGSessionRoutingHealth, map[string][]AGRoutingEvent, []AGRoutingAlertCandidate) {
	if len(records) == 0 {
		return nil, nil, nil, nil, nil
	}
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	baselineIdx := BuildAGModelBaselineIndexWithCatalog(records, evidenceByConv, now, cat)
	byConv := map[string][]AGTranscriptRecord{}
	lastTs := map[string]int64{}
	for _, r := range records {
		if r.ConversationID == "" {
			continue
		}
		byConv[r.ConversationID] = append(byConv[r.ConversationID], r)
		ms := int64(math.Round(float64(r.Timestamp.UnixNano()) / 1e6))
		if ms > lastTs[r.ConversationID] {
			lastTs[r.ConversationID] = ms
		}
	}

	convIDs := make([]string, 0, len(byConv))
	for cid := range byConv {
		convIDs = append(convIDs, cid)
	}
	sort.Strings(convIDs)

	healthByConv := make(map[string]AGSessionRoutingHealth, len(convIDs))
	eventsByConv := make(map[string][]AGRoutingEvent, len(convIDs))
	var summaryInputs []agRoutingSessionSummaryInput
	var recentAnomalies []AGRoutingAlertCandidate
	var hardCandidates []AGRoutingAlertCandidate
	nowMs := now.UnixNano() / 1e6
	cutoff24h := nowMs - agSummaryRecentWindowMs

	for _, cid := range convIDs {
		recs := byConv[cid]
		var evMap map[AGTurnEvidenceKey]AGTurnTelemetryEvidence
		if evidenceByConv != nil {
			evMap = evidenceByConv[cid]
		}
		var sigMap map[AGTurnEvidenceKey]AGTurnSwitchSignal
		if switchSignalsByConv != nil {
			sigMap = switchSignalsByConv[cid]
		}
		res := AnalyzeAGSessionRoutingWithCatalog(cid, recs, evMap, sigMap, baselineIdx, evidenceRevision, cat)
		healthByConv[cid] = res.Health
		title := strings.TrimSpace(titles[cid])
		summaryInputs = append(summaryInputs, agRoutingSessionSummaryInput{
			ConversationID: cid,
			Title:          title,
			LastUpdatedMs:  lastTs[cid],
			Health:         res.Health,
		})
		var sessAnomalies []AGRoutingEvent
		for _, ev := range res.Events {
			if ev.Severity == AGRoutingSeverityHard || ev.Severity == AGRoutingSeveritySuspected {
				sessAnomalies = append(sessAnomalies, ev)
				if ev.AnchorTimestampMs >= cutoff24h {
					recentAnomalies = append(recentAnomalies, AGRoutingAlertCandidate{
						ConversationID: cid,
						Title:          title,
						Event:          ev,
					})
				}
			}
			if ev.Severity == AGRoutingSeverityHard {
				hardCandidates = append(hardCandidates, AGRoutingAlertCandidate{
					ConversationID: cid,
					Title:          title,
					Event:          ev,
				})
			}
		}
		if len(sessAnomalies) > 0 {
			eventsByConv[cid] = sessAnomalies
		}
	}

	sort.Slice(hardCandidates, func(i, j int) bool {
		if hardCandidates[i].Event.AnchorTimestampMs != hardCandidates[j].Event.AnchorTimestampMs {
			return hardCandidates[i].Event.AnchorTimestampMs < hardCandidates[j].Event.AnchorTimestampMs
		}
		if hardCandidates[i].ConversationID != hardCandidates[j].ConversationID {
			return hardCandidates[i].ConversationID < hardCandidates[j].ConversationID
		}
		return hardCandidates[i].Event.TurnIndex < hardCandidates[j].Event.TurnIndex
	})

	return summarizeAGDashboardRouting(summaryInputs, nowMs), recentAnomalies, healthByConv, eventsByConv, hardCandidates
}
