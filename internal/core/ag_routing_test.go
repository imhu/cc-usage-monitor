package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAGRoutingAnomalyFixtures(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "routing-anomaly-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}

	var fx struct {
		Version       int `json:"version"`
		IdentityCases []struct {
			Input                 string  `json:"input"`
			Family                string  `json:"family"`
			Effort                string  `json:"effort"`
			IsOrchestratorWrapper bool    `json:"isOrchestratorWrapper"`
			IsReasoningModel      bool    `json:"isReasoningModel"`
			TierGroup             *string `json:"tierGroup"`
		} `json:"identityCases"`
		TierCompareCases []struct {
			From     string `json:"from"`
			To       string `json:"to"`
			Expected int    `json:"expected"`
		} `json:"tierCompareCases"`
		FieldMismatchCases []struct {
			Name               string `json:"name"`
			NominalModel       string `json:"nominalModel"`
			MatchConfidence    string `json:"matchConfidence"`
			ChatModelEnum      int    `json:"chatModelEnum"`
			UsageModelEnum     int    `json:"usageModelEnum"`
			ExecutionModelEnum int    `json:"executionModelEnum"`
			RawModelID         string `json:"rawModelId"`
			DisplayModelName   string `json:"displayModelName"`
			ExpectConflict     bool   `json:"expectConflict"`
		} `json:"fieldMismatchCases"`
		SessionCases []struct {
			Name             string `json:"name"`
			BaselineCount    int    `json:"baselineCount"`
			BaselineInFuture bool   `json:"baselineInFuture"`
			Turns            []struct {
				OffsetSec             int64   `json:"offsetSec"`
				Model                 string  `json:"model"`
				Input                 int64   `json:"input"`
				Cache                 int64   `json:"cache"`
				Output                int64   `json:"output"`
				Thinking              *int64  `json:"thinking"`
				TTFTMs                *int64  `json:"ttftMs"`
				StreamingMs           *int64  `json:"streamingMs"`
				ThinkingState         string  `json:"thinkingState"`
				MatchConfidence       string  `json:"matchConfidence"`
				PrecededByUserInput   bool    `json:"precededByUserInput"`
				HasEnterPlanMode      bool    `json:"hasEnterPlanMode"`
				HasExitPlanMode       bool    `json:"hasExitPlanMode"`
				PrecededByEnterPlan   bool    `json:"precededByEnterPlanMode"`
				PrecededByExitPlan    bool    `json:"precededByExitPlanMode"`
			} `json:"turns"`
			ExpectStatus          string   `json:"expectStatus"`
			ExpectKinds           []string `json:"expectKinds"`
			ExpectHardCount       int      `json:"expectHardCount"`
			ExpectSuspectedCount  int      `json:"expectSuspectedCount"`
			ExpectSwitchCount     int      `json:"expectSwitchCount"`
			ExpectWithCacheCliff  *bool    `json:"expectWithCacheCliff"`
			ExpectAnchorOffsetSec *int64   `json:"expectAnchorOffsetSec"`
		} `json:"sessionCases"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}

	for _, ic := range fx.IdentityCases {
		t.Run("identity/"+ic.Input, func(t *testing.T) {
			got := ParseStrictAGModelIdentity(ic.Input)
			wantGroup := ""
			if ic.TierGroup != nil {
				wantGroup = *ic.TierGroup
			}
			if got.Family != ic.Family ||
				string(got.Effort) != ic.Effort ||
				got.IsOrchestratorWrapper != ic.IsOrchestratorWrapper ||
				got.IsReasoningModel != ic.IsReasoningModel ||
				got.TierGroup != wantGroup {
				t.Fatalf("ParseStrictAGModelIdentity(%q) = %+v, want %+v", ic.Input, got, ic)
			}
		})
	}

	for _, tc := range fx.TierCompareCases {
		t.Run("compare/"+tc.From+"->"+tc.To, func(t *testing.T) {
			got := CompareAGModelTier(ParseStrictAGModelIdentity(tc.From), ParseStrictAGModelIdentity(tc.To))
			if got != tc.Expected {
				t.Fatalf("CompareAGModelTier(%q, %q) = %d, want %d", tc.From, tc.To, got, tc.Expected)
			}
		})
	}

	for _, fc := range fx.FieldMismatchCases {
		t.Run("mismatch/"+fc.Name, func(t *testing.T) {
			ev := AGTurnTelemetryEvidence{
				MatchConfidence:    AGTelemetryMatchConfidence(fc.MatchConfidence),
				NominalModel:       fc.NominalModel,
				ThinkingState:      AGThinkingUnknown,
				ChatModelEnum:      fc.ChatModelEnum,
				UsageModelEnum:     fc.UsageModelEnum,
				ExecutionModelEnum: fc.ExecutionModelEnum,
				RawModelID:         fc.RawModelID,
				DisplayModelName:   fc.DisplayModelName,
			}
			got := DetectAGFieldMismatch(ev) != nil
			if got != fc.ExpectConflict {
				t.Fatalf("DetectAGFieldMismatch(%q) = %v, want %v", fc.Name, got, fc.ExpectConflict)
			}
		})
	}

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	anchorTime := now.Add(-48 * time.Hour)

	for _, sc := range fx.SessionCases {
		t.Run("session/"+sc.Name, func(t *testing.T) {
			var allRecords []AGTranscriptRecord
			evidenceByConv := map[string]map[AGTurnEvidenceKey]AGTurnTelemetryEvidence{}
			targetEv := map[AGTurnEvidenceKey]AGTurnTelemetryEvidence{}
			targetSig := map[AGTurnEvidenceKey]AGTurnSwitchSignal{}

			for b := 0; b < sc.BaselineCount; b++ {
				var ts time.Time
				if sc.BaselineInFuture {
					ts = anchorTime.Add(time.Duration(3600+b*60) * time.Second)
				} else {
					ts = anchorTime.Add(-time.Duration((sc.BaselineCount-b+5)*60) * time.Second)
				}
				rec := AGTranscriptRecord{
					Timestamp:       ts,
					Model:           "gemini-4-neon-xhigh",
					InputTokens:     2000,
					CacheReadTokens: 40000,
					OutputTokens:    300,
					ThinkingTokens:  150,
					HasTTFT:         true,
					TTFTMs:          5000,
					StreamingMs:     1500,
					ConversationID:  "base-conv",
				}
				allRecords = append(allRecords, rec)
			}

			var targetRecs []AGTranscriptRecord
			for _, turn := range sc.Turns {
				ts := anchorTime.Add(time.Duration(turn.OffsetSec) * time.Second)
				rec := AGTranscriptRecord{
					Timestamp:       ts,
					Model:           turn.Model,
					InputTokens:     turn.Input,
					CacheReadTokens: turn.Cache,
					OutputTokens:    turn.Output,
					ConversationID:  "target-conv",
				}
				if turn.Thinking != nil {
					rec.ThinkingTokens = *turn.Thinking
				}
				if turn.TTFTMs != nil {
					rec.HasTTFT = true
					rec.TTFTMs = *turn.TTFTMs
				}
				if turn.StreamingMs != nil {
					rec.StreamingMs = *turn.StreamingMs
				}
				targetRecs = append(targetRecs, rec)
				allRecords = append(allRecords, rec)

				key := NewAGTurnEvidenceKey(rec)
				targetEv[key] = AGTurnTelemetryEvidence{
					MatchConfidence: AGTelemetryMatchConfidence(turn.MatchConfidence),
					NominalModel:    turn.Model,
					ThinkingState:   AGThinkingAccountingState(turn.ThinkingState),
					ThinkingTokens:  turn.Thinking,
				}
				sig := AGTurnSwitchSignal{
					PrecededByUserInput:     turn.PrecededByUserInput,
					HasEnterPlanMode:        turn.HasEnterPlanMode,
					HasExitPlanMode:         turn.HasExitPlanMode,
					PrecededByEnterPlanMode: turn.PrecededByEnterPlan,
					PrecededByExitPlanMode:  turn.PrecededByExitPlan,
				}
				if !sig.IsEmpty() {
					targetSig[key] = sig
				}
			}
			evidenceByConv["target-conv"] = targetEv

			baselineIdx := BuildAGModelBaselineIndex(allRecords, evidenceByConv, now)
			res := AnalyzeAGSessionRouting("target-conv", targetRecs, targetEv, targetSig, baselineIdx, 1)

			if string(res.Health.Status) != sc.ExpectStatus {
				t.Fatalf("status=%q want=%q (events=%+v)", res.Health.Status, sc.ExpectStatus, res.Events)
			}
			if res.Health.HardCount != sc.ExpectHardCount ||
				res.Health.SuspectedCount != sc.ExpectSuspectedCount ||
				res.Health.SwitchCount != sc.ExpectSwitchCount {
				t.Fatalf("counts hard=%d/%d susp=%d/%d sw=%d/%d",
					res.Health.HardCount, sc.ExpectHardCount,
					res.Health.SuspectedCount, sc.ExpectSuspectedCount,
					res.Health.SwitchCount, sc.ExpectSwitchCount)
			}
			if len(res.Events) != len(sc.ExpectKinds) {
				t.Fatalf("len(events)=%d want=%d (%+v)", len(res.Events), len(sc.ExpectKinds), res.Events)
			}
			for i, wk := range sc.ExpectKinds {
				if string(res.Events[i].Kind) != wk {
					t.Fatalf("event[%d].Kind=%q want=%q", i, res.Events[i].Kind, wk)
				}
			}
			if sc.ExpectWithCacheCliff != nil {
				gotCliff := len(res.Events) > 0 && res.Events[0].WithCacheCliff != nil && *res.Events[0].WithCacheCliff
				if gotCliff != *sc.ExpectWithCacheCliff {
					t.Fatalf("withCacheCliff=%v want=%v", gotCliff, *sc.ExpectWithCacheCliff)
				}
			}
			if sc.ExpectAnchorOffsetSec != nil {
				wantMs := anchorTime.Add(time.Duration(*sc.ExpectAnchorOffsetSec)*time.Second).UnixNano() / 1e6
				if len(res.Events) == 0 || res.Events[0].AnchorTimestampMs != wantMs {
					t.Fatalf("anchorTimestampMs=%v want=%d", res.Events, wantMs)
				}
			}
		})
	}
}

func TestAGRoutingAlertsAndPlanModeTranscriptParsing(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	watermark := float64(now.Add(-10 * time.Minute).Unix())
	ev := AGRoutingEvent{
		Severity:          AGRoutingSeverityHard,
		Kind:              AGRoutingThinkingDropped,
		TurnIndex:         1,
		AffectedTurns:     []int{1},
		AnchorTimestampMs: now.Add(-2 * time.Minute).UnixMilli(),
		ModelKey:          "gemini-4-neon:xhigh",
		SummaryZh:         "test zh",
		SummaryEn:         "test en",
	}
	staleEv := ev
	staleEv.AnchorTimestampMs = now.Add(-20 * time.Minute).UnixMilli()
	oldSentKey := "v1|old|thinking_dropped|1000|gemini-4-neon"
	prevSent := map[string]float64{
		oldSentKey: float64(now.Add(-50 * time.Hour).Unix()), // expired > 48h
	}
	cands := []AGRoutingAlertCandidate{
		{ConversationID: "conv-1", Title: "Fix bug", Event: ev},
		{ConversationID: "conv-stale", Title: "Old", Event: staleEv},
	}
	items, updated := EvaluateAGRoutingAlerts(cands, true, watermark, prevSent, now)
	if len(items) != 1 || items[0].DedupKey != AGRoutingAlertDedupKey("conv-1", ev) {
		t.Fatalf("expected 1 fresh alert, got %+v", items)
	}
	if _, stillOld := updated[oldSentKey]; stillOld {
		t.Fatal("expected expired 50h key pruned")
	}

	// Second call deduplicates same key
	items2, _ := EvaluateAGRoutingAlerts(cands, true, watermark, updated, now.Add(time.Minute))
	if len(items2) != 0 {
		t.Fatalf("expected 0 deduplicated alerts, got %+v", items2)
	}

	// Test transcript Plan Mode & accounting-only signal preservation
	tmp := t.TempDir()
	brain := filepath.Join(tmp, "brain")
	logsDir := filepath.Join(brain, "conv-pm", ".system_generated", "logs")
	_ = os.MkdirAll(logsDir, 0o755)
	jsonl := "" +
		`{"type":"PLANNER_RESPONSE","created_at":"` + now.Add(-4*time.Minute).Format(time.RFC3339) + `","model":"gemini-4-neon-high","input_tokens":3000,"cache_read_tokens":30000,"output_tokens":300,"tool_calls":["enter_plan_mode"]}` + "\n" +
		`{"type":"CHECKPOINT","source":"SYSTEM","created_at":"` + now.Add(-3*time.Minute).Format(time.RFC3339) + `","model":"gemini-4-carbon-high","input_tokens":500,"cache_read_tokens":30000,"output_tokens":20}` + "\n" +
		`{"type":"PLANNER_RESPONSE","created_at":"` + now.Add(-2*time.Minute).Format(time.RFC3339) + `","model":"gemini-4-carbon-high","input_tokens":2000,"cache_read_tokens":31000,"output_tokens":250,"tool_calls":["exit_plan_mode"]}` + "\n" +
		`{"type":"PLANNER_RESPONSE","created_at":"` + now.Add(-1*time.Minute).Format(time.RFC3339) + `","model":"gemini-4-neon-high","input_tokens":32000,"cache_read_tokens":0,"output_tokens":300}` + "\n"
	_ = os.WriteFile(filepath.Join(logsDir, "transcript.jsonl"), []byte(jsonl), 0o644)

	idx := NewAGTranscriptIndex(brain)
	recs, _ := idx.Refresh()
	sigs := idx.TurnSwitchSignalsSnapshot()
	if len(recs) != 4 {
		t.Fatalf("expected 4 records, got %d", len(recs))
	}
	res := AnalyzeAGSessionRouting("conv-pm", recs, nil, sigs["conv-pm"], nil, 1)
	if res.Health.HardCount != 0 || res.Health.SwitchCount != 2 {
		t.Fatalf("expected Plan Mode dip suppressed to neutral switches, got %+v (events=%+v)", res.Health, res.Events)
	}
}

func TestAnalyzeAGSessionRoutingPlanExecuteNoFalsePositive(t *testing.T) {
	baseTime := time.Date(2026, 12, 14, 8, 30, 0, 0, time.UTC)

	// 1. Planning turns carrying plan_execute_config.execution_model (1525 Hydrogen) alongside
	// Neon (1532) chat/usage/raw/display metadata must NOT false-alarm as model_field_mismatch.
	recPlan := AGTranscriptRecord{
		ConversationID:  "conv-pe",
		Timestamp:       baseTime,
		Model:           "gemini-4-neon-high",
		InputTokens:     3000,
		CacheReadTokens: 30000,
		OutputTokens:    300,
	}
	evPlan := AGTurnTelemetryEvidence{
		MatchConfidence:    AGTelemetryExactUnique,
		NominalModel:       "gemini-4-neon-high",
		ThinkingState:      AGThinkingPositive,
		ChatModelEnum:      1532,
		UsageModelEnum:     1532,
		ExecutionModelEnum: 1525,
		RawModelID:         "gemini-4-neon",
		DisplayModelName:   "Gemini 4 Neon (High)",
	}
	res1 := AnalyzeAGSessionRouting(
		"conv-pe",
		[]AGTranscriptRecord{recPlan},
		map[AGTurnEvidenceKey]AGTurnTelemetryEvidence{NewAGTurnEvidenceKey(recPlan): evPlan},
		nil,
		nil,
		1,
	)
	if res1.Health.Status != AGRoutingOK || res1.Health.HardCount != 0 {
		t.Fatalf("expected Plan-Execute config turn to be ok (HardCount=0), got health=%+v events=%+v", res1.Health, res1.Events)
	}

	// 2. Same session with a genuine UsageModelEnum=1525 mismatch must still trigger Hard anomaly.
	evRealMismatch := evPlan
	evRealMismatch.UsageModelEnum = 1525
	res2 := AnalyzeAGSessionRouting(
		"conv-pe",
		[]AGTranscriptRecord{recPlan},
		map[AGTurnEvidenceKey]AGTurnTelemetryEvidence{NewAGTurnEvidenceKey(recPlan): evRealMismatch},
		nil,
		nil,
		1,
	)
	if res2.Health.Status != AGRoutingHard || res2.Health.HardCount != 1 || res2.Events[0].Kind != AGRoutingModelFieldMismatch {
		t.Fatalf("expected genuine chat!=usage mismatch to trigger Hard model_field_mismatch, got health=%+v events=%+v", res2.Health, res2.Events)
	}

	// 3. Plan-Execute handoff polarity: Neon (hasExitPlanMode) -> 2x Hydrogen (precededByExitPlanMode)
	// -> Neon (precededByUserInput) must suppress false transient_downgrade_dip.
	t0 := AGTranscriptRecord{ConversationID: "conv-pe-handoff", Timestamp: baseTime, Model: "gemini-4-neon-high", InputTokens: 3000, CacheReadTokens: 30000, OutputTokens: 250}
	t1 := AGTranscriptRecord{ConversationID: "conv-pe-handoff", Timestamp: baseTime.Add(20 * time.Second), Model: "gemini-4-hydrogen-high", InputTokens: 3100, CacheReadTokens: 31000, OutputTokens: 240}
	t2 := AGTranscriptRecord{ConversationID: "conv-pe-handoff", Timestamp: baseTime.Add(40 * time.Second), Model: "gemini-4-hydrogen-high", InputTokens: 3200, CacheReadTokens: 32000, OutputTokens: 260}
	t3 := AGTranscriptRecord{ConversationID: "conv-pe-handoff", Timestamp: baseTime.Add(60 * time.Second), Model: "gemini-4-neon-high", InputTokens: 35000, CacheReadTokens: 0, OutputTokens: 300}
	sigs := map[AGTurnEvidenceKey]AGTurnSwitchSignal{
		NewAGTurnEvidenceKey(t0): {HasExitPlanMode: true},
		NewAGTurnEvidenceKey(t1): {PrecededByExitPlanMode: true},
		NewAGTurnEvidenceKey(t3): {PrecededByUserInput: true},
	}
	res3 := AnalyzeAGSessionRouting(
		"conv-pe-handoff",
		[]AGTranscriptRecord{t0, t1, t2, t3},
		nil,
		sigs,
		nil,
		1,
	)
	if res3.Health.Status != AGRoutingOK || res3.Health.HardCount != 0 {
		t.Fatalf("expected Plan-Execute handoff to suppress transient_downgrade_dip, got health=%+v events=%+v", res3.Health, res3.Events)
	}

	// 4. Plan-Execute execution turns (after exit_plan_mode) using non-thinking Helium High
	// must NOT false-alarm as thinking_dropped, while a subsequent planning turn after USER_INPUT still triggers.
	tkPos := int64(120)
	p0 := AGTranscriptRecord{ConversationID: "conv-pe-exec", Timestamp: baseTime, Model: "gemini-4-neon-high", InputTokens: 3000, CacheReadTokens: 30000, OutputTokens: 300, ThinkingTokens: 120}
	e1 := AGTranscriptRecord{ConversationID: "conv-pe-exec", Timestamp: baseTime.Add(20 * time.Second), Model: "gemini-helium-high", InputTokens: 3100, CacheReadTokens: 31000, OutputTokens: 320}
	e2 := AGTranscriptRecord{ConversationID: "conv-pe-exec", Timestamp: baseTime.Add(40 * time.Second), Model: "gemini-helium-high", InputTokens: 3200, CacheReadTokens: 32000, OutputTokens: 240}
	peSigs := map[AGTurnEvidenceKey]AGTurnSwitchSignal{
		NewAGTurnEvidenceKey(p0): {HasExitPlanMode: true},
		NewAGTurnEvidenceKey(e2): {HasEnterPlanMode: true},
	}
	peEv := map[AGTurnEvidenceKey]AGTurnTelemetryEvidence{
		NewAGTurnEvidenceKey(p0): {MatchConfidence: AGTelemetryExactUnique, NominalModel: p0.Model, ThinkingState: AGThinkingPositive, ThinkingTokens: &tkPos},
		NewAGTurnEvidenceKey(e1): {MatchConfidence: AGTelemetryExactUnique, NominalModel: e1.Model, ThinkingState: AGThinkingExplicitZero},
		NewAGTurnEvidenceKey(e2): {MatchConfidence: AGTelemetryExactUnique, NominalModel: e2.Model, ThinkingState: AGThinkingExplicitZero},
	}
	res4 := AnalyzeAGSessionRouting("conv-pe-exec", []AGTranscriptRecord{p0, e1, e2}, peEv, peSigs, nil, 1)
	if res4.Health.Status != AGRoutingOK || res4.Health.HardCount != 0 {
		t.Fatalf("expected Helium execution phase turns to suppress thinking_dropped, got health=%+v events=%+v", res4.Health, res4.Events)
	}

	pNext := AGTranscriptRecord{ConversationID: "conv-pe-exec", Timestamp: baseTime.Add(80 * time.Second), Model: "gemini-4-neon-high", InputTokens: 35000, CacheReadTokens: 0, OutputTokens: 260}
	peSigs[NewAGTurnEvidenceKey(pNext)] = AGTurnSwitchSignal{PrecededByUserInput: true}
	peEv[NewAGTurnEvidenceKey(pNext)] = AGTurnTelemetryEvidence{MatchConfidence: AGTelemetryExactUnique, NominalModel: pNext.Model, ThinkingState: AGThinkingExplicitZero}
	res5 := AnalyzeAGSessionRouting("conv-pe-exec", []AGTranscriptRecord{p0, e1, e2, pNext}, peEv, peSigs, nil, 1)
	if res5.Health.Status != AGRoutingHard || res5.Health.HardCount != 1 || res5.Health.LatestAnomaly == nil || res5.Health.LatestAnomaly.Kind != AGRoutingThinkingDropped {
		t.Fatalf("expected post-USER_INPUT planning turn with explicit_zero to still trigger thinking_dropped, got health=%+v events=%+v", res5.Health, res5.Events)
	}
}

func TestAGRoutingTargetModelMatchingAndReadState(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var records []AGTranscriptRecord
	evidence := map[string]map[AGTurnEvidenceKey]AGTurnTelemetryEvidence{}

	addTurn := func(convID string, ts time.Time, model string, outTok, thinkTok, ttftMs, streamMs int64) {
		r := AGTranscriptRecord{
			ConversationID:  convID,
			Timestamp:       ts,
			Model:           model,
			InputTokens:     2000,
			CacheReadTokens: 40000,
			OutputTokens:    outTok,
			ThinkingTokens:  thinkTok,
			HasTTFT:         true,
			TTFTMs:          ttftMs,
			StreamingMs:     streamMs,
		}
		records = append(records, r)
		if evidence[convID] == nil {
			evidence[convID] = map[AGTurnEvidenceKey]AGTurnTelemetryEvidence{}
		}
		tk := thinkTok
		evidence[convID][NewAGTurnEvidenceKey(r)] = AGTurnTelemetryEvidence{
			MatchConfidence: AGTelemetryExactUnique,
			NominalModel:    model,
			ThinkingState:   AGThinkingPositive,
			ThinkingTokens:  &tk,
		}
	}

	// Build 25 baseline turns for Neon (High) (~60 tok/s, 5s TTFT, 45% thinking)
	// and 25 baseline turns for Hydrogen (High) (~180 tok/s, 1.5s TTFT, 8% thinking).
	for i := 0; i < 25; i++ {
		ts := now.Add(-time.Duration(100-i) * time.Minute)
		addTurn("base-neon", ts, "gemini-4-neon-high", 300, 135, 5000, 5000)
		addTurn("base-hydro", ts, "gemini-4-hydrogen-high", 360, 29, 1500, 2000)
	}

	// Inspected conversation claims Neon (High) but behaves like Hydrogen for 3 turns.
	var targetRecs []AGTranscriptRecord
	targetEv := map[AGTurnEvidenceKey]AGTurnTelemetryEvidence{}
	for i := 0; i < 3; i++ {
		r := AGTranscriptRecord{
			ConversationID:  "conv-drift",
			Timestamp:       now.Add(-time.Duration(3-i) * time.Minute),
			Model:           "gemini-4-neon-high",
			InputTokens:     2000,
			CacheReadTokens: 40000,
			OutputTokens:    360,
			ThinkingTokens:  29,
			HasTTFT:         true,
			TTFTMs:          1500,
			StreamingMs:     2000,
		}
		targetRecs = append(targetRecs, r)
		tk := int64(29)
		targetEv[NewAGTurnEvidenceKey(r)] = AGTurnTelemetryEvidence{
			MatchConfidence: AGTelemetryExactUnique,
			NominalModel:    "gemini-4-neon-high",
			ThinkingState:   AGThinkingPositive,
			ThinkingTokens:  &tk,
		}
	}
	baseIdx := BuildAGModelBaselineIndex(records, evidence, now)
	res := AnalyzeAGSessionRouting("conv-drift", targetRecs, targetEv, nil, baseIdx, 1)
	if res.Health.Status != AGRoutingSuspected || len(res.Events) != 1 {
		t.Fatalf("expected 1 suspected drift event, got %+v / %+v", res.Health, res.Events)
	}
	ev := res.Events[0]
	if ev.SuspectedTargetModel != "Gemini 4 Hydrogen" {
		t.Fatalf("expected cross-family collapsed target 'Gemini 4 Hydrogen', got %q (zh=%q)", ev.SuspectedTargetModel, ev.SummaryZh)
	}
	if !strings.Contains(ev.SummaryZh, "Gemini 4 Hydrogen") {
		t.Fatalf("expected summaryZh to mention target model, got %q", ev.SummaryZh)
	}

	// Unread summary + click-to-mark-read
	cands := []AGRoutingAlertCandidate{{ConversationID: "conv-drift", Title: "Drift Test", Event: ev}}
	unread1 := UnreadAGDashboardRoutingSummary(cands, nil, now.UnixMilli())
	if unread1.Summary.Status != AGRoutingSuspected || len(unread1.UnreadEventKeys) != 1 {
		t.Fatalf("expected 1 unread suspected item, got %+v", unread1)
	}
	readAt := MarkAGRoutingEventsRead(nil, unread1.UnreadEventKeys, now)
	readKeys := map[string]bool{}
	for k := range readAt {
		readKeys[k] = true
	}
	unread2 := UnreadAGDashboardRoutingSummary(cands, readKeys, now.UnixMilli())
	if unread2.Summary.Status != AGRoutingOK || len(unread2.UnreadEventKeys) != 0 {
		t.Fatalf("expected read event cleared from dashboard summary, got %+v", unread2)
	}
	if h := UnreadAGSessionRoutingHealth("conv-drift", res.Events, readKeys, nil, "1"); h != nil {
		t.Fatalf("expected read event cleared from session health tooltip, got %+v", h)
	}

	// 300-entry cap & 30-day TTL pruning
	many := map[string]float64{}
	many["expired"] = float64(now.Add(-31 * 24 * time.Hour).Unix())
	for i := 0; i < 320; i++ {
		many[fmt.Sprintf("k-%03d", i)] = float64(now.Add(-time.Duration(i) * time.Minute).Unix())
	}
	pruned := PruneAGRoutingReadAt(many, now)
	if len(pruned) != 300 {
		t.Fatalf("expected pruned map capped at 300, got %d", len(pruned))
	}
	if _, ok := pruned["expired"]; ok {
		t.Fatal("expected expired 31d key pruned")
	}
}
