package core

import (
	"path/filepath"
	"strings"
)

type AGAncestorProcess struct {
	ExecutablePath string
	ExeName        string
	Arguments      []string
}

type AGCLIRunnerClassification struct {
	CallerLabel string
	IsHeadless  bool
}

var (
	agCLIScriptExtensions = map[string]bool{
		".sh": true, ".bash": true, ".zsh": true,
		".mjs": true, ".cjs": true, ".js": true, ".ts": true, ".mts": true, ".cts": true,
		".py": true, ".ps1": true, ".psm1": true, ".cmd": true, ".bat": true, ".rb": true, ".pl": true,
	}
	agCLIShellRuntimes = map[string]bool{
		"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true,
		"cmd": true, "pwsh": true, "powershell": true,
	}
	agCLIJSRuntimes = map[string]bool{
		"node": true, "nodejs": true, "bun": true, "deno": true, "tsx": true, "ts-node": true,
	}
	agCLIPythonRuntimes = map[string]bool{
		"python": true, "python3": true, "py": true,
	}
	agCLIHostAliases = map[string]string{
		"antigravity":        "Antigravity",
		"code":               "VS Code",
		"code - insiders":    "VS Code Insiders",
		"cursor":             "Cursor",
		"windowsterminal":    "Windows Terminal",
		"wt":                 "Windows Terminal",
		"orca":               "Orca",
		"t3":                 "T3 Code",
		"t3code":             "T3 Code",
		"wezterm-gui":        "WezTerm",
		"alacritty":          "Alacritty",
		"mintty":             "Git Bash",
		"conemu64":           "ConEmu",
		"tabby":              "Tabby",
		"pwsh":               "PowerShell",
		"powershell":         "PowerShell",
		"cmd":                "Command Prompt",
		"explorer":           "Explorer",
	}
	agCLISafeNodeValueFlags = map[string]bool{
		"-r": true, "--require": true, "--import": true, "--loader": true,
		"-c": true, "--conditions": true, "--env-file": true, "--preload": true, "--config": true,
	}
	agCLISafePythonValueFlags = map[string]bool{
		"-w": true, "-x": true, "--check-hash-based-pycs": true,
	}
	agCLISafePWSHValueFlags = map[string]bool{
		"-executionpolicy": true, "-ep": true, "-windowstyle": true, "-w": true,
		"-outputformat": true, "-inputformat": true,
	}
	agCLISkippedSystemAncestors = map[string]bool{
		"svchost": true, "services": true, "wininit": true, "csrss": true,
		"smss": true, "conhost": true, "openconsole": true, "explorer": true,
	}
)

func normalizeAGProcessBase(raw string) string {
	base := strings.TrimSpace(raw)
	if base == "" {
		return ""
	}
	base = filepath.Base(base)
	lower := strings.ToLower(base)
	lower = strings.TrimSuffix(lower, ".exe")
	return lower
}

func isAGHeadlessCLIInvocation(args []string) bool {
	for i := 1; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			break
		}
		if tok == "-p" || tok == "--print" || tok == "--prompt" ||
			tok == "--output-format" || tok == "--input-format" ||
			strings.HasPrefix(tok, "--print=") ||
			strings.HasPrefix(tok, "--prompt=") ||
			strings.HasPrefix(tok, "--output-format=") ||
			strings.HasPrefix(tok, "--input-format=") {
			return true
		}
	}
	return false
}

func sanitizeAGScriptBaseLabel(rawPath string) string {
	p := strings.Trim(strings.TrimSpace(rawPath), `"'`)
	if p == "" {
		return ""
	}
	// Never treat prompt text or multiline values as script names.
	if strings.ContainsAny(p, "\r\n\t") || len(p) > 260 {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(p))
	if !agCLIScriptExtensions[ext] {
		return ""
	}
	base := filepath.Base(p)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	stem = strings.TrimSpace(stem)
	if stem == "" || strings.HasPrefix(stem, "-") {
		return ""
	}
	if r := []rune(stem); len(r) > 28 {
		stem = string(r[:27]) + "…"
	}
	return stem
}

