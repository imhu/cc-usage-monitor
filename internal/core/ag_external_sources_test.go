package core

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseAGAgyArgumentsAndDiscovery(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	excl := []string{
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(home, ".gemini", "antigravity-cli"),
	}

	// 1. Default CLI (no dirs) -> nil
	if got := ParseAGAgyArguments([]string{"agy.exe", "acp"}, home, excl); got != nil {
		t.Fatalf("expected nil for default agy args, got %+v", got)
	}
	// 2. Empty flag -> nil
	if got := ParseAGAgyArguments([]string{"agy.exe", "--gemini-dir", ""}, home, excl); got != nil {
		t.Fatalf("expected nil for empty flag, got %+v", got)
	}
	// 3. T3 Code isolated root -> "T3 Code" / "t3code"
	t3Root := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "abc123")
	got := ParseAGAgyArguments([]string{"agy", "--gemini-dir=" + t3Root, "--app-data-dir", "antigravity-acp"}, home, excl)
	if got == nil || got.Label != "T3 Code" || got.DiscoveredBy != "t3code" ||
		!AGPathsEqual(got.RootPath, filepath.Join(t3Root, "antigravity-acp")) {
		t.Fatalf("unexpected T3 Code parse result: %+v", got)
	}
	// 4. Last occurrence wins & default built-in excluded
	if got := ParseAGAgyArguments([]string{"agy", "--gemini-dir", t3Root, "--gemini-dir", filepath.Join(home, ".gemini"), "--app-data-dir", "antigravity"}, home, excl); got != nil {
		t.Fatalf("expected built-in root excluded, got %+v", got)
	}
	// 5. DiscoverKnownAGSources scans T3 Code dirs cleanly
	acpDir := filepath.Join(t3Root, "antigravity-acp")
	trDir := filepath.Join(acpDir, "brain", "conv-1", ".system_generated", "logs")
	_ = os.MkdirAll(trDir, 0o755)
	_ = os.WriteFile(filepath.Join(trDir, "transcript.jsonl"), []byte(`{"created_at":"2026-12-12T10:00:00Z","model":"gemini-4-neon-high","input_tokens":10,"output_tokens":5}`+"\n"), 0o644)
	known := DiscoverKnownAGSources(home, excl)
	if len(known) != 1 || known[0].Label != "T3 Code" || known[0].TranscriptCount != 1 {
		t.Fatalf("unexpected DiscoverKnownAGSources: %+v", known)
	}
}

func TestInspectAGDirectoryStates(t *testing.T) {
	tmp := t.TempDir()

	// 1. Not data directory
	emptyDir := filepath.Join(tmp, "empty")
	_ = os.MkdirAll(emptyDir, 0o755)
	res1 := InspectAGDirectory(emptyDir, nil)
	if res1.Kind != AGInspectNotDataDirectory {
		t.Fatalf("expected AGInspectNotDataDirectory, got %+v", res1)
	}

	// 2. Empty valid structure (has brain + conversations/, 0 transcripts)
	emptyStruct := filepath.Join(tmp, "paseo", "custom-acp")
	_ = os.MkdirAll(filepath.Join(emptyStruct, "brain"), 0o755)
	_ = os.MkdirAll(filepath.Join(emptyStruct, "conversations"), 0o755)
	res2 := InspectAGDirectory(emptyStruct, nil)
	if res2.Kind != AGInspectFoundEmptyStructure || len(res2.Candidates) != 1 || res2.Candidates[0].Label != "custom-acp" {
		t.Fatalf("expected AGInspectFoundEmptyStructure, got %+v", res2)
	}

	// 3. Brain lift when user picks brain/ directly with transcript data
	trPath := filepath.Join(emptyStruct, "brain", "c1", ".system_generated", "logs", "transcript.jsonl")
	_ = os.MkdirAll(filepath.Dir(trPath), 0o755)
	_ = os.WriteFile(trPath, []byte(`{"created_at":"2026-12-12T10:00:00Z","output_tokens":1}`+"\n"), 0o644)
	res3 := InspectAGDirectory(filepath.Join(emptyStruct, "brain"), nil)
	if res3.Kind != AGInspectFoundWithData || len(res3.Candidates) != 1 || res3.Candidates[0].TranscriptCount != 1 {
		t.Fatalf("expected brain lift FoundWithData, got %+v", res3)
	}

	// 4. ScanLimitReached via depth cap
	deep := filepath.Join(tmp, "d1", "d2", "d3")
	_ = os.MkdirAll(deep, 0o755)
	res4 := inspectAGDirectoryBounded(tmp, nil, 1, 10)
	if res4.Kind != AGInspectScanLimitReached || !res4.HitLimit {
		t.Fatalf("expected AGInspectScanLimitReached with depth=1, got %+v", res4)
	}
}

