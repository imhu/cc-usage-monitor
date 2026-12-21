package core

import (
	"database/sql"
	"encoding/binary"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func encodeTestProtoStringField(fieldNum uint64, s string) []byte {
	key := (fieldNum << 3) | 2
	buf := make([]byte, 0, 2+len(s)+10)
	buf = binary.AppendUvarint(buf, key)
	buf = binary.AppendUvarint(buf, uint64(len(s)))
	buf = append(buf, s...)
	return buf
}

func TestAGSessionV064MirroredCLITitlesAndDerivedParent(t *testing.T) {
	tmp := t.TempDir()
	deskDB := filepath.Join(tmp, "desktop.db")
	cliDB := filepath.Join(tmp, "cli.db")

	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)

	createDB := func(path string, withSource bool, rows [][8]any) {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		schema := `CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT,
			status TEXT,
			killed INTEGER,
			nesting_depth INTEGER,
			parent_conversation_id TEXT,
			last_modified_time TEXT`
		if withSource {
			schema += `, source TEXT`
		}
		schema += `);`
		if _, err := db.Exec(schema); err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if withSource {
				if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?,?,?,?,?,?,?,?)`, r[:]...); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?,?,?,?,?,?,?)`, r[:7]...); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	createDB(deskDB, true, [][8]any{
		{"desk-live", "Desktop Active", "CASCADE_RUN_STATUS_RUNNING", 0, 0, "", nowStr, "CORTEX_TRAJECTORY_SOURCE_DESKTOP"},
		{"cli-mirror", "CLI Mirrored", "CASCADE_RUN_STATUS_RUNNING", 0, 0, "", nowStr, "CORTEX_TRAJECTORY_SOURCE_CLI"},
		{"idle-1", "Old Idle Chat", "CASCADE_RUN_STATUS_IDLE", 0, 0, "", now.Add(-48 * time.Hour).Format(time.RFC3339), "CORTEX_TRAJECTORY_SOURCE_DESKTOP"},
	})
	createDB(cliDB, false, [][8]any{
		{"cli-live", "CLI Real", "CASCADE_RUN_STATUS_RUNNING", 0, 0, "", nowStr, ""},
	})

	det := NewAGRunningAgentDetector()
	sum := det.DetectMulti([]string{deskDB}, cliDB, true, true, nil, now)
	if sum.DesktopCount() != 1 || sum.DesktopAgents[0].ID != "desk-live" {
		t.Fatalf("expected mirrored CLI excluded from desktop count, got %+v", sum.DesktopAgents)
	}
	if sum.CLICount() != 1 || sum.CLIAgents[0].ID != "cli-live" {
		t.Fatalf("expected 1 CLI agent, got %+v", sum.CLIAgents)
	}

	titles := det.LoadKnownTitles([]string{deskDB}, cliDB, nil)
	if titles["idle-1"] != "Old Idle Chat" || titles["desk-live"] != "Desktop Active" || titles["cli-live"] != "CLI Real" {
		t.Fatalf("unexpected known titles: %+v", titles)
	}

	// Test type-22 derived parent decoding & merging
	parentUUID := "11111111-2222-3333-4444-555555555555"
	if got := DecodeAGDerivedParentCascadeID(encodeTestProtoStringField(6, parentUUID)); got != parentUUID {
		t.Fatalf("expected %s, got %q", parentUUID, got)
	}
	if got := DecodeAGDerivedParentCascadeID(encodeTestProtoStringField(6, "not-a-uuid")); got != "" {
		t.Fatalf("expected invalid UUID rejected, got %q", got)
	}

	convDB := filepath.Join(tmp, "derived.db")
	db, err := sql.Open("sqlite", convDB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE gen_metadata (idx INTEGER, data BLOB);
		CREATE TABLE trajectory_meta (trajectory_type INTEGER);
		CREATE TABLE parent_references (idx INTEGER, data BLOB);
		INSERT INTO trajectory_meta VALUES (22);
	`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO parent_references VALUES (0, ?)`, encodeTestProtoStringField(6, parentUUID)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	_, derivedParent, _, transient := ReadAGConversationGenMetadataWithParent(convDB, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	if transient || derivedParent != parentUUID {
		t.Fatalf("expected derivedParent=%s transient=false, got %q / %v", parentUUID, derivedParent, transient)
	}

	merged := MergeAGDerivedParentRows(
		[]AGRawTopologyRow{
			{ConversationID: "child-empty", ParentConversationID: "", NestingDepth: 0},
			{ConversationID: "child-keep", ParentConversationID: "existing-parent", NestingDepth: 1},
		},
		map[string]string{
			"child-empty": parentUUID,
			"child-keep":  parentUUID,
			"child-new":   parentUUID,
		},
	)
	byID := map[string]AGRawTopologyRow{}
	for _, r := range merged {
		byID[r.ConversationID] = r
	}
	if byID["child-empty"].ParentConversationID != parentUUID || byID["child-empty"].NestingDepth != 1 {
		t.Fatalf("expected child-empty backfilled, got %+v", byID["child-empty"])
	}
	if byID["child-keep"].ParentConversationID != "existing-parent" {
		t.Fatalf("expected existing non-empty parent preserved, got %+v", byID["child-keep"])
	}
	if byID["child-new"].ParentConversationID != parentUUID || byID["child-new"].NestingDepth != 1 {
		t.Fatalf("expected child-new appended, got %+v", byID["child-new"])
	}
}

func TestClassifyAGCLIRunnerPrivacySafe(t *testing.T) {
	// Script invocation + headless prompt must never leak prompt text.
	res := ClassifyAGCLIRunner(
		[]string{"agy.exe", "-p", "SECRET_PROMPT_TEXT"},
		[]AGAncestorProcess{
			{ExeName: "node.exe", Arguments: []string{"node.exe", `C:\tools\task-review.mjs`, "--secret-flag"}},
			{ExeName: "WindowsTerminal.exe"},
		},
	)
	if !res.IsHeadless || res.CallerLabel != "CLI · task-review" {
		t.Fatalf("unexpected script runner classification: %+v", res)
	}

	// Interactive invocation from VS Code
	res2 := ClassifyAGCLIRunner(
		[]string{"agy.exe"},
		[]AGAncestorProcess{
			{ExeName: "pwsh.exe", Arguments: []string{"pwsh.exe"}},
			{ExeName: "Code.exe"},
		},
	)
	if res2.IsHeadless || res2.CallerLabel != "VS Code" {
		t.Fatalf("unexpected host classification: %+v", res2)
	}
}
