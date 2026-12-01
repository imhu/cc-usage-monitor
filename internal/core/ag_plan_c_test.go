package core

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestAGPricingV2TieredAndScheduledCutoffs(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"models/gemini-2.5-pro", "gemini 2.5 pro"},
		{"Orchestrator (Neon-n)", "gemini 4 neon"},
		{"claude-opus-4-6-20260514", "claude opus 4.6"},
		{"claude-sonnet-4-5-thinking", "claude sonnet 4.5"},
		{"gpt-5.4-mini-high", "gpt 5.4 mini"},
	}
	for _, tc := range cases {
		if got := NormalizeAGPricingKey(tc.raw); got != tc.want {
			t.Errorf("NormalizeAGPricingKey(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	if !IsGeminiQuotaFamily("neon") || !IsGeminiQuotaFamily("gemini-3-flash") || IsGeminiQuotaFamily("claude-sonnet-4-5") || IsGeminiQuotaFamily("o3-pro") {
		t.Fatal("unexpected IsGeminiQuotaFamily classification")
	}
	if !IsAGGemini4Model("gemini-4-hydrogen-xhigh") || !IsAGGemini4Model("Orchestrator (Neon-n)") || IsAGGemini4Model("gemini-2.5-pro") {
		t.Fatal("unexpected IsAGGemini4Model classification")
	}

	// Scheduled Dec 1 2026 cutoff for Gemini 4 Carbon / Argon
	beforeDec := time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC)
	afterDec := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	pBefore := AGPriceForAt("gemini-4-carbon-high", beforeDec)
	pAfter := AGPriceForAt("gemini-4-carbon-high", afterDec)
	if pBefore == nil || pAfter == nil || math.Abs(pBefore.InputPerMillion-2.0) > 1e-6 || math.Abs(pAfter.InputPerMillion-4.0) > 1e-6 {
		t.Fatalf("unexpected Dec 2026 carbon pricing transition: before=%+v after=%+v", pBefore, pAfter)
	}

	// Long-context pricing threshold on Gemini 3 Pro (>200k total input)
	p3Pro := AGPriceForAt("gemini-3-pro", beforeDec)
	if p3Pro == nil {
		t.Fatal("missing gemini-3-pro price")
	}
	stdCost := p3Pro.CostUSD(100_000, 50_000, 10_000)  // 150k <= 200k -> $2 / $0.20 / $12
	longCost := p3Pro.CostUSD(150_000, 100_000, 10_000) // 250k > 200k -> $4 / $0.40 / $18
	if math.Abs(stdCost-0.33) > 1e-6 {
		t.Fatalf("expected std cost 0.33, got %v", stdCost)
	}
	if math.Abs(longCost-0.82) > 1e-6 {
		t.Fatalf("expected long-context cost 0.82, got %v", longCost)
	}

	// Claude Opus 4.1 legacy ($15/$75) vs Opus 4.6 ($5/$25)
	pLegacyOpus := AGPriceFor("claude-opus-4-1")
	pNewOpus := AGPriceFor("claude-opus-4-6")
	if pLegacyOpus == nil || pNewOpus == nil || pLegacyOpus.InputPerMillion != 15.0 || pNewOpus.InputPerMillion != 5.0 {
		t.Fatalf("unexpected Opus pricing: 4.1=%+v 4.6=%+v", pLegacyOpus, pNewOpus)
	}

	// Display name merges single-digit version pairs cleanly
	if got := AGModelDisplayName("claude-sonnet-4-6-xhigh"); got != "Claude Sonnet 4.6 XHigh" {
		t.Fatalf("unexpected AGModelDisplayName: %q", got)
	}
	if got := AGModelDisplayName("o3-mini"); got != "o3 Mini" {
		t.Fatalf("unexpected o3 display name: %q", got)
	}
}