func TestAGExternalSourceStoreAndNonDestructiveAttribution(t *testing.T) {
	tmp := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)

	extRoot := filepath.Join(tmp, "ext-t3")
	extLogs := filepath.Join(extRoot, "brain", "ext-c1", ".system_generated", "logs")
	deskRoot := filepath.Join(tmp, "desk")
	deskLogs := filepath.Join(deskRoot, "brain", "desk-c1", ".system_generated", "logs")
	_ = os.MkdirAll(extLogs, 0o755)
	_ = os.MkdirAll(deskLogs, 0o755)

	line := `{"created_at":"` + now.Add(-time.Minute).Format(time.RFC3339) + `","model":"gemini-4-neon-xhigh","input_tokens":1000,"cache_read_tokens":2000,"output_tokens":200}` + "\n"
	_ = os.WriteFile(filepath.Join(extLogs, "transcript.jsonl"), []byte(line), 0o644)
	_ = os.WriteFile(filepath.Join(deskLogs, "transcript.jsonl"), []byte(line), 0o644)

	storePath := filepath.Join(tmp, "usage-monitor-sources-v1.json")
	extStore := NewAGExternalSourceStore(storePath, []string{deskRoot})
	added := extStore.RegisterDiscovered(extRoot, "T3 Code", "t3code", now)
	if added == nil || added.IncludeInQuotaCalibration {
		t.Fatalf("expected discovered external source with calibration=false, got %+v", added)
	}

	// Setup multi-source index + ledger + attribution
	ledger := NewAGUsageLedger(filepath.Join(tmp, "ledger.json"))
	attrStore := NewAGSourceAttributionStore(filepath.Join(tmp, "attribution.json"))
	idx := NewAGTranscriptIndexWithSources([]AGTranscriptSource{
		{BrainDir: filepath.Join(deskRoot, "brain"), ConversationsDir: filepath.Join(deskRoot, "conversations"), SourceID: "desktop", SourceKind: AGSourceDesktop, IncludeInQuotaCalibration: true},
		{BrainDir: added.BrainDir(), ConversationsDir: added.ConversationsDir(), SourceID: added.ID, SourceKind: AGSourceExternal, DisplayLabel: added.Label, IncludeInQuotaCalibration: false},
	})
	idx.SetLedger(ledger)
	idx.SetAttributionStore(attrStore)

	out1 := idx.RefreshDetailed()
	if out1.ConversationCount != 2 || len(out1.Records) != 2 || len(out1.CalibrationEligibleRecords) != 1 {
		t.Fatalf("expected 2 visible records & 1 calibration-eligible record, got conv=%d vis=%d cal=%d",
			out1.ConversationCount, len(out1.Records), len(out1.CalibrationEligibleRecords))
	}

	// Disable external source -> hidden from visible & count immediately, but archived in ledger!
	if !extStore.SetEnabled(added.ID, false, now) {
		t.Fatal("expected SetEnabled(false) true")
	}
	idx.SetSources([]AGTranscriptSource{
		{BrainDir: filepath.Join(deskRoot, "brain"), ConversationsDir: filepath.Join(deskRoot, "conversations"), SourceID: "desktop", SourceKind: AGSourceDesktop, IncludeInQuotaCalibration: true},
	})
	out2 := idx.RefreshDetailed()
	if out2.ConversationCount != 1 || len(out2.Records) != 1 || out2.Records[0].ConversationID != "desk-c1" {
		t.Fatalf("expected external record hidden while disabled, got conv=%d recs=%+v", out2.ConversationCount, out2.Records)
	}

	// Re-enable with calibration=true -> restored from ledger & counted in calibration
	if !extStore.SetEnabled(added.ID, true, now) || !extStore.SetIncludeInCalibration(added.ID, true, now) {
		t.Fatal("expected re-enable & calibration toggle true")
	}
	idx.SetSources([]AGTranscriptSource{
		{BrainDir: filepath.Join(deskRoot, "brain"), ConversationsDir: filepath.Join(deskRoot, "conversations"), SourceID: "desktop", SourceKind: AGSourceDesktop, IncludeInQuotaCalibration: true},
		{BrainDir: added.BrainDir(), ConversationsDir: added.ConversationsDir(), SourceID: added.ID, SourceKind: AGSourceExternal, DisplayLabel: "T3 Work", IncludeInQuotaCalibration: true},
	})
	out3 := idx.RefreshDetailed()
	if out3.ConversationCount != 2 || len(out3.Records) != 2 || len(out3.CalibrationEligibleRecords) != 2 {
		t.Fatalf("expected restored 2 visible & 2 cal records, got conv=%d vis=%d cal=%d",
			out3.ConversationCount, len(out3.Records), len(out3.CalibrationEligibleRecords))
	}
	if out3.SourcesByConversationID["ext-c1"].Label != "T3 Work" {
		t.Fatalf("expected live label overlay 'T3 Work', got %+v", out3.SourcesByConversationID["ext-c1"])
	}

	// Remove with suppressRediscovery -> ignoredPaths blocks silent rediscovery, manual re-add clears ignore & restores
	if !extStore.Remove(added.ID, true, now) {
		t.Fatal("expected Remove true")
	}
	if redisc := extStore.RegisterDiscovered(extRoot, "T3 Code", "t3code", now); redisc != nil {
		t.Fatalf("expected ignored path suppressed from RegisterDiscovered, got %+v", redisc)
	}
	resAdd, react, err := extStore.AddOrUpdateManual(extRoot, "T3 Restored", false, now)
	if err != nil || resAdd != AGManualSourceAdded || react == nil || react.ID != added.ID {
		t.Fatalf("unexpected AddOrUpdateManual result=%v entry=%+v err=%v", resAdd, react, err)
	}
}
