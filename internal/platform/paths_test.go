package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeGlobalConfigFilesIsolation(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "custom-claude")
	files := ClaudeGlobalConfigFiles(custom)
	if len(files) != 1 {
		t.Fatalf("expected only 1 config file for custom dir, got %v", files)
	}
	want := filepath.Join(custom, ".claude.json")
	if !strings.EqualFold(files[0], want) {
		t.Fatalf("expected %q, got %q", want, files[0])
	}
}

func TestWin32ProcessCommandLineAndAGPaths(t *testing.T) {
	cmdLine := processCommandLine(uint32(os.Getpid()))
	args := splitWin32CommandLine(cmdLine)
	if len(args) == 0 {
		t.Fatalf("expected non-empty command line args for current pid, got %q", cmdLine)
	}
	dbPaths := AGDesktopSummaryDBPaths("")
	if len(dbPaths) == 0 {
		t.Fatal("expected at least 1 desktop summary DB path")
	}
	if ex := AGDefaultExcludedRoots(""); len(ex) != 2 {
		t.Fatalf("expected 2 excluded default roots, got %v", ex)
	}
}
