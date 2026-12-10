package core

import (
	"database/sql"
	"encoding/binary"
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
		out = est.ObserveAndEstimateWeekly("alice@example.com", &reset1, pt.u, pt.cost, pt.tok, pt.reqs, true, 0, 0, nil, "")
	}
	if out == nil || math.Abs(out.FullCostUSD-200.0) > 1.0 {
		t.Fatalf("expected Theil-Sen slope estimate ~200 USD, got %+v", out)
	}

	// Cycle rollover archives prior ($200) and warms early observations in reset2.
	reset2 := reset1.Add(7 * 24 * time.Hour)
	warm := est.ObserveAndEstimateWeekly("alice@example.com", &reset2, 0.005, 0.5, 50_000, 2, true, 0, 0, nil, "")
	if warm == nil || !warm.UsedPriorOnly || math.Abs(warm.FullCostUSD-200.0) > 1.0 {
		t.Fatalf("expected warm prior-only ~200 USD after rollover, got %+v", warm)
	}

	// Mid-cycle bounce resets active samples
	_ = est.ObserveAndEstimateWeekly("alice@example.com", &reset2, 0.30, 60.0, 6_000_000, 30, true, 0, 0, nil, "")
	bounced := est.ObserveAndEstimateWeekly("alice@example.com", &reset2, 0.15, 70.0, 7_000_000, 35, true, 0, 0, nil, "")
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