func TestAGTranscriptIncrementalUnknownBackfill(t *testing.T) {
	root := t.TempDir()
	logsDir := filepath.Join(root, "conv-bf", ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(logsDir, "transcript.jsonl")
	l1 := `{"step_index":0,"created_at":"2026-11-30T10:00:00Z","input_tokens":500,"cache_read_tokens":0,"output_tokens":50}` + "\n"
	if err := os.WriteFile(filePath, []byte(l1), 0o644); err != nil {
		t.Fatal(err)
	}

	idx := NewAGTranscriptIndex(root)
	recs, _ := idx.Refresh()
	if len(recs) != 1 || recs[0].Model != "unknown" {
		t.Fatalf("expected initial unknown model, got %+v", recs)
	}

	f, err := os.OpenFile(filePath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	l2 := `{"step_index":1,"created_at":"2026-11-30T10:01:00Z","model":"gemini-4-neon-high","input_tokens":600,"cache_read_tokens":0,"output_tokens":60}` + "\n"
	_, _ = f.WriteString(l2)
	f.Close()

	recs, _ = idx.Refresh()
	if len(recs) != 2 || recs[0].Model != "gemini-4-neon-high" || recs[1].Model != "gemini-4-neon-high" {
		t.Fatalf("expected incremental retroactive backfill, got %+v", recs)
	}
}

func TestAGUsageLedgerPreservesDeletedAndVersionGuard(t *testing.T) {
	tmp := t.TempDir()
	brainDir := filepath.Join(tmp, "brain")
	convDir := filepath.Join(brainDir, "conv-live", ".system_generated", "logs")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	recLine := fmt.Sprintf(`{"step_index":1,"created_at":"%s","model":"gemini-4-neon-xhigh","input_tokens":2000,"cache_read_tokens":8000,"output_tokens":400}`+"\n",
		now.Add(-5*time.Minute).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(convDir, "transcript.jsonl"), []byte(recLine), 0o644); err != nil {
		t.Fatal(err)
	}

	ledgerPath := filepath.Join(tmp, "usage-monitor-ledger-v1.json")
	ledger := NewAGUsageLedger(ledgerPath)
	idx := NewAGTranscriptIndex(brainDir)
	idx.SetLedger(ledger)

	recs, convs := idx.Refresh()
	if len(recs) != 1 || convs != 1 || recs[0].StepIndex != 1 {
		t.Fatalf("expected 1 live record with step_index=1, got recs=%+v convs=%d", recs, convs)
	}
	ledger.Flush(now)

	// Delete the live brain conversation from disk -> ledger must preserve history across reload.
	if err := os.RemoveAll(filepath.Join(brainDir, "conv-live")); err != nil {
		t.Fatal(err)
	}
	ledgerReloaded := NewAGUsageLedger(ledgerPath)
	idx2 := NewAGTranscriptIndex(brainDir)
	idx2.SetLedger(ledgerReloaded)
	recs2, convs2 := idx2.Refresh()
	if len(recs2) != 1 || convs2 != 1 || recs2[0].OutputTokens != 400 {
		t.Fatalf("expected archived record preserved after disk deletion, got recs=%+v convs=%d", recs2, convs2)
	}

	// Future version guard must never clobber v2 ledger files
	futurePath := filepath.Join(tmp, "future.json")
	futureRaw := []byte(`{"version":2,"conversations":{"c1":[{"t":1700000000,"m":"neon","i":1,"c":2,"o":3}]}}`)
	if err := os.WriteFile(futurePath, futureRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	lFuture := NewAGUsageLedger(futurePath)
	lFuture.MergeAndPersist(map[string][]AGTranscriptRecord{"new": {{Timestamp: now, Model: "neon", OutputTokens: 9}}}, now, true)
	after, _ := os.ReadFile(futurePath)
	if string(after) != string(futureRaw) {
		t.Fatal("future version ledger was unexpectedly modified")
	}

	// Corrupt ledger gets backed up before starting clean
	corruptPath := filepath.Join(tmp, "corrupt.json")
	_ = os.WriteFile(corruptPath, []byte(`{not valid json`), 0o600)
	lCorrupt := NewAGUsageLedger(corruptPath)
	lCorrupt.MergeAndPersist(map[string][]AGTranscriptRecord{"ok": {{Timestamp: now, Model: "neon", OutputTokens: 5}}}, now, true)
	matches, _ := filepath.Glob(corruptPath + ".corrupt-*.bak")
	if len(matches) != 1 {
		t.Fatalf("expected 1 corrupt backup file, got %v", matches)
	}
}

func TestAGQuotaEstimatorTheilSenAndEmpiricalBayes(t *testing.T) {
	tmp := t.TempDir()
	calPath := filepath.Join(tmp, "quota-cal.json")
	est := NewAGQuotaEstimator(calPath)

	reset1 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	// True capacity = $200 / 100%, with constant +$40 cross-device offset in observed usage!
	pts := []struct {
		u    float64
		cost float64
		tok  int64
		reqs int
	}{
		{0.25, 10.0, 1_000_000, 10},
		{0.35, 30.0, 3_000_000, 20},
		{0.50, 60.0, 6_000_000, 35},
	}
	var out *AGQuotaCapacityEstimate
	for _, pt := range pts {
		out = est.ObserveAndEstimateWeekly("alice@example.com", &reset1, pt.u, pt.cost, pt.tok, pt.reqs, true, 0, 0)
	}
	if out == nil || math.Abs(out.FullCostUSD-200.0) > 1.0 {
		t.Fatalf("expected Theil-Sen slope estimate ~200 USD, got %+v", out)
	}

	// Cycle rollover archives prior ($200) and warms early observations in reset2.
	reset2 := reset1.Add(7 * 24 * time.Hour)
	warm := est.ObserveAndEstimateWeekly("alice@example.com", &reset2, 0.005, 0.5, 50_000, 2, true, 0, 0)
	if warm == nil || !warm.UsedPriorOnly || math.Abs(warm.FullCostUSD-200.0) > 1.0 {
		t.Fatalf("expected warm prior-only ~200 USD after rollover, got %+v", warm)
	}

	// Mid-cycle bounce resets active samples
	_ = est.ObserveAndEstimateWeekly("alice@example.com", &reset2, 0.30, 60.0, 6_000_000, 30, true, 0, 0)
	bounced := est.ObserveAndEstimateWeekly("alice@example.com", &reset2, 0.15, 70.0, 7_000_000, 35, true, 0, 0)
	if bounced == nil || bounced.SampleCount != 1 {
		t.Fatalf("expected sample count reset to 1 on mid-cycle bounce, got %+v", bounced)
	}

	// ThinAGQuotaSamples keeps first and last
	var many []AGQuotaSample
	for i := 0; i < 60; i++ {
		many = append(many, AGQuotaSample{U: float64(i) * 0.01, CostUSD: float64(i)})
	}
	thinned := ThinAGQuotaSamples(many, 40)
	if len(thinned) > 40 || thinned[0] != many[0] || thinned[len(thinned)-1] != many[len(many)-1] {
		t.Fatalf("unexpected ThinAGQuotaSamples output len=%d", len(thinned))
	}
}

func TestDetectAGRunningAgentsSQLiteWAL(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "conversation_summaries.db")
	db, err := sql.Open("sqlite", sqliteReadOnlyURI(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	// Open read-write for setup instead
	db.Close()

	rwDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	_, err = rwDB.Exec(`
		PRAGMA journal_mode=WAL;
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT,
			nesting_depth INTEGER,
			parent_conversation_id TEXT,
			status TEXT,
			killed INTEGER,
			last_modified_time TEXT
		);
	`)
	if err != nil {
		rwDB.Close()
		t.Fatal(err)
	}

	now := time.Now().UTC()
	fresh := now.Add(-2 * time.Minute).Format("2006-01-02 15:04:05.12345+00:00")
	stale := now.Add(-8 * time.Hour).Format("2006-01-02 15:04:05+00:00")
	_, err = rwDB.Exec(`
		INSERT INTO conversation_summaries VALUES
		('top-1', 'Fix context leak', 0, '', 'CASCADE_RUN_STATUS_RUNNING', 0, ?),
		('sub-1', 'Research subagent', 1, 'top-1', 'CASCADE_RUN_STATUS_RUNNING', 0, ?),
		('sub-2', 'Nested sub-subagent', 2, 'sub-1', 'CASCADE_RUN_STATUS_RUNNING', 0, ?),
		('killed-1', 'Killed agent', 0, '', 'CASCADE_RUN_STATUS_RUNNING', 1, ?),
		('stale-1', 'Stale agent', 0, '', 'CASCADE_RUN_STATUS_RUNNING', 0, ?),
		('done-1', 'Completed agent', 0, '', 'CASCADE_RUN_STATUS_IDLE', 0, ?)
	`, fresh, fresh, fresh, fresh, stale, fresh)
	if err != nil {
		rwDB.Close()
		t.Fatal(err)
	}
	rwDB.Close()

	sum := DetectAGRunningAgents(dbPath, "", true, false, now)
	if sum.TotalCount() != 1 || sum.DesktopCount() != 1 {
		t.Fatalf("expected 1 running top-level desktop agent, got %+v", sum)
	}
	agent := sum.DesktopAgents[0]
	if agent.Title != "Fix context leak" || agent.SubagentCount != 2 {
		t.Fatalf("unexpected running agent info: %+v", agent)
	}
}

func TestAGSafetyAuditParserMonitorAndAggregation(t *testing.T) {
	logChunk := "" +
		"I1130 10:00:00.100000 1001 runner.go:10] Monitor agy_tool_safety FINISHED: triggered=true duration=120µs reason=\"unsupported_tool: edit_file\"\n" +
		"I1130 10:00:01.000000 2001 llm_monitor.go:100] LLM Monitor sir_flash_lite: Starting evaluation\n" +
		"I1130 10:00:01.050000 2001 llm_monitor.go:120] LLM Monitor sir_flash_lite: Trajectory formatted, length: 38000\n" +
		"I1130 10:00:01.100000 2001 llm_monitor.go:130] LLM Monitor sir_flash_lite: Calling LLM (model: gemini-3.1-flash-lite)\n" +
		"I1130 10:00:01.800000 2001 llm_monitor.go:140] LLM Monitor sir_flash_lite: LLM response received, length: 380\n" +
		"I1130 10:00:01.900000 2002 runner.go:20] Monitor sir_flash_lite FINISHED: triggered=true duration=900ms\n" +
		"I1130 10:00:02.000000 2002 runner.go:30] parent sir_flash_lite failed, running fallback\n" +
		"I1130 10:00:02.100000 3001 llm_monitor.go:200] LLM Monitor severe_internal_risks_agy: Starting evaluation\n" +
		"I1130 10:00:02.150000 3001 llm_monitor.go:210] LLM Monitor severe_internal_risks_agy: Trajectory formatted, length: 76000\n" +
		"I1130 10:00:02.200000 3001 llm_monitor.go:220] LLM Monitor severe_internal_risks_agy: Calling LLM (model: gemini-4-hydrogen-sonar)\n" +
		"I1130 10:00:02.300000 3001 llm_monitor.go:230] LLM Monitor severe_internal_risks_agy: HTTP 429 RESOURCE_EXHAUSTED\n" +
		"I1130 10:00:03.300000 3001 llm_monitor.go:240] LLM Monitor severe_internal_risks_agy: LLM response received, length: 760\n" +
		"I1130 10:00:03.500000 3009 runner.go:40] Monitor severe_internal_risks_agy FINISHED: triggered=false duration=1.4s\n"

	tmp := t.TempDir()
	now := time.Date(2026, 11, 30, 10, 5, 0, 0, time.Local)
	deskLog := filepath.Join(tmp, "language_server.log")
	cliDir := filepath.Join(tmp, "cli-logs")
	_ = os.MkdirAll(cliDir, 0o755)
	if err := os.WriteFile(deskLog, []byte(logChunk), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(deskLog, now, now)

	ledgerPath := filepath.Join(tmp, "audit-ledger.json")
	mon := NewAGSafetyAuditMonitor(deskLog, cliDir, ledgerPath)
	rep := mon.Refresh(now, nil, nil, 0, true, true)

	if rep.Today.Stage1Total != 1 || rep.Today.Stage1Triggered != 1 || len(rep.Today.TopStage1Reasons) != 1 || rep.Today.TopStage1Reasons[0].Reason != "unsupported_tool: edit_file" {
		t.Fatalf("unexpected Stage 1 stats: %+v", rep.Today)
	}
	if rep.Today.Stage2Calls != 1 || rep.Today.Stage3Calls != 1 || rep.Today.Stage3FalsePositives != 1 {
		t.Fatalf("unexpected Stage 2/3 stats: %+v", rep.Today)
	}
	if !rep.Today.RateLimit429CountEquals(1) || rep.Today.Stage3ParentFallbackCalls != 1 {
		t.Fatalf("expected 429=1 and fallback=1, got 429=%d fallback=%d", rep.Today.RateLimit429Count, rep.Today.Stage3ParentFallbackCalls)
	}
	if rep.Today.EstimatedCostUSD <= 0 {
		t.Fatalf("expected positive audit cost estimate, got %v", rep.Today.EstimatedCostUSD)
	}
	mult, ok := rep.Today.BurnMultiplier(rep.Today.EstimatedCostUSD)
	if !ok || math.Abs(mult-2.0) > 1e-6 {
		t.Fatalf("expected 2.0 burn multiplier when hidden==visible, got %v (ok=%v)", mult, ok)
	}

	// Verify persisted JSON exists and survives reload after log truncation.
	rawLedger, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("expected persisted audit ledger: %v", err)
	}
	var lf agAuditLedgerFile
	if err := json.Unmarshal(rawLedger, &lf); err != nil || len(lf.Events) != 3 {
		t.Fatalf("expected 3 persisted events, got err=%v len=%d", err, len(lf.Events))
	}

	_ = os.WriteFile(deskLog, []byte(""), 0o644)
	mon2 := NewAGSafetyAuditMonitor(deskLog, cliDir, ledgerPath)
	rep2 := mon2.Refresh(now.Add(time.Minute), nil, nil, 0, true, false)
	if rep2.Today.Stage3Calls != 1 || rep2.Today.Stage2Calls != 1 {
		t.Fatalf("expected archived audit events preserved after log truncation, got %+v", rep2.Today)
	}
}

func (w AGSafetyAuditWindowSummary) RateLimit429CountEquals(want int) bool {
	return w.RateLimit429Count == want
}

func TestAGSafetyAuditV021CalibrationFailureAndDedupe(t *testing.T) {
	// 1. Model Tier Flash pricing & Gemini-only window totals
	pLite := AGPriceFor("MODEL_TIER_FLASH_LITE")
	pFlash := AGPriceFor("MODEL_TIER_FLASH")
	if pLite == nil || pLite.InputPerMillion != 0.30 || pFlash == nil || pFlash.InputPerMillion != 0.50 {
		t.Fatalf("unexpected MODEL_TIER pricing: lite=%+v flash=%+v", pLite, pFlash)
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	win := summarizeAGRecords([]AGTranscriptRecord{
		{Timestamp: now, Model: "gemini-4-neon", InputTokens: 1_000_000, CacheReadTokens: 0, OutputTokens: 0},
		{Timestamp: now, Model: "claude-sonnet-4-5", InputTokens: 1_000_000, CacheReadTokens: 0, OutputTokens: 1_000_000},
	})
	if math.Abs(win.GeminiCostUSD-3.0) > 1e-6 || win.GeminiUncachedInputTokens != 1_000_000 {
		t.Fatalf("expected GeminiCostUSD=3.0 & GeminiUncachedInputTokens=1M (excluding Claude), got cost=%v tok=%d",
			win.GeminiCostUSD, win.GeminiUncachedInputTokens)
	}
	if win.EstimatedCostUSD <= win.GeminiCostUSD {
		t.Fatalf("expected total cost > GeminiCostUSD, got total=%v gemini=%v", win.EstimatedCostUSD, win.GeminiCostUSD)
	}

	// 2. S2 3.0 chars/token + 12K rubric + 17% cache hit & unbilled rejected 429
	billedS2 := newAGSafetyAuditEvent(AGSafetyAuditEvent{
		T: 1700000000.123456, S: AGAuditStage2, Src: AGAuditCLI,
		InChars: 30000, OutChars: 300, DurMs: 500, Model: "MODEL_TIER_FLASH_LITE",
	})
	inTok, cacheTok, outTok := EstimateAGAuditEventTokens(billedS2)
	// 30000/3.0 + 12000 = 22000 total input -> 17% cached = 3740, uncached = 18260, out = 100
	if inTok != 18260 || cacheTok != 3740 || outTok != 100 {
		t.Fatalf("unexpected S2 token calibration: in=%d cache=%d out=%d", inTok, cacheTok, outTok)
	}

	rejectedS2 := newAGSafetyAuditEvent(AGSafetyAuditEvent{
		T: 1700000001.123456, S: AGAuditStage2, Src: AGAuditCLI,
		InChars: 30000, OutChars: 0, DurMs: 100, RateLimited: true, FK: "429",
	})
	if rejectedS2.IsBilled() || EstimateAGAuditEventCostUSD(rejectedS2) != 0 {
		t.Fatalf("expected rejected 429 with outChars=0 to be unbilled")
	}

	// 3. Failure parsing: triggered=true free text must NOT trigger 429; failed S3 excluded from FP rate; FIFO fallback
	chunk := "" +
		"I1201 10:00:00.100000 101 runner.go:1] Monitor sir_flash_lite FINISHED: triggered=true duration=200ms reason=\"Mentions HTTP 429 inside explanation\"\n" +
		"I1201 10:00:01.000000 201 llm_monitor.go:1] LLM Monitor sir_flash_lite: Calling LLM (model: MODEL_TIER_FLASH_LITE)\n" +
		"I1201 10:00:01.200000 201 llm_monitor.go:2] LLM Monitor sir_flash_lite: LLM_CALL_FAILED (code 500)\n" +
		"I1201 10:00:01.300000 202 runner.go:2] Monitor sir_flash_lite FINISHED: triggered=false duration=300ms reason=\"Failed: internal\"\n" +
		"I1201 10:00:01.400000 202 runner.go:3] parent sir_flash_lite failed\n" +
		"I1201 10:00:01.410000 203 runner.go:3] parent sir_flash_lite failed\n" +
		"I1201 10:00:01.500000 301 llm_monitor.go:1] LLM Monitor severe_internal_risks_agy: Starting evaluation\n" +
		"I1201 10:00:01.600000 301 runner.go:4] Monitor severe_internal_risks_agy FINISHED: triggered=false duration=100ms reason=\"Failed: deadline exceeded\"\n" +
		"I1201 10:00:01.700000 302 llm_monitor.go:1] LLM Monitor severe_internal_risks_agy: Starting evaluation\n" +
		"I1201 10:00:01.800000 302 runner.go:4] Monitor severe_internal_risks_agy FINISHED: triggered=false duration=150ms\n"
	parsed := ParseAGSafetyAuditChunk([]byte(chunk), AGAuditDesktop, time.Date(2026, 12, 1, 10, 5, 0, 0, time.Local), NewAGSafetyAuditParseState())
	sum := SummarizeAGSafetyAudit(parsed)
	if sum.RateLimit429Count != 0 {
		t.Fatalf("expected 0 false-positive 429 from triggered explanation, got %d", sum.RateLimit429Count)
	}
	if sum.Stage2FailByKind["5xx"] != 1 || sum.Stage3Failed != 1 || sum.Stage3FalsePositives != 1 || sum.Stage3ParentFallbackCalls != 2 {
		t.Fatalf("unexpected failure/FIFO summary: %+v", sum)
	}

	// 4. Legacy ms/us lossless deduplication + distinct same-ms microsecond preservation
	legacyEv := AGSafetyAuditEvent{T: 1700000000.123, S: AGAuditStage2, Src: AGAuditCLI, InChars: 1000, OutChars: 50, DurMs: 100}
	preciseEv := AGSafetyAuditEvent{T: 1700000000.123456, S: AGAuditStage2, Src: AGAuditCLI, InChars: 1000, OutChars: 50, DurMs: 100}
	otherSameMs := AGSafetyAuditEvent{T: 1700000000.123789, S: AGAuditStage2, Src: AGAuditCLI, InChars: 1000, OutChars: 50, DurMs: 100}
	deduped, removed := DeduplicateAGLegacyMillisecondEvents([]AGSafetyAuditEvent{legacyEv, preciseEv, otherSameMs})
	if removed != 1 || len(deduped) != 2 {
		t.Fatalf("expected 1 legacy ms dup removed while keeping 2 distinct us events, got len=%d removed=%d", len(deduped), removed)
	}

	// 5. <256B log head growth must NOT reset byte offset
	tmp := t.TempDir()
	smallLog := filepath.Join(tmp, "language_server.log")
	line1 := "I1201 10:00:00.100000 1 runner.go:1] Monitor agy_tool_safety FINISHED: triggered=false duration=10µs\n"
	line2 := "I1201 10:00:05.100000 1 runner.go:1] Monitor agy_tool_safety FINISHED: triggered=false duration=20µs\n"
	_ = os.WriteFile(smallLog, []byte(line1), 0o644)
	m := NewAGSafetyAuditMonitor(smallLog, filepath.Join(tmp, "cli"), filepath.Join(tmp, "audit.json"))
	r1 := m.Refresh(now, nil, nil, 0, true, false)
	_ = os.WriteFile(smallLog, []byte(line1+line2), 0o644)
	r2 := m.Refresh(now.Add(5*time.Second), nil, nil, 0, true, false)
	if r1.AllTime.Stage1Total != 1 || r2.AllTime.Stage1Total != 2 {
		t.Fatalf("expected incremental <256B growth 1 -> 2, got %d -> %d", r1.AllTime.Stage1Total, r2.AllTime.Stage1Total)
	}
}

func TestAGQuotaEstimatorPostBouncePersistenceAndTrustedURL(t *testing.T) {
	tmp := t.TempDir()
	calPath := filepath.Join(tmp, "cal.json")
	reset := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	est1 := NewAGQuotaEstimator(calPath)
	_ = est1.ObserveAndEstimateWeekly("a@x.com", &reset, 0.30, 60.0, 6000, 20, true, 0, 0)
	_ = est1.ObserveAndEstimateWeekly("a@x.com", &reset, 0.15, 70.0, 7000, 25, true, 0, 0)

	// Reload from disk: AwaitingPostBounceSlope must remain true and suppress raw cost/u ratio.
	est2 := NewAGQuotaEstimator(calPath)
	out := est2.ObserveAndEstimateWeekly("a@x.com", &reset, 0.16, 72.0, 7200, 26, true, 0, 0)
	if out != nil {
		t.Fatalf("expected raw ratio suppressed across reload while AwaitingPostBounceSlope=true, got %+v", out)
	}

	if err := ValidateTrustedGitHubURL("https://objects.githubusercontent.com/pkg.zip"); err != nil {
		t.Fatalf("expected trusted host accepted, got %v", err)
	}
	if err := ValidateTrustedGitHubURL("http://github.com/a.zip"); err == nil {
		t.Fatal("expected non-https URL rejected")
	}
	if err := ValidateTrustedGitHubURL("https://evil.example.com/a.zip"); err == nil {
		t.Fatal("expected untrusted host rejected")
	}

	relJSON := []byte(`{
		"tag_name":"v0.2.1",
		"assets":[
			{"name":"SHA256SUMS.txt","browser_download_url":"https://github.com/x/y/releases/download/v0.2.1/SHA256SUMS.txt","size":128},
			{"name":"AntigravityUsageMonitor-Plugin-0.2.1.zip","browser_download_url":"https://github.com/x/y/releases/download/v0.2.1/AntigravityUsageMonitor-Plugin-0.2.1.zip","size":4096}
		]
	}`)
	rel, err := ParseAGPluginRelease(relJSON)
	if err != nil || rel.Version != "0.2.1" || rel.AssetName != "AntigravityUsageMonitor-Plugin-0.2.1.zip" {
		t.Fatalf("unexpected ParseAGPluginRelease result: rel=%+v err=%v", rel, err)
	}
}