func extractAGScriptFromAncestor(a AGAncestorProcess) string {
	rt := normalizeAGProcessBase(a.ExeName)
	if rt == "" {
		rt = normalizeAGProcessBase(a.ExecutablePath)
	}
	args := a.Arguments
	if len(args) < 2 {
		return ""
	}
	switch {
	case agCLIJSRuntimes[rt]:
		for i := 1; i < len(args); i++ {
			tok := args[i]
			lt := strings.ToLower(tok)
			if lt == "--" {
				if i+1 < len(args) {
					return sanitizeAGScriptBaseLabel(args[i+1])
				}
				return ""
			}
			if lt == "-e" || lt == "--eval" || lt == "-p" || lt == "--print" {
				return ""
			}
			if agCLISafeNodeValueFlags[lt] {
				i++
				continue
			}
			if strings.HasPrefix(tok, "-") {
				continue
			}
			return sanitizeAGScriptBaseLabel(tok)
		}
	case agCLIPythonRuntimes[rt]:
		for i := 1; i < len(args); i++ {
			tok := args[i]
			lt := strings.ToLower(tok)
			if lt == "-c" || lt == "-m" {
				return ""
			}
			if agCLISafePythonValueFlags[lt] {
				i++
				continue
			}
			if strings.HasPrefix(tok, "-") {
				continue
			}
			return sanitizeAGScriptBaseLabel(tok)
		}
	case rt == "pwsh" || rt == "powershell":
		for i := 1; i < len(args); i++ {
			tok := args[i]
			lt := strings.ToLower(tok)
			if lt == "-command" || lt == "-c" || lt == "-encodedcommand" || lt == "-ec" {
				return ""
			}
			if lt == "-file" || lt == "-f" {
				if i+1 < len(args) {
					return sanitizeAGScriptBaseLabel(args[i+1])
				}
				return ""
			}
			if agCLISafePWSHValueFlags[lt] {
				i++
				continue
			}
			if strings.HasPrefix(tok, "-") {
				continue
			}
			return sanitizeAGScriptBaseLabel(tok)
		}
	case rt == "cmd":
		for i := 1; i < len(args); i++ {
			lt := strings.ToLower(args[i])
			if lt == "/c" || lt == "/k" {
				if i+1 < len(args) {
					return sanitizeAGScriptBaseLabel(args[i+1])
				}
				return ""
			}
		}
	case agCLIShellRuntimes[rt]:
		for i := 1; i < len(args); i++ {
			tok := args[i]
			if tok == "-c" || strings.HasPrefix(tok, "-c") {
				return ""
			}
			if strings.HasPrefix(tok, "-") {
				continue
			}
			return sanitizeAGScriptBaseLabel(tok)
		}
	}
	return ""
}

// ClassifyAGCLIRunner extracts a privacy-safe caller/host label and headless flag from an `agy`
// invocation and its parent process chain (child-to-parent). Never stores prompt text or full paths.
func ClassifyAGCLIRunner(agyArgs []string, ancestors []AGAncestorProcess) AGCLIRunnerClassification {
	isHeadless := isAGHeadlessCLIInvocation(agyArgs)
	limit := min(len(ancestors), 8)

	// Pass 1: prefer the nearest script/skill basename invoked via a script runtime.
	for i := 0; i < limit; i++ {
		if script := extractAGScriptFromAncestor(ancestors[i]); script != "" {
			return AGCLIRunnerClassification{
				CallerLabel: "CLI · " + script,
				IsHeadless:  isHeadless,
			}
		}
	}

	// Pass 2: prefer the nearest known non-shell host application (e.g. Antigravity, VS Code, Windows Terminal).
	var fallbackShell string
	for i := 0; i < limit; i++ {
		base := normalizeAGProcessBase(ancestors[i].ExeName)
		if base == "" {
			base = normalizeAGProcessBase(ancestors[i].ExecutablePath)
		}
		if base == "" || agCLISkippedSystemAncestors[base] {
			continue
		}
		if alias, ok := agCLIHostAliases[base]; ok {
			if agCLIShellRuntimes[base] {
				if fallbackShell == "" {
					fallbackShell = alias
				}
				continue
			}
			return AGCLIRunnerClassification{
				CallerLabel: alias,
				IsHeadless:  isHeadless,
			}
		}
	}

	return AGCLIRunnerClassification{
		CallerLabel: fallbackShell,
		IsHeadless:  isHeadless,
	}
}