func TestAGQuotaEstimatorPostBouncePersistenceAndTrustedURL(t *testing.T) {
	tmp := t.TempDir()
	calPath := filepath.Join(tmp, "cal.json")
	reset := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	est1 := NewAGQuotaEstimator(calPath)
	_ = est1.ObserveAndEstimateWeekly("a@x.com", &reset, 0.30, 60.0, 6000, 20, true, 0, 0, nil, "")
	_ = est1.ObserveAndEstimateWeekly("a@x.com", &reset, 0.15, 70.0, 7000, 25, true, 0, 0, nil, "")

	// Reload from disk: AwaitingPostBounceSlope must remain true and suppress raw cost/u ratio.
	est2 := NewAGQuotaEstimator(calPath)
	out := est2.ObserveAndEstimateWeekly("a@x.com", &reset, 0.16, 72.0, 7200, 26, true, 0, 0, nil, "")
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

func pbTagBytes(field int, payload []byte) []byte {
	var b []byte
	b = binary.AppendUvarint(b, uint64(field<<3|2))
	b = binary.AppendUvarint(b, uint64(len(payload)))
	return append(b, payload...)
}

func pbTagVarint(field int, v uint64) []byte {
	var b []byte
	b = binary.AppendUvarint(b, uint64(field<<3|0))
	return binary.AppendUvarint(b, v)
}

func pbDurationBlob(ms int64) []byte {
	sec := ms / 1000
	nanos := (ms % 1000) * 1_000_000
	var b []byte
	b = append(b, pbTagVarint(1, uint64(sec))...)
	b = append(b, pbTagVarint(2, uint64(nanos))...)
	return b
}

func buildSyntheticGenMetadataBlob(inTok, cacheTok, outTok, thinkingTok, ttftMs, streamMs int64, modelEnum int, modelName string) []byte {
	var usage []byte
	usage = append(usage, pbTagVarint(2, uint64(inTok))...)
	usage = append(usage, pbTagVarint(3, uint64(outTok))...)
	usage = append(usage, pbTagVarint(5, uint64(cacheTok))...)
	if thinkingTok > 0 {
		usage = append(usage, pbTagVarint(9, uint64(thinkingTok))...)
	}

	var chat []byte
	if modelEnum > 0 {
		chat = append(chat, pbTagVarint(3, uint64(modelEnum))...)
	}
	chat = append(chat, pbTagBytes(4, usage)...)
	if ttftMs >= 0 {
		chat = append(chat, pbTagBytes(11, pbDurationBlob(ttftMs))...)
	}
	if streamMs > 0 {
		chat = append(chat, pbTagBytes(12, pbDurationBlob(streamMs))...)
	}
	if modelName != "" {
		chat = append(chat, pbTagBytes(21, []byte(modelName))...)
	}
	return pbTagBytes(1, chat)
}

func TestAGQuotaEstimatorV034HardeningAndProjections(t *testing.T) {
	tmp := t.TempDir()
	est := NewAGQuotaEstimator(filepath.Join(tmp, "cal.json"))
	reset := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	t0 := reset.Add(-5 * 24 * time.Hour)

	// Soft drop (0.5%-2%) debounces: first soft drop keeps existing samples; same capturedAt tick does not trigger;
	// distinct second confirmation resets cleanly.
	_ = est.ObserveAndEstimateWeekly("u@x.com", &reset, 0.20, 40, 4000, 10, true, 0, 0, &t0, "Pro")
	t1 := t0.Add(time.Minute)
	_ = est.ObserveAndEstimateWeekly("u@x.com", &reset, 0.25, 50, 5000, 15, true, 0, 0, &t1, "Pro")
	t2 := t1.Add(time.Minute)
	soft1 := est.ObserveAndEstimateWeekly("u@x.com", &reset, 0.24, 52, 5200, 16, true, 0, 0, &t2, "Pro")
	if soft1 == nil || soft1.SampleCount != 2 {
		t.Fatalf("expected single soft drop debounced (still 2 samples), got %+v", soft1)
	}
	// Duplicate capture timestamp must not count as second confirmation.
	softSameCap := est.ObserveAndEstimateWeekly("u@x.com", &reset, 0.23, 52, 5200, 16, true, 0, 0, &t2, "Pro")
	if softSameCap == nil || softSameCap.SampleCount != 2 {
		t.Fatalf("expected same capturedAt ignored for soft bounce, got %+v", softSameCap)
	}
	// Distinct snapshot confirms bounce and sets awaitingPostBounceSlope.
	t3 := t2.Add(time.Minute)
	softConfirmed := est.ObserveAndEstimateWeekly("u@x.com", &reset, 0.23, 53, 5300, 17, true, 0, 0, &t3, "Pro")
	if softConfirmed != nil {
		t.Fatalf("expected raw ratio suppressed right after confirmed soft bounce, got %+v", softConfirmed)
	}

	// Out-of-order stale snapshot must not mutate state.
	oldCap := t1
	if staleOut := est.ObserveAndEstimateWeekly("u@x.com", &reset, 0.90, 999, 999, 99, true, 0, 0, &oldCap, "Pro"); staleOut != nil {
		t.Fatalf("expected out-of-order snapshot ignored, got %+v", staleOut)
	}

	// Plan tier change isolates prior and clears old cycle samples.
	cal2 := NewAGQuotaEstimator(filepath.Join(tmp, "cal-tier.json"))
	rA := reset
	rB := reset.Add(7 * 24 * time.Hour)
	for i, pt := range []struct {
		u float64
		c float64
	}{{0.05, 10}, {0.09, 18}, {0.14, 28}} {
		capT := rA.Add(-time.Duration(10-i) * time.Hour)
		_ = cal2.ObserveAndEstimateWeekly("tier@x.com", &rA, pt.u, pt.c, int64(pt.c*1000), 10+i, true, 0, 0, &capT, "Pro")
	}
	rollT := rA.Add(time.Hour)
	warmPro := cal2.ObserveAndEstimateWeekly("tier@x.com", &rB, 0.005, 1, 1000, 2, true, 0, 0, &rollT, "Pro")
	if warmPro == nil || !warmPro.UsedPriorOnly || math.Abs(warmPro.FullCostUSD-200) > 5 {
		t.Fatalf("expected Pro rollover prior ~200, got %+v", warmPro)
	}
	switchT := rollT.Add(time.Minute)
	switched := cal2.ObserveAndEstimateWeekly("tier@x.com", &rB, 0.005, 1, 1000, 2, true, 200, 200_000, &switchT, "Ultra")
	if switched != nil {
		t.Fatalf("expected Pro->Ultra tier switch to drop Pro prior cleanly (suppressing fallback), got %+v", switched)
	}

	// Test ProjectAGMonth (days < 3 trailing7d vs >= 3 run-rate) & ProjectAGWeek ((1-u)*fullCost vs elapsed fallback).
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	earlyPeriod := &AGBillingPeriodInfo{TotalDays: 30, CurrentDay: 2, ElapsedDaysExact: 1.5}
	monthEarly := ProjectAGMonth(AGUsageWindowSummary{EstimatedCostUSD: 30}, earlyPeriod, 140, 1_400_000)
	// Daily avg = 140/7 = 20, remaining days = 28.5 -> 30 + 20*28.5 = 600
	if monthEarly == nil || math.Abs(monthEarly.CostUSD-600.0) > 1e-6 || math.Abs(monthEarly.RemainingCostUSD-570.0) > 1e-6 {
		t.Fatalf("unexpected ProjectAGMonth early result: %+v", monthEarly)
	}
	latePeriod := &AGBillingPeriodInfo{TotalDays: 30, CurrentDay: 11, ElapsedDaysExact: 10.0}
	monthLate := ProjectAGMonth(AGUsageWindowSummary{EstimatedCostUSD: 250}, latePeriod, 140, 1_400_000)
	if monthLate == nil || math.Abs(monthLate.CostUSD-750.0) > 1e-6 || math.Abs(monthLate.RemainingCostUSD-500.0) > 1e-6 {
		t.Fatalf("unexpected ProjectAGMonth >=3d result: %+v", monthLate)
	}

	u := 0.25
	wkProj := ProjectAGWeek(AGUsageWindowSummary{EstimatedCostUSD: 120, GeminiCostUSD: 60}, &AGBillingPeriodInfo{TotalDays: 7, ElapsedDaysExact: 3}, 200, 2_000_000, &u, false, false)
	if wkProj == nil || wkProj.IsRunRate || math.Abs(wkProj.RemainingCostUSD-150.0) > 1e-6 {
		t.Fatalf("unexpected ProjectAGWeek official remaining: %+v", wkProj)
	}
	wkElapsedProj := ProjectAGWeek(AGUsageWindowSummary{EstimatedCostUSD: 120, GeminiCostUSD: 60}, &AGBillingPeriodInfo{TotalDays: 7, ElapsedDaysExact: 3}, 200, 2_000_000, &u, false, true)
	if wkElapsedProj == nil || math.Abs(wkElapsedProj.RemainingCostUSD-140.0) > 1e-6 {
		t.Fatalf("expected Gemini-only fallback remaining 200-60=140 when elapsed, got %+v", wkElapsedProj)
	}

	// Elapsed weekly reset rolls forward by whole 7-day multiples.
	pastReset := now.Add(-10 * 24 * time.Hour)
	rep := AggregateAGUsage([]AGTranscriptRecord{{Timestamp: now.Add(-time.Hour), Model: "gemini-4-neon", InputTokens: 100}}, 1, now, &pastReset, 0)
	if rep.WeekPeriod == nil || !rep.WeekPeriod.End.After(now) || rep.Week.RequestCount != 1 {
		t.Fatalf("expected rolled-forward weekly window containing now, got period=%+v week=%+v", rep.WeekPeriod, rep.Week)
	}
}

func TestAGTelemetryGenMetadataLedgerAndDualSources(t *testing.T) {
	tmp := t.TempDir()
	deskBrain := filepath.Join(tmp, "desktop", "brain")
	deskConvs := filepath.Join(tmp, "desktop", "conversations")
	cliBrain := filepath.Join(tmp, "cli", "brain")
	cliConvs := filepath.Join(tmp, "cli", "conversations")
	_ = os.MkdirAll(filepath.Join(deskBrain, "conv-d", ".system_generated", "logs"), 0o755)
	_ = os.MkdirAll(deskConvs, 0o755)
	_ = os.MkdirAll(filepath.Join(cliBrain, "conv-c", ".system_generated", "logs"), 0o755)
	_ = os.MkdirAll(cliConvs, 0o755)

	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-3 * time.Minute)
	t2 := now.Add(-2 * time.Minute)
	t3 := now.Add(-1 * time.Minute)

	// Desktop transcript with Orchestrator + SQLite gen_metadata (no WAL -> exercises immutable=1 on Windows).
	dLine := `{"created_at":"` + t1.Format(time.RFC3339) + `","model":"Orchestrator (Neon)","input_tokens":1000,"cache_read_tokens":4000,"output_tokens":500}` + "\n"
	_ = os.WriteFile(filepath.Join(deskBrain, "conv-d", ".system_generated", "logs", "transcript.jsonl"), []byte(dLine), 0o644)

	writeConvDB := func(path string, wal bool, blobs [][]byte) {
		rw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
		if err != nil {
			t.Fatal(err)
		}
		if wal {
			_, _ = rw.Exec("PRAGMA journal_mode=WAL;")
		}
		if _, err := rw.Exec("CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB);"); err != nil {
			rw.Close()
			t.Fatal(err)
		}
		for i, blob := range blobs {
			if _, err := rw.Exec("INSERT INTO gen_metadata VALUES (?, ?);", i, blob); err != nil {
				rw.Close()
				t.Fatal(err)
			}
		}
		rw.Close()
	}

	writeConvDB(filepath.Join(deskConvs, "conv-d.db"), false, [][]byte{
		buildSyntheticGenMetadataBlob(1000, 4000, 500, 120, 400, 2000, 1532, "Gemini 4 Neon (High)"),
	})

	// CLI transcript with WAL DB and 2 turns -> total 3 exact streaming replies across Desktop + CLI.
	cLines := "" +
		`{"created_at":"` + t2.Format(time.RFC3339) + `","model":"gemini-4-hydrogen-high","input_tokens":800,"cache_read_tokens":2000,"output_tokens":400}` + "\n" +
		`{"created_at":"` + t3.Format(time.RFC3339) + `","model":"gemini-4-hydrogen-high","input_tokens":900,"cache_read_tokens":3000,"output_tokens":600}` + "\n"
	_ = os.WriteFile(filepath.Join(cliBrain, "conv-c", ".system_generated", "logs", "transcript.jsonl"), []byte(cLines), 0o644)
	writeConvDB(filepath.Join(cliConvs, "conv-c.db"), true, [][]byte{
		buildSyntheticGenMetadataBlob(800, 2000, 400, 80, 600, 2000, 1525, "Gemini 4 Hydrogen (High)"),
		buildSyntheticGenMetadataBlob(900, 3000, 600, 150, 800, 3000, 1525, "Gemini 4 Hydrogen (High)"),
	})

	ledgerPath := filepath.Join(tmp, "ledger.json")
	idx := NewAGTranscriptIndexWithSources([]AGTranscriptSource{
		{BrainDir: deskBrain, ConversationsDir: deskConvs},
		{BrainDir: cliBrain, ConversationsDir: cliConvs},
		{BrainDir: filepath.Join(tmp, "missing-brain")},
	})
	idx.SetLedger(NewAGUsageLedger(ledgerPath))

	recs, convCount := idx.Refresh()
	idx.FlushLedger()
	if convCount != 2 || len(recs) != 3 {
		t.Fatalf("expected 2 conversations and 3 records across Desktop+CLI, got conv=%d len=%d", convCount, len(recs))
	}
	var sawDeskEnriched bool
	for _, r := range recs {
		if r.ConversationID == "conv-d" {
			sawDeskEnriched = true
			if r.Model != "Gemini 4 Neon (High)" || r.ThinkingTokens != 120 || r.TTFTMs != 400 || r.StreamingMs != 2000 {
				t.Fatalf("unexpected enriched desktop record: %+v", r)
			}
		}
	}
	if !sawDeskEnriched {
		t.Fatal("missing desktop conversation conv-d")
	}

	// Exact streaming speed check (>=3 exact replies -> token-weighted rate & AverageTTFTMs).
	spd := EstimateAGOutputSpeed(recs, now)
	// Total output = 500+400+600 = 1500, total ms = 2000+2000+3000 = 7000 -> 214.28 tok/s, avg TTFT = (400+600+800)/3 = 600ms
	if !spd.IsExact || spd.Recent5mTokPerSec == nil || math.Abs(*spd.Recent5mTokPerSec-(1500.0*1000.0/7000.0)) > 0.1 {
		t.Fatalf("unexpected exact streaming speed: %+v", spd)
	}
	if spd.AverageTTFTMs == nil || math.Abs(*spd.AverageTTFTMs-600.0) > 1e-6 {
		t.Fatalf("expected AverageTTFTMs=600, got %+v", spd.AverageTTFTMs)
	}

	// Monotonic short-scan truncation guard & k/f/s preservation on reload.
	ledger2 := NewAGUsageLedger(ledgerPath)
	shortMerged, _ := ledger2.MergeAndPersist(map[string][]AGTranscriptRecord{
		"conv-c": {
			{Timestamp: t2, Model: "Orchestrator", InputTokens: 800, CacheReadTokens: 2000, OutputTokens: 400},
		},
	}, now, false)
	var cliCount int
	for _, r := range shortMerged {
		if r.ConversationID == "conv-c" {
			cliCount++
			if cliCount == 1 && (r.Model != "gemini-4-hydrogen-high" || r.ThinkingTokens != 80 || r.StreamingMs != 2000) {
				t.Fatalf("expected turn 1 monotonic merge preserving Level 3 model & k/s, got %+v", r)
			}
			if cliCount == 2 && (r.Model != "gemini-4-hydrogen-high" || r.ThinkingTokens != 150 || r.StreamingMs != 3000) {
				t.Fatalf("expected turn 2 monotonic merge preserving Level 3 model & k/s, got %+v", r)
			}
		}
	}
	if cliCount != 2 {
		t.Fatalf("expected short-scan truncation guard to retain 2 conv-c entries, got %d", cliCount)
	}

	// Verify priced-model protection refuses unpriced candidate replacement.
	badRow := AGConversationGenMetadataRow{InputTokens: 1, CacheReadTokens: 0, OutputTokens: 1, ModelName: "Experimental-Mystery-9B"}
	if got := ResolveAGEnrichedModel("Orchestrator (Neon)", now, badRow); got != "Orchestrator (Neon)" {
		t.Fatalf("expected priced Orchestrator (Neon) protected from unpriced replacement, got %q", got)
	}
}
