package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	AGPluginAPIURL      = "https://api.github.com/repos/cassianpan/antigravity-usage-monitor/releases/latest"
	AGPluginReleasesURL = "https://github.com/cassianpan/antigravity-usage-monitor/releases/latest"
)

type AGPluginReleaseInfo struct {
	TagName      string
	Version      string
	HTMLURL      string
	AssetName    string
	AssetURL     string
	AssetSize    int64
	ChecksumsURL string
}

// ParseAGPluginRelease extracts the cross-platform plugin archive
// (`AntigravityUsageMonitor-Plugin-<ver>.zip`) and `SHA256SUMS.txt` from a GitHub Release JSON payload.
func ParseAGPluginRelease(data []byte) (*AGPluginReleaseInfo, error) {
	var raw struct {
		TagName    string `json:"tag_name"`
		HTMLURL    string `json:"html_url"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Size               int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse plugin release: %w", err)
	}
	if raw.Draft || raw.Prerelease {
		return nil, fmt.Errorf("release %q is draft or prerelease", raw.TagName)
	}
	ver := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(raw.TagName), "v"), "V")
	if _, _, _, ok := ParseSemver(ver); !ok {
		return nil, fmt.Errorf("invalid release tag %q", raw.TagName)
	}
	info := &AGPluginReleaseInfo{
		TagName: raw.TagName,
		Version: ver,
		HTMLURL: raw.HTMLURL,
	}
	if info.HTMLURL == "" {
		info.HTMLURL = AGPluginReleasesURL
	}
	for _, a := range raw.Assets {
		lower := strings.ToLower(strings.TrimSpace(a.Name))
		if strings.HasPrefix(lower, "antigravityusagemonitor-plugin-") && strings.HasSuffix(lower, ".zip") && info.AssetURL == "" {
			info.AssetName = a.Name
			info.AssetURL = a.BrowserDownloadURL
			info.AssetSize = a.Size
		} else if lower == "sha256sums.txt" && info.ChecksumsURL == "" {
			info.ChecksumsURL = a.BrowserDownloadURL
		}
	}
	if info.AssetURL == "" {
		return nil, fmt.Errorf("plugin zip asset not found in release %s", raw.TagName)
	}
	return info, nil
}

// ReadInstalledAGPlugin verifies the required plugin files exist inside installDir
// (rejecting symlinks) and returns the installed SemVer string from plugin.json.
func ReadInstalledAGPlugin(installDir string) (version string, installed bool) {
	if strings.TrimSpace(installDir) == "" {
		return "", false
	}
	if info, err := os.Lstat(installDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	required := []string{
		"plugin.json",
		"mcp_config.json",
		filepath.Join("dist", "server.mjs"),
		filepath.Join("dist", "app.html"),
	}
	for _, rel := range required {
		p := filepath.Join(installDir, rel)
		st, err := os.Lstat(p)
		if err != nil || st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
	}
	raw, err := os.ReadFile(filepath.Join(installDir, "plugin.json"))
	if err != nil {
		return "", false
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", false
	}
	return strings.TrimSpace(manifest.Version), true
}

func isRegularExecutableNodeFile(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	info, err := os.Lstat(p)
	if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return true
}

func probeNodeBinary(bin string) (raw string, maj, min, pat int, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	setHiddenCmdAttrs(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", 0, 0, 0, false
	}
	raw = strings.TrimSpace(string(out))
	clean := strings.TrimPrefix(strings.TrimPrefix(raw, "v"), "V")
	mj, mn, pt, parsed := ParseSemver(clean)
	if !parsed || mj <= 0 {
		return raw, 0, 0, 0, false
	}
	return raw, mj, mn, pt, true
}

func nodeCandidatePaths() []string {
	var raw []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" {
			raw = append(raw, p)
		}
	}
	addGlob := func(pattern string) {
		matches, err := filepath.Glob(pattern)
		if err == nil {
			sort.Strings(matches)
			for _, m := range matches {
				add(m)
			}
		}
	}

	if lp, err := exec.LookPath("node"); err == nil {
		add(lp)
	}

	if pf := strings.TrimSpace(os.Getenv("ProgramFiles")); pf != "" {
		add(filepath.Join(pf, "nodejs", "node.exe"))
	}
	if pf86 := strings.TrimSpace(os.Getenv("ProgramFiles(x86)")); pf86 != "" {
		add(filepath.Join(pf86, "nodejs", "node.exe"))
	}
	add(`C:\Program Files\nodejs\node.exe`)

	if localApp := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localApp != "" {
		add(filepath.Join(localApp, "Programs", "nodejs", "node.exe"))
		addGlob(filepath.Join(localApp, "fnm", "node-versions", "*", "installation", "node.exe"))
		addGlob(filepath.Join(localApp, "mise", "installs", "node", "*", "node.exe"))
		addGlob(filepath.Join(localApp, "mise", "installs", "node", "*", "bin", "node.exe"))
		addGlob(filepath.Join(localApp, "nvm", "v*", "node.exe"))
		addGlob(filepath.Join(localApp, "Volta", "tools", "image", "node", "*", "node.exe"))
	}
	if roaming := strings.TrimSpace(os.Getenv("APPDATA")); roaming != "" {
		addGlob(filepath.Join(roaming, "fnm", "node-versions", "*", "installation", "node.exe"))
		addGlob(filepath.Join(roaming, "nvm", "v*", "node.exe"))
	}
	if nvmHome := strings.TrimSpace(os.Getenv("NVM_HOME")); nvmHome != "" {
		addGlob(filepath.Join(nvmHome, "v*", "node.exe"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		addGlob(filepath.Join(home, ".local", "share", "fnm", "node-versions", "*", "installation", "node.exe"))
		addGlob(filepath.Join(home, ".local", "share", "mise", "installs", "node", "*", "bin", "node.exe"))
		addGlob(filepath.Join(home, ".volta", "tools", "image", "node", "*", "node.exe"))
		add(filepath.Join(home, "scoop", "apps", "nodejs", "current", "node.exe"))
		add(filepath.Join(home, "scoop", "apps", "nodejs-lts", "current", "node.exe"))
	}

	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		cleaned := filepath.Clean(p)
		lower := strings.ToLower(cleaned)
		if strings.Contains(lower, "fnm_multishells") {
			continue
		}
		if !isRegularExecutableNodeFile(cleaned) {
			continue
		}
		if seen[lower] {
			continue
		}
		seen[lower] = true
		out = append(out, cleaned)
	}
	return out
}

// LocateNodeBinary probes PATH plus common Windows Node.js managers (fnm, mise, nvm-windows,
// Volta, Scoop, standard installers), picking the highest SemVer Node >= 20 cleanly.
func LocateNodeBinary() (binPath, rawVer string, major int, ok bool) {
	type cand struct {
		path string
		raw  string
		maj  int
		min  int
		pat  int
	}
	var found []cand
	for _, p := range nodeCandidatePaths() {
		raw, mj, mn, pt, valid := probeNodeBinary(p)
		if valid {
			found = append(found, cand{path: p, raw: raw, maj: mj, min: mn, pat: pt})
		}
	}
	if len(found) == 0 {
		return "", "", 0, false
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].maj != found[j].maj {
			return found[i].maj > found[j].maj
		}
		if found[i].min != found[j].min {
			return found[i].min > found[j].min
		}
		return found[i].pat > found[j].pat
	})
	for _, c := range found {
		if c.maj >= 20 {
			return c.path, c.raw, c.maj, true
		}
	}
	return found[0].path, found[0].raw, found[0].maj, true
}

// DetectNodeVersion returns the detected Node.js version string and major version.
func DetectNodeVersion() (raw string, major int, ok bool) {
	_, raw, major, ok = LocateNodeBinary()
	return raw, major, ok
}

func isNodeCommandName(cmd string) bool {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(trimmed, `\`, `/`)))
	return base == "node" || base == "node.exe"
}

func extractMCPCommandFromMap(root map[string]any) (string, bool) {
	if cmd, ok := root["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		return strings.TrimSpace(cmd), true
	}
	if servers, ok := root["mcpServers"].(map[string]any); ok {
		for _, rawEntry := range servers {
			if entry, ok := rawEntry.(map[string]any); ok {
				if cmd, ok := entry["command"].(string); ok && strings.TrimSpace(cmd) != "" {
					return strings.TrimSpace(cmd), true
				}
			}
		}
	}
	return "", false
}

// ReadAGPluginConfiguredNode inspects mcp_config.json inside pluginDir and reports whether an
// injected explicit Node executable path has gone missing or broken.
func ReadAGPluginConfiguredNode(pluginDir string) (cmd string, broken bool) {
	cfgPath := filepath.Join(pluginDir, "mcp_config.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return "", false
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", false
	}
	c, ok := extractMCPCommandFromMap(doc)
	if !ok {
		return "", false
	}
	if filepath.IsAbs(c) {
		return c, !isRegularExecutableNodeFile(c)
	}
	return c, false
}

// RewriteAGPluginMCPNodeCommand injects a stable absolute Node.js binary path into mcp_config.json
// inside pluginDir so GUI hosts without shell fnm/nvm/mise PATH can spawn the MCP server reliably.
func RewriteAGPluginMCPNodeCommand(pluginDir, nodePath string) error {
	nodePath = strings.TrimSpace(nodePath)
	if nodePath == "" || !isRegularExecutableNodeFile(nodePath) {
		return errors.New("invalid node executable path")
	}
	cfgPath := filepath.Join(pluginDir, "mcp_config.json")
	info, err := os.Lstat(cfgPath)
	if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("unsafe mcp_config.json: %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	changed := false
	if cur, ok := doc["command"].(string); ok && isNodeCommandName(cur) {
		doc["command"] = nodePath
		changed = true
	}
	if servers, ok := doc["mcpServers"].(map[string]any); ok {
		for k, rawEntry := range servers {
			if entry, ok := rawEntry.(map[string]any); ok {
				if cur, ok := entry["command"].(string); ok && isNodeCommandName(cur) {
					entry["command"] = nodePath
					servers[k] = entry
					changed = true
				}
			}
		}
	}
	if !changed {
		return nil
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return writeAtomicCoreFile(cfgPath, out, 0o644)
}

type AGPluginReloadKind int

const (
	AGPluginReloaded AGPluginReloadKind = iota
	AGPluginEnabled
	AGPluginSkippedDisabled
	AGPluginCLIUnavailable
	AGPluginDisabledPendingReenable
	AGPluginReloadFailed
)

type AGPluginReloadResult struct {
	Kind   AGPluginReloadKind
	Detail string
}

type agCLIExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

type agCLIRunnerFunc func(binPath string, args []string, timeout time.Duration) agCLIExecResult

type limitedCaptureBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (l *limitedCaptureBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if l.limit <= 0 {
		l.truncated = true
		return origLen, nil
	}
	rem := l.limit - l.buf.Len()
	if rem <= 0 {
		l.truncated = true
		return origLen, nil
	}
	if len(p) > rem {
		l.buf.Write(p[:rem])
		l.truncated = true
		return origLen, nil
	}
	l.buf.Write(p)
	return origLen, nil
}

func runAGCLICommandDefault(binPath string, args []string, timeout time.Duration) agCLIExecResult {
	if timeout < 200*time.Millisecond {
		timeout = 200 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath, args...)
	setHiddenCmdAttrs(cmd)
	cmd.Stdin = nil
	const maxCap = 1 << 20 // 1 MiB
	stdout := &limitedCaptureBuffer{limit: maxCap}
	stderr := &limitedCaptureBuffer{limit: maxCap}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	code := 0
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			code = -1
			if strings.TrimSpace(stderr.buf.String()) == "" {
				return agCLIExecResult{
					ExitCode: -1,
					Stdout:   stdout.buf.String(),
					Stderr:   fmt.Sprintf("timed out after %.1fs", timeout.Seconds()),
				}
			}
		} else if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = -1
			if strings.TrimSpace(stderr.buf.String()) == "" {
				return agCLIExecResult{
					ExitCode: -1,
					Stdout:   stdout.buf.String(),
					Stderr:   err.Error(),
				}
			}
		}
	}
	return agCLIExecResult{
		ExitCode: code,
		Stdout:   stdout.buf.String(),
		Stderr:   stderr.buf.String(),
	}
}

func formatAGCLIError(res agCLIExecResult) string {
	if s := strings.TrimSpace(res.Stderr); s != "" {
		return s
	}
	if s := strings.TrimSpace(res.Stdout); s != "" {
		return s
	}
	return fmt.Sprintf("exit code %d", res.ExitCode)
}

// ReloadAGPluginViaCLI triggers Antigravity's built-in `agy plugin` CLI hot-reload flow after
// installing or updating the sidebar plugin files, preserving disabled user state cleanly.
func ReloadAGPluginViaCLI(agyPath, pluginName string, wasInstalled bool, pause time.Duration) AGPluginReloadResult {
	return reloadAGPluginViaCLIWithRunner(agyPath, pluginName, wasInstalled, pause, runAGCLICommandDefault, time.Sleep)
}

func reloadAGPluginViaCLIWithRunner(
	agyPath, pluginName string,
	wasInstalled bool,
	pause time.Duration,
	run agCLIRunnerFunc,
	sleepFn func(time.Duration),
) AGPluginReloadResult {
	name := strings.TrimSpace(pluginName)
	if name == "" || name == "/" || name == "." || name == ".." {
		return AGPluginReloadResult{Kind: AGPluginReloadFailed, Detail: fmt.Sprintf("invalid plugin name %q", pluginName)}
	}
	bin := strings.TrimSpace(agyPath)
	if bin == "" {
		return AGPluginReloadResult{Kind: AGPluginCLIUnavailable}
	}
	if run == nil {
		run = runAGCLICommandDefault
	}
	if sleepFn == nil {
		sleepFn = time.Sleep
	}

	if !wasInstalled {
		res := run(bin, []string{"plugin", "enable", name}, 10*time.Second)
		if res.ExitCode == 0 {
			return AGPluginReloadResult{Kind: AGPluginEnabled}
		}
		return AGPluginReloadResult{Kind: AGPluginReloadFailed, Detail: formatAGCLIError(res)}
	}

	// Step 1: Query plugin enabled state via `agy plugin list --json`.
	listRes := run(bin, []string{"plugin", "list", "--json"}, 8*time.Second)
	if listRes.ExitCode != 0 {
		return AGPluginReloadResult{Kind: AGPluginReloadFailed, Detail: "list failed: " + formatAGCLIError(listRes)}
	}
	rawList := strings.TrimSpace(listRes.Stdout)
	if rawList == "" {
		return AGPluginReloadResult{Kind: AGPluginReloadFailed, Detail: "invalid plugin list JSON"}
	}
	var entries []struct {
		Name    string `json:"name"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.Unmarshal([]byte(rawList), &entries); err != nil {
		return AGPluginReloadResult{Kind: AGPluginReloadFailed, Detail: "invalid plugin list JSON"}
	}
	var targetEnabled *bool
	for _, e := range entries {
		if e.Name == name && e.Enabled != nil {
			targetEnabled = e.Enabled
			break
		}
	}
	if targetEnabled == nil {
		return AGPluginReloadResult{Kind: AGPluginReloadFailed, Detail: "plugin status unavailable"}
	}
	if !*targetEnabled {
		return AGPluginReloadResult{Kind: AGPluginSkippedDisabled}
	}

	// Step 2: Disable existing enabled plugin (with safety re-enable if disable fails).
	disRes := run(bin, []string{"plugin", "disable", name}, 10*time.Second)
	if disRes.ExitCode != 0 {
		safeRes := run(bin, []string{"plugin", "enable", name}, 10*time.Second)
		if safeRes.ExitCode != 0 {
			return AGPluginReloadResult{Kind: AGPluginDisabledPendingReenable, Detail: formatAGCLIError(safeRes)}
		}
		return AGPluginReloadResult{Kind: AGPluginReloadFailed, Detail: "disable failed: " + formatAGCLIError(disRes)}
	}

	// Step 3: Short settle pause.
	if pause > 0 {
		sleepFn(pause)
	}

	// Step 4: Enable + 1 bounded retry.
	enRes := run(bin, []string{"plugin", "enable", name}, 10*time.Second)
	if enRes.ExitCode == 0 {
		return AGPluginReloadResult{Kind: AGPluginReloaded}
	}
	if pause > 0 {
		retryPause := min(500*time.Millisecond, pause)
		if retryPause > 0 {
			sleepFn(retryPause)
		}
	}
	retryRes := run(bin, []string{"plugin", "enable", name}, 10*time.Second)
	if retryRes.ExitCode == 0 {
		return AGPluginReloadResult{Kind: AGPluginReloaded}
	}
	return AGPluginReloadResult{Kind: AGPluginDisabledPendingReenable, Detail: formatAGCLIError(retryRes)}
}

// SyncAGPluginCollapsedPeakPref updates `showCollapsedPeakCost` inside existing plugin data dirs'
// `preferences.json` (or creates a default v1 preferences.json in the first dir when none exist),
// preserving unknown fields and obeying version > 1 read-only safety.
func SyncAGPluginCollapsedPeakPref(dataDirs []string, show bool, now time.Time) {
	if len(dataDirs) == 0 {
		return
	}
	var updatedAny bool
	for _, dir := range dataDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		prefPath := filepath.Join(dir, "preferences.json")
		if _, err := os.Lstat(prefPath); err == nil {
			if updateAGPluginPrefFile(prefPath, show, now) {
				updatedAny = true
			}
		}
	}
	if !updatedAny {
		primaryDir := strings.TrimSpace(dataDirs[0])
		if primaryDir != "" && IsDirSymlinkFreeAllowingMissing(primaryDir) {
			_ = updateAGPluginPrefFile(filepath.Join(primaryDir, "preferences.json"), show, now)
		}
	}
}

