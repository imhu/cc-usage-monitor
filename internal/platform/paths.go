package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func HomeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

func AppDataDir() string {
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		return filepath.Join(base, "ccmonitor")
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "ccmonitor")
	}
	return filepath.Join(HomeDir(), ".ccmonitor")
}

func expandPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" {
		return HomeDir()
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(HomeDir(), p[2:])
	}
	return filepath.Clean(p)
}

// DefaultClaudeConfigDir returns the default .claude directory (from CLAUDE_CONFIG_DIR env or ~/.claude).
func DefaultClaudeConfigDir() string {
	if env := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); env != "" {
		parts := strings.Split(env, ",")
		if p := expandPath(parts[0]); p != "" {
			return p
		}
	}
	return filepath.Join(HomeDir(), ".claude")
}

// ClaudeConfigDir resolves the effective .claude directory, preferring the user's custom setting.
func ClaudeConfigDir(custom string) string {
	if p := expandPath(custom); p != "" {
		return p
	}
	return DefaultClaudeConfigDir()
}

func ClaudeCredentialsFile(customConfigDir string) string {
	return filepath.Join(ClaudeConfigDir(customConfigDir), ".credentials.json")
}

func ClaudeGlobalConfigFiles(customConfigDir string) []string {
	var files []string
	seen := map[string]bool{}
	add := func(p string) {
		p = expandPath(p)
		if p == "" {
			return
		}
		if !seen[p] {
			seen[p] = true
			files = append(files, p)
		}
	}
	if custom := expandPath(customConfigDir); custom != "" {
		// Custom .claude directory: only inspect that directory's .claude.json so we never
		// leak another account's cache from ~/.claude.json or CLAUDE_CONFIG_DIR.
		add(filepath.Join(custom, ".claude.json"))
		if strings.EqualFold(custom, filepath.Join(HomeDir(), ".claude")) {
			add(filepath.Join(HomeDir(), ".claude.json"))
		}
		return files
	}
	if env := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); env != "" {
		for _, part := range strings.Split(env, ",") {
			if p := expandPath(part); p != "" {
				add(filepath.Join(p, ".claude.json"))
			}
		}
	}
	add(filepath.Join(HomeDir(), ".claude", ".claude.json"))
	add(filepath.Join(HomeDir(), ".claude.json"))
	return files
}

func ClaudeProjectRoots(customConfigDir, customDataDir string) []string {
	var roots []string
	seen := map[string]bool{}
	add := func(p string) {
		p = expandPath(p)
		if p == "" {
			return
		}
		if !seen[p] {
			seen[p] = true
			roots = append(roots, p)
		}
	}
	if customDataDir != "" {
		add(customDataDir)
	}
	cfgDir := ClaudeConfigDir(customConfigDir)
	add(filepath.Join(cfgDir, "projects"))
	if strings.TrimSpace(customConfigDir) == "" {
		add(filepath.Join(HomeDir(), ".claude", "projects"))
	}
	return roots
}

// DefaultAGBrainDir returns ~/.gemini/antigravity/brain.
func DefaultAGBrainDir() string {
	return filepath.Join(HomeDir(), ".gemini", "antigravity", "brain")
}

// AGBrainDir resolves the effective Antigravity brain directory.
func AGBrainDir(custom string) string {
	if p := expandPath(custom); p != "" {
		return p
	}
	return DefaultAGBrainDir()
}

// DefaultAGCLIConfigDir returns ~/.gemini/antigravity-cli.
func DefaultAGCLIConfigDir() string {
	return filepath.Join(HomeDir(), ".gemini", "antigravity-cli")
}

// AGCLIConfigDir resolves the effective Antigravity CLI config directory.
func AGCLIConfigDir(custom string) string {
	if p := expandPath(custom); p != "" {
		return p
	}
	return DefaultAGCLIConfigDir()
}

// AGSnapshotFile returns the path to usage-monitor-snapshot.json.
func AGSnapshotFile(customCLIDir string) string {
	return filepath.Join(AGCLIConfigDir(customCLIDir), "usage-monitor-snapshot.json")
}

// AGDesktopSummaryDBPath returns ~/.gemini/antigravity/conversation_summaries.db.
func AGDesktopSummaryDBPath(customBrainDir string) string {
	return filepath.Join(filepath.Dir(AGBrainDir(customBrainDir)), "conversation_summaries.db")
}

// AGDesktopSummaryDBPaths returns canonical Desktop conversation_summaries.db candidate paths
// (%APPDATA%\Antigravity\conversation_summaries.db and ~/.gemini/antigravity/conversation_summaries.db).
func AGDesktopSummaryDBPaths(customBrainDir string) []string {
	var paths []string
	seen := map[string]bool{}
	add := func(p string) {
		p = filepath.Clean(strings.TrimSpace(p))
		if p == "" || seen[strings.ToLower(p)] {
			return
		}
		seen[strings.ToLower(p)] = true
		paths = append(paths, p)
	}
	if strings.TrimSpace(customBrainDir) == "" {
		if cfgDir := AGDesktopConfigDir(); cfgDir != "" {
			add(filepath.Join(cfgDir, "conversation_summaries.db"))
		}
	}
	add(AGDesktopSummaryDBPath(customBrainDir))
	return paths
}

