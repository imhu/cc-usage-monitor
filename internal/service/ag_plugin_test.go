package service

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ccmonitor/internal/core"
)

func buildTestPluginZip(t *testing.T, ver string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := map[string]string{
		"antigravity-usage-monitor/plugin.json":     fmt.Sprintf(`{"name":"antigravity-usage-monitor","version":%q}`, ver),
		"antigravity-usage-monitor/mcp_config.json": `{"mcpServers":{}}`,
		"antigravity-usage-monitor/dist/server.mjs": `console.log("ok");`,
		"antigravity-usage-monitor/dist/app.html":   `<html></html>`,
	}
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestAGPluginInstallVerifyAndUninstall(t *testing.T) {
	zipBytes, zipHash := buildTestPluginZip(t, "0.2.1")
	const assetName = "AntigravityUsageMonitor-Plugin-0.2.1.zip"

	var srv *httptest.Server
	serveBadHash := false
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			fmt.Fprintf(w, `{
				"tag_name":"v0.2.1",
				"assets":[
					{"name":"%s","browser_download_url":"%s/plugin.zip","size":%d},
					{"name":"SHA256SUMS.txt","browser_download_url":"%s/sums.txt","size":128}
				]
			}`, assetName, srv.URL, len(zipBytes), srv.URL)
		case "/plugin.zip":
			_, _ = w.Write(zipBytes)
		case "/sums.txt":
			h := zipHash
			if serveBadHash {
				h = stringsRepeatZero64()
			}
			fmt.Fprintf(w, "%s  %s\n", h, assetName)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	pluginsRoot := filepath.Join(tmp, "plugins")
	siblingPlugin := filepath.Join(pluginsRoot, "other-plugin", "marker.txt")
	_ = os.MkdirAll(filepath.Dir(siblingPlugin), 0o755)
	_ = os.WriteFile(siblingPlugin, []byte("keep"), 0o644)

	installDir := filepath.Join(pluginsRoot, "antigravity-usage-monitor")
	s := &Store{
		dataDir:             tmp,
		prefsPath:           filepath.Join(tmp, "prefs.json"),
		statePath:           filepath.Join(tmp, "state.json"),
		prefs:               core.DefaultPreferences(),
		index:               core.NewUsageIndex(),
		pstate:              persistedState{Budget: core.NewRequestBudget(time.Now())},
		agPluginAPIURL:      srv.URL + "/latest",
		agPluginDirOverride: installDir,
	}

	// 1. Bad SHA256 must fail closed and leave installDir absent.
	serveBadHash = true
	s.runInstallOrUpdateAGPlugin()
	st := s.ViewState()
	if st.AGPlugin.Status != AGPluginError || st.AGPlugin.Installed {
		t.Fatalf("expected SHA256 mismatch fail-closed error, got %+v", st.AGPlugin)
	}
	if _, err := os.Stat(installDir); !os.IsNotExist(err) {
		t.Fatalf("expected installDir absent on bad hash, got err=%v", err)
	}

	// 2. Valid SHA256 installs cleanly and detects version 0.2.1.
	serveBadHash = false
	s.runInstallOrUpdateAGPlugin()
	st = s.ViewState()
	if st.AGPlugin.Status != AGPluginDone || !st.AGPlugin.Installed || st.AGPlugin.InstalledVersion != "0.2.1" {
		t.Fatalf("expected plugin v0.2.1 installed, got %+v", st.AGPlugin)
	}

	// 2b. Verify RewriteAGPluginMCPNodeCommand & ReadAGPluginConfiguredNode broken-path detection.
	fakeNode := filepath.Join(tmp, "node.exe")
	_ = os.WriteFile(fakeNode, []byte("exe"), 0o755)
	_ = os.WriteFile(filepath.Join(installDir, "mcp_config.json"), []byte(`{"mcpServers":{"ag":{"command":"node"}}}`), 0o644)
	if err := core.RewriteAGPluginMCPNodeCommand(installDir, fakeNode); err != nil {
		t.Fatalf("RewriteAGPluginMCPNodeCommand failed: %v", err)
	}
	if cmd, broken := core.ReadAGPluginConfiguredNode(installDir); cmd != fakeNode || broken {
		t.Fatalf("expected valid configured node %q, got cmd=%q broken=%v", fakeNode, cmd, broken)
	}
	_ = os.Remove(fakeNode)
	if cmd, broken := core.ReadAGPluginConfiguredNode(installDir); cmd != fakeNode || !broken {
		t.Fatalf("expected broken configured node after removal, got cmd=%q broken=%v", cmd, broken)
	}

	// 3. Uninstall removes target plugin while preserving sibling plugins.
	s.runUninstallAGPlugin()
	st = s.ViewState()
	if st.AGPlugin.Status != AGPluginDone || st.AGPlugin.Installed {
		t.Fatalf("expected plugin uninstalled cleanly, got %+v", st.AGPlugin)
	}
	if got, err := os.ReadFile(siblingPlugin); err != nil || string(got) != "keep" {
		t.Fatalf("expected sibling plugin preserved, got %q err=%v", string(got), err)
	}
}

func stringsRepeatZero64() string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = '0'
	}
	return string(b)
}