func updateAGPluginPrefFile(prefPath string, show bool, now time.Time) bool {
	canon, ok := CanonicalizeAGPath(prefPath)
	if !ok {
		return false
	}
	if !IsDirSymlinkFreeAllowingMissing(filepath.Dir(canon)) {
		return false
	}
	if isSym, err := IsSymlinkOrReparsePoint(canon); err == nil && isSym {
		return false
	}
	doc := map[string]any{}
	if raw, err := os.ReadFile(canon); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var probe versionProbe
		if json.Unmarshal(raw, &probe) == nil && probe.Version > 1 {
			return false
		}
		var parsed map[string]any
		if json.Unmarshal(raw, &parsed) == nil && parsed != nil {
			doc = parsed
		}
	} else if !errors.Is(err, os.ErrNotExist) && err != nil {
		return false
	}

	doc["version"] = 1
	doc["updatedAt"] = now.UTC().Format(time.RFC3339Nano)
	doc["showCollapsedPeakCost"] = show
	overrides, _ := doc["overrides"].(map[string]any)
	if overrides == nil {
		overrides = map[string]any{}
	}
	overrides["showCollapsedPeakCost"] = true
	doc["overrides"] = overrides

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return false
	}
	out = append(out, '\n')
	if err := SaveAGVersionedJSON(canon, out); err != nil {
		return false
	}
	return true
}

var _ = io.Discard