// AGDefaultExcludedRoots returns the built-in Desktop (~/.gemini/antigravity) and CLI
// (~/.gemini/antigravity-cli) data roots excluded from external source discovery.
func AGDefaultExcludedRoots(customCLIDir string) []string {
	var out []string
	if d := filepath.Dir(DefaultAGBrainDir()); d != "" {
		out = append(out, d)
	}
	if c := AGCLIConfigDir(customCLIDir); c != "" {
		out = append(out, c)
	}
	return out
}

// AGDesktopConversationsDir returns ~/.gemini/antigravity/conversations.
func AGDesktopConversationsDir(customBrainDir string) string {
	return filepath.Join(filepath.Dir(AGBrainDir(customBrainDir)), "conversations")
}

// AGCLIBrainDir returns ~/.gemini/antigravity-cli/brain.
func AGCLIBrainDir(customCLIDir string) string {
	return filepath.Join(AGCLIConfigDir(customCLIDir), "brain")
}

// AGCLIConversationsDir returns ~/.gemini/antigravity-cli/conversations.
func AGCLIConversationsDir(customCLIDir string) string {
	return filepath.Join(AGCLIConfigDir(customCLIDir), "conversations")
}

// AGCLISummaryDBPath returns ~/.gemini/antigravity-cli/conversation_summaries.db.
func AGCLISummaryDBPath(customCLIDir string) string {
	return filepath.Join(AGCLIConfigDir(customCLIDir), "conversation_summaries.db")
}

// AGPluginInstallDir returns ~/.gemini/config/plugins/antigravity-usage-monitor.
func AGPluginInstallDir() string {
	return filepath.Join(HomeDir(), ".gemini", "config", "plugins", "antigravity-usage-monitor")
}

// AGPluginDataDirs returns upstream plugin cache/data directories to clean on full uninstall.
func AGPluginDataDirs() []string {
	home := HomeDir()
	return []string{
		filepath.Join(home, ".gemini", "antigravity", "plugin_data", "antigravity-usage-monitor"),
		filepath.Join(home, ".gemini", "antigravity", "plugin-data", "antigravity-usage-monitor"),
		filepath.Join(home, ".gemini", "antigravity-cli", "plugin_data", "antigravity-usage-monitor"),
	}
}

// AGDesktopConfigDir returns %APPDATA%\Antigravity on Windows.
func AGDesktopConfigDir() string {
	roaming := strings.TrimSpace(os.Getenv("APPDATA"))
	if roaming == "" {
		return ""
	}
	return filepath.Join(roaming, "Antigravity")
}

// AGCredentialScopeFile returns %APPDATA%\Antigravity\credential-user-scope.
func AGCredentialScopeFile() string {
	dir := AGDesktopConfigDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "credential-user-scope")
}

// AGDesktopAppStorageFile returns %APPDATA%\Antigravity\app_storage.json.
func AGDesktopAppStorageFile() string {
	dir := AGDesktopConfigDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "app_storage.json")
}

// LocateAgyBinary finds the agy CLI executable on Windows, preferring customPath if valid.
func LocateAgyBinary(customPath string) string {
	if p := expandPath(customPath); p != "" {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath("agy"); err == nil && p != "" {
		return p
	}
	home := HomeDir()
	localApp := os.Getenv("LOCALAPPDATA")
	roamingApp := os.Getenv("APPDATA")
	candidates := []string{
		filepath.Join(home, ".local", "bin", "agy.exe"),
		filepath.Join(home, ".local", "bin", "agy.cmd"),
		filepath.Join(home, ".gemini", "antigravity", "bin", "agy.exe"),
		filepath.Join(home, ".gemini", "antigravity", "bin", "agy.cmd"),
	}
	if localApp != "" {
		candidates = append(candidates,
			filepath.Join(localApp, "agy", "bin", "agy.exe"),
			filepath.Join(localApp, "agy", "bin", "agy.cmd"),
			filepath.Join(localApp, "Programs", "Antigravity", "bin", "agy.exe"),
			filepath.Join(localApp, "Programs", "Antigravity", "resources", "app", "bin", "agy.cmd"),
		)
	}
	if roamingApp != "" {
		candidates = append(candidates,
			filepath.Join(roamingApp, "Antigravity", "bin", "agy.exe"),
			filepath.Join(roamingApp, "Antigravity", "bin", "agy.cmd"),
			filepath.Join(roamingApp, "npm", "agy.cmd"),
		)
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}
