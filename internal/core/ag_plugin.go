package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

// DetectNodeVersion runs `node --version` with a short timeout and extracts its major version.
func DetectNodeVersion() (raw string, major int, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "node", "--version").Output()
	if err != nil {
		return "", 0, false
	}
	raw = strings.TrimSpace(string(out))
	clean := strings.TrimPrefix(strings.TrimPrefix(raw, "v"), "V")
	if dot := strings.IndexByte(clean, '.'); dot >= 0 {
		clean = clean[:dot]
	}
	maj, err := strconv.Atoi(clean)
	if err != nil || maj <= 0 {
		return raw, 0, false
	}
	return raw, maj, true
}
