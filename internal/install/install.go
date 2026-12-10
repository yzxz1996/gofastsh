package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	serverKey                = "gofastsh"
	backupSuffix             = ".gofastsh.bak"
	openCodeSchemaURL        = "https://opencode.ai/config.json"
	openCodeV1TimeoutMs      = 60000
	openCodeV2StartupMs      = 30000
	openCodeV2CatalogMs      = 30000
	openCodeV2ExecutionMs    = 120000
	openCodeSkillMarker      = "<!-- managed-by: gofastsh -->"
)

var supportedClients = []string{"antigravity", "claude-code", "cursor", "codex", "opencode"}

// legacyClients are accepted explicitly via --only (not included in default "all")
// for users pinned to older client releases.
var legacyClients = map[string]bool{
	"opencode-v1": true,
}

// Action describes a planned or completed config installation/uninstallation operation.
type Action struct {
	Client     string `json:"client"`
	ConfigPath string `json:"config_path"`
	Status     string `json:"status"`
	BackupPath string `json:"backup_path,omitempty"`
}

// DefaultClientPaths returns the default MCP config paths for supported AI clients under homeDir.
func DefaultClientPaths(homeDir string) map[string]string {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return map[string]string{
		"antigravity": filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"),
		"claude-code": filepath.Join(home, ".claude.json"),
		"cursor":      filepath.Join(home, ".cursor", "mcp.json"),
		"codex":       filepath.Join(home, ".codex", "config.toml"),
		"opencode":    filepath.Join(home, ".config", "opencode", "opencode.json"),
	}
}

// OpenCodeSkillPath returns the default global OpenCode skill path for gofastsh.
func OpenCodeSkillPath(homeDir string) string {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".config", "opencode", "skills", serverKey, "SKILL.md")
}

// Install adds or updates ONLY the clean gofastsh stdio MCP server entry for the requested clients.
// Existing MCP servers and unrelated settings are preserved untouched; no PreToolUse deny hooks are ever installed.
func Install(exePath string, targets []string, homeDir string, dryRun bool) ([]Action, error) {
	exePath = strings.TrimSpace(exePath)
	if exePath == "" {
		return nil, errors.New("exePath is required")
	}

	resolvedTargets, err := resolveTargets(targets)
	if err != nil {
		return nil, err
	}

	paths := DefaultClientPaths(homeDir)
	actions := make([]Action, 0, len(resolvedTargets))

	for _, client := range resolvedTargets {
		cfgPath := clientConfigPath(paths, client)
		var act Action
		switch client {
		case "codex":
			act, err = installCodexTOML(client, cfgPath, exePath, dryRun)
		case "opencode":
			act, err = installOpenCodeV2JSON(client, cfgPath, exePath, dryRun)
		case "opencode-v1":
			act, err = installOpenCodeV1JSON(client, cfgPath, exePath, dryRun)
		default:
			act, err = installJSONClient(client, cfgPath, exePath, dryRun)
		}
		if err != nil {
			return actions, fmt.Errorf("install %s (%s): %w", client, cfgPath, err)
		}
		actions = append(actions, act)
	}
	return actions, nil
}

// Uninstall removes ONLY the gofastsh MCP entry for the requested clients, preserving all other servers and settings.
func Uninstall(targets []string, homeDir string, dryRun bool) ([]Action, error) {
	resolvedTargets, err := resolveTargets(targets)
	if err != nil {
		return nil, err
	}

	paths := DefaultClientPaths(homeDir)
	actions := make([]Action, 0, len(resolvedTargets))

	for _, client := range resolvedTargets {
		cfgPath := clientConfigPath(paths, client)
		var act Action
		switch client {
		case "codex":
			act, err = uninstallCodexTOML(client, cfgPath, dryRun)
		case "opencode", "opencode-v1":
			act, err = uninstallOpenCodeJSON(client, cfgPath, dryRun)
		default:
			act, err = uninstallJSONClient(client, cfgPath, dryRun)
		}
		if err != nil {
			return actions, fmt.Errorf("uninstall %s (%s): %w", client, cfgPath, err)
		}
		actions = append(actions, act)
		if client == "opencode" || client == "opencode-v1" {
			skillAct, serr := UninstallOpenCodeSkill(homeDir, dryRun)
			if serr != nil {
				return actions, fmt.Errorf("uninstall opencode skill: %w", serr)
			}
			if skillAct.Status != "not_installed" {
				actions = append(actions, skillAct)
			}
		}
	}
	return actions, nil
}

func clientConfigPath(paths map[string]string, client string) string {
	if client == "opencode-v1" {
		return paths["opencode"]
	}
	return paths[client]
}

func resolveTargets(targets []string) ([]string, error) {
	if len(targets) == 0 {
		out := make([]string, len(supportedClients))
		copy(out, supportedClients)
		return out, nil
	}

	valid := make(map[string]bool, len(supportedClients)+len(legacyClients))
	for _, c := range supportedClients {
		valid[c] = true
	}
	for c := range legacyClients {
		valid[c] = true
	}

	seen := make(map[string]bool, len(supportedClients)+len(legacyClients))
	var out []string
	for _, raw := range targets {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if name == "all" {
			for _, c := range supportedClients {
				if !seen[c] {
					seen[c] = true
					out = append(out, c)
				}
			}
			continue
		}
		if name == "opencode-v2" {
			name = "opencode"
		}
		if !valid[name] {
			return nil, fmt.Errorf("unsupported client %q (supported: %s, opencode-v1)", raw, strings.Join(supportedClients, ", "))
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		out = append(out, supportedClients...)
	}
	return out, nil
}

func installJSONClient(client, cfgPath, exePath string, dryRun bool) (Action, error) {
	origBytes, existed, err := readFileIfExists(cfgPath)
	if err != nil {
		return Action{}, err
	}

	root := map[string]any{}
	if existed && len(bytes.TrimSpace(origBytes)) > 0 {
		if err := json.Unmarshal(origBytes, &root); err != nil {
			return Action{}, fmt.Errorf("parse existing JSON: %w", err)
		}
	}

	var mcpServers map[string]any
	if existingRaw, ok := root["mcpServers"]; ok && existingRaw != nil {
		m, ok := existingRaw.(map[string]any)
		if !ok {
			return Action{}, errors.New(`existing "mcpServers" field is not a JSON object`)
		}
		mcpServers = m
	} else {
		mcpServers = map[string]any{}
		root["mcpServers"] = mcpServers
	}

	_, hadEntry := mcpServers[serverKey]
	mcpServers[serverKey] = map[string]any{
		"command": exePath,
		"args":    []string{"mcp"},
	}

	formatted, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return Action{}, err
	}
	formatted = append(formatted, '\n')

	backupPath := ""
	if existed {
		backupPath = cfgPath + backupSuffix
	}

	if dryRun {
		status := "would_install"
		if hadEntry {
			status = "would_update"
		}
		return Action{
			Client:     client,
			ConfigPath: cfgPath,
			Status:     status,
			BackupPath: backupPath,
		}, nil
	}

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return Action{}, err
	}
	if existed {
		if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
			return Action{}, fmt.Errorf("write backup: %w", err)
		}
	}
	if err := writeFileAtomic(cfgPath, formatted, 0o600); err != nil {
		return Action{}, err
	}

	status := "installed"
	if hadEntry {
		status = "updated"
	}
	return Action{
		Client:     client,
		ConfigPath: cfgPath,
		Status:     status,
		BackupPath: backupPath,
	}, nil
}

func uninstallJSONClient(client, cfgPath string, dryRun bool) (Action, error) {
	origBytes, existed, err := readFileIfExists(cfgPath)
	if err != nil {
		return Action{}, err
	}
	if !existed || len(bytes.TrimSpace(origBytes)) == 0 {
		return Action{Client: client, ConfigPath: cfgPath, Status: "not_installed"}, nil
	}

	root := map[string]any{}
	if err := json.Unmarshal(origBytes, &root); err != nil {
		return Action{}, fmt.Errorf("parse existing JSON: %w", err)
	}

	existingRaw, ok := root["mcpServers"]
	if !ok || existingRaw == nil {
		return Action{Client: client, ConfigPath: cfgPath, Status: "not_installed"}, nil
	}
	mcpServers, ok := existingRaw.(map[string]any)
	if !ok {
		return Action{}, errors.New(`existing "mcpServers" field is not a JSON object`)
	}
	if _, exists := mcpServers[serverKey]; !exists {
		return Action{Client: client, ConfigPath: cfgPath, Status: "not_installed"}, nil
	}

	backupPath := cfgPath + backupSuffix
	if dryRun {
		return Action{
			Client:     client,
			ConfigPath: cfgPath,
			Status:     "would_uninstall",
			BackupPath: backupPath,
		}, nil
	}

	delete(mcpServers, serverKey)
	formatted, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return Action{}, err
	}
	formatted = append(formatted, '\n')

	if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
		return Action{}, fmt.Errorf("write backup: %w", err)
	}
	if err := writeFileAtomic(cfgPath, formatted, 0o600); err != nil {
		return Action{}, err
	}

	return Action{
		Client:     client,
		ConfigPath: cfgPath,
		Status:     "uninstalled",
		BackupPath: backupPath,
	}, nil
}

// installOpenCodeV2JSON writes the canonical OpenCode V2 `mcp.servers.gofastsh` entry
// conforming strictly to Mcp.LocalConfigEncoded in https://opencode.ai/config.json
// (compatible with OpenCode V2 as well as OpenCode 1.19+ mixed V1/V2 config loaders).
// If a legacy flat `mcp.gofastsh` entry already exists, it is cleanly migrated into
// `mcp.servers.gofastsh` (preserving user cwd/environment/disabled/timeout overrides)
// while leaving all other V1/V2 MCP servers and unrelated settings untouched.
func installOpenCodeV2JSON(client, cfgPath, exePath string, dryRun bool) (Action, error) {
	origBytes, existed, err := readFileIfExists(cfgPath)
	if err != nil {
		return Action{}, err
	}

	root := map[string]any{}
	trimmedOrig := bytes.TrimSpace(origBytes)
	isFresh := !existed || len(trimmedOrig) == 0
	if !isFresh {
		cleaned := stripJSONC(origBytes)
		if err := json.Unmarshal(cleaned, &root); err != nil {
			return Action{}, fmt.Errorf("parse existing OpenCode JSON/JSONC: %w", err)
		}
	} else {
		root["$schema"] = openCodeSchemaURL
	}

	var mcpObj map[string]any
	if existingRaw, ok := root["mcp"]; ok && existingRaw != nil {
		m, ok := existingRaw.(map[string]any)
		if !ok {
			return Action{}, errors.New(`existing "mcp" field is not a JSON object`)
		}
		mcpObj = m
	} else {
		mcpObj = map[string]any{}
		root["mcp"] = mcpObj
	}

	var servers map[string]any
	if serversRaw, ok := mcpObj["servers"]; ok && serversRaw != nil {
		sm, ok := serversRaw.(map[string]any)
		if !ok {
			return Action{}, errors.New(`existing "mcp.servers" field is not a JSON object`)
		}
		servers = sm
	} else {
		servers = map[string]any{}
		mcpObj["servers"] = servers
	}

	hadEntry := false
	var entry map[string]any

	// Migrate any legacy flat `mcp.gofastsh` entry cleanly into `mcp.servers.gofastsh`.
	if legacyRaw, hasLegacy := mcpObj[serverKey]; hasLegacy {
		hadEntry = true
		if legacyMap, ok := legacyRaw.(map[string]any); ok {
			entry = migrateLegacyOpenCodeEntry(legacyMap)
		}
		delete(mcpObj, serverKey)
	}

	// Existing V2 entry under `mcp.servers.gofastsh` takes precedence over legacy flat entry.
	if prevRaw, exists := servers[serverKey]; exists {
		hadEntry = true
		if prevMap, ok := prevRaw.(map[string]any); ok {
			entry = prevMap
		}
	}
	if entry == nil {
		entry = map[string]any{}
	}

	entry["type"] = "local"
	entry["command"] = []string{exePath, "mcp"}
	delete(entry, "enabled") // strictly disallowed in Mcp.LocalConfigEncoded (additionalProperties: false)
	if _, hasCodeMode := entry["codemode"]; !hasCodeMode {
		entry["codemode"] = false
	}
	if _, hasProto := entry["protocol"]; !hasProto {
		entry["protocol"] = "auto"
	}
	if existingTimeout, hasTimeout := entry["timeout"]; !hasTimeout {
		entry["timeout"] = map[string]any{
			"startup":   openCodeV2StartupMs,
			"catalog":   openCodeV2CatalogMs,
			"execution": openCodeV2ExecutionMs,
		}
	} else if _, isMap := existingTimeout.(map[string]any); !isMap {
		// Upgrade any stale numeric V1 timeout value into a valid V2 timeout object.
		execMs := openCodeV2ExecutionMs
		if num, ok := existingTimeout.(float64); ok && num > 0 {
			execMs = int(num)
		}
		entry["timeout"] = map[string]any{
			"startup":   openCodeV2StartupMs,
			"catalog":   openCodeV2CatalogMs,
			"execution": execMs,
		}
	}
	servers[serverKey] = entry

	return finalizeOpenCodeWrite(client, cfgPath, origBytes, existed, hadEntry, root, dryRun)
}

func migrateLegacyOpenCodeEntry(legacy map[string]any) map[string]any {
	migrated := map[string]any{}
	if cwd, ok := legacy["cwd"].(string); ok && strings.TrimSpace(cwd) != "" {
		migrated["cwd"] = cwd
	}
	if env, ok := legacy["environment"].(map[string]any); ok && len(env) > 0 {
		migrated["environment"] = env
	}
	if enabled, ok := legacy["enabled"].(bool); ok && !enabled {
		migrated["disabled"] = true
	}
	if rawTimeout, ok := legacy["timeout"].(float64); ok && rawTimeout > 0 {
		migrated["timeout"] = map[string]any{
			"startup":   openCodeV2StartupMs,
			"catalog":   openCodeV2CatalogMs,
			"execution": int(rawTimeout),
		}
	}
	return migrated
}

// installOpenCodeV1JSON writes the legacy OpenCode V1 flat `mcp.gofastsh` entry
// (McpLocalConfig) for users explicitly targeting `--only opencode-v1` on older OpenCode < 1.19.
func installOpenCodeV1JSON(client, cfgPath, exePath string, dryRun bool) (Action, error) {
	origBytes, existed, err := readFileIfExists(cfgPath)
	if err != nil {
		return Action{}, err
	}

	root := map[string]any{}
	trimmedOrig := bytes.TrimSpace(origBytes)
	isFresh := !existed || len(trimmedOrig) == 0
	if !isFresh {
		cleaned := stripJSONC(origBytes)
		if err := json.Unmarshal(cleaned, &root); err != nil {
			return Action{}, fmt.Errorf("parse existing OpenCode JSON/JSONC: %w", err)
		}
	} else {
		root["$schema"] = openCodeSchemaURL
	}

	var mcpObj map[string]any
	if existingRaw, ok := root["mcp"]; ok && existingRaw != nil {
		m, ok := existingRaw.(map[string]any)
		if !ok {
			return Action{}, errors.New(`existing "mcp" field is not a JSON object`)
		}
		mcpObj = m
	} else {
		mcpObj = map[string]any{}
		root["mcp"] = mcpObj
	}

	hadEntry := false
	var entry map[string]any
	if prevRaw, exists := mcpObj[serverKey]; exists {
		hadEntry = true
		if prevMap, ok := prevRaw.(map[string]any); ok {
			entry = prevMap
		}
	}
	if entry == nil {
		entry = map[string]any{}
	}
	entry["type"] = "local"
	entry["command"] = []string{exePath, "mcp"}
	entry["enabled"] = true
	if _, hasTimeout := entry["timeout"]; !hasTimeout {
		entry["timeout"] = openCodeV1TimeoutMs
	}
	mcpObj[serverKey] = entry

	return finalizeOpenCodeWrite(client, cfgPath, origBytes, existed, hadEntry, root, dryRun)
}

func finalizeOpenCodeWrite(client, cfgPath string, origBytes []byte, existed, hadEntry bool, root map[string]any, dryRun bool) (Action, error) {
	formatted, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return Action{}, err
	}
	formatted = append(formatted, '\n')

	backupPath := ""
	if existed {
		backupPath = cfgPath + backupSuffix
	}

	if dryRun {
		status := "would_install"
		if hadEntry {
			status = "would_update"
		}
		return Action{
			Client:     client,
			ConfigPath: cfgPath,
			Status:     status,
			BackupPath: backupPath,
		}, nil
	}

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return Action{}, err
	}
	if existed {
		if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
			return Action{}, fmt.Errorf("write backup: %w", err)
		}
	}
	if err := writeFileAtomic(cfgPath, formatted, 0o600); err != nil {
		return Action{}, err
	}

	status := "installed"
	if hadEntry {
		status = "updated"
	}
	return Action{
		Client:     client,
		ConfigPath: cfgPath,
		Status:     status,
		BackupPath: backupPath,
	}, nil
}

func uninstallOpenCodeJSON(client, cfgPath string, dryRun bool) (Action, error) {
	origBytes, existed, err := readFileIfExists(cfgPath)
	if err != nil {
		return Action{}, err
	}
	if !existed || len(bytes.TrimSpace(origBytes)) == 0 {
		return Action{Client: client, ConfigPath: cfgPath, Status: "not_installed"}, nil
	}

	root := map[string]any{}
	if err := json.Unmarshal(stripJSONC(origBytes), &root); err != nil {
		return Action{}, fmt.Errorf("parse existing OpenCode JSON/JSONC: %w", err)
	}

	existingRaw, ok := root["mcp"]
	if !ok || existingRaw == nil {
		return Action{Client: client, ConfigPath: cfgPath, Status: "not_installed"}, nil
	}
	mcpObj, ok := existingRaw.(map[string]any)
	if !ok {
		return Action{}, errors.New(`existing "mcp" field is not a JSON object`)
	}

	_, inFlat := mcpObj[serverKey]
	var serversObj map[string]any
	inServers := false
	if sRaw, ok := mcpObj["servers"]; ok && sRaw != nil {
		if sm, ok := sRaw.(map[string]any); ok {
			serversObj = sm
			_, inServers = sm[serverKey]
		}
	}

	if !inFlat && !inServers {
		return Action{Client: client, ConfigPath: cfgPath, Status: "not_installed"}, nil
	}

	backupPath := cfgPath + backupSuffix
	if dryRun {
		return Action{
			Client:     client,
			ConfigPath: cfgPath,
			Status:     "would_uninstall",
			BackupPath: backupPath,
		}, nil
	}

	if inFlat {
		delete(mcpObj, serverKey)
	}
	if inServers {
		delete(serversObj, serverKey)
		// If other legacy flat MCP entries remain and `servers` is now empty, drop empty `servers`.
		if len(serversObj) == 0 && len(mcpObj) > 1 {
			delete(mcpObj, "servers")
		}
	}

	formatted, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return Action{}, err
	}
	formatted = append(formatted, '\n')

	if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
		return Action{}, fmt.Errorf("write backup: %w", err)
	}
	if err := writeFileAtomic(cfgPath, formatted, 0o600); err != nil {
		return Action{}, err
	}

	return Action{
		Client:     client,
		ConfigPath: cfgPath,
		Status:     "uninstalled",
		BackupPath: backupPath,
	}, nil
}

// InstallOpenCodeSkill writes an optional, non-intrusive OpenCode Agent Skill
// (~/.config/opencode/skills/gofastsh/SKILL.md) so OpenCode discovers gofastsh's
// fast MCP builtins, parallel run_batch, and AppContainer sandbox on demand.
func InstallOpenCodeSkill(homeDir string, dryRun bool) (Action, error) {
	skillPath := OpenCodeSkillPath(homeDir)
	origBytes, existed, err := readFileIfExists(skillPath)
	if err != nil {
		return Action{}, err
	}

	backupPath := ""
	if existed {
		backupPath = skillPath + backupSuffix
	}

	if dryRun {
		status := "would_install"
		if existed {
			status = "would_update"
		}
		return Action{
			Client:     "opencode-skill",
			ConfigPath: skillPath,
			Status:     status,
			BackupPath: backupPath,
		}, nil
	}

	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		return Action{}, err
	}
	if existed {
		if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
			return Action{}, fmt.Errorf("write skill backup: %w", err)
		}
	}
	if err := writeFileAtomic(skillPath, []byte(openCodeSkillContent()), 0o644); err != nil {
		return Action{}, err
	}

	status := "installed"
	if existed {
		status = "updated"
	}
	return Action{
		Client:     "opencode-skill",
		ConfigPath: skillPath,
		Status:     status,
		BackupPath: backupPath,
	}, nil
}

// UninstallOpenCodeSkill removes the gofastsh-managed OpenCode skill if present.
// User-authored custom skills without the gofastsh marker are never deleted.
func UninstallOpenCodeSkill(homeDir string, dryRun bool) (Action, error) {
	skillPath := OpenCodeSkillPath(homeDir)
	origBytes, existed, err := readFileIfExists(skillPath)
	if err != nil {
		return Action{}, err
	}
	if !existed || !bytes.Contains(origBytes, []byte(openCodeSkillMarker)) {
		return Action{Client: "opencode-skill", ConfigPath: skillPath, Status: "not_installed"}, nil
	}

	if dryRun {
		return Action{
			Client:     "opencode-skill",
			ConfigPath: skillPath,
			Status:     "would_uninstall",
		}, nil
	}

	if err := os.Remove(skillPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Action{}, err
	}
	// Remove empty parent skills/gofastsh directory cleanly (ignore if non-empty).
	_ = os.Remove(filepath.Dir(skillPath))

	return Action{
		Client:     "opencode-skill",
		ConfigPath: skillPath,
		Status:     "uninstalled",
	}, nil
}

func openCodeSkillContent() string {
	return `---
name: gofastsh
description: Accelerate Windows shell execution, parallel repo searches, code outlining, web fetching, and Win32 AppContainer sandboxing via the gofastsh MCP server (gofastsh_run, gofastsh_run_batch, gofastsh_session). Use when running batched read-only commands, searching large Windows repositories, fetching web docs cleanly, avoiding GBK/orphan-pipe stalls, or sandboxing untrusted commands.
---

` + openCodeSkillMarker + `

# gofastsh for OpenCode V2 (Windows)

The ` + "`gofastsh`" + ` MCP server speaks MCP ` + "`2026-07-28`" + ` (and legacy ` + "`2024-11-05`..`2025-11-25`" + `) and exposes 3 lean tools (` + "`gofastsh_run`" + `, ` + "`gofastsh_run_batch`" + `, ` + "`gofastsh_session`" + `) alongside OpenCode's native ` + "`shell`" + `/` + "`read`" + `/` + "`edit`" + `/` + "`grep`" + `/` + "`glob`" + ` tools (no deny hooks). If Code Mode is enabled for ` + "`gofastsh`" + `, invoke them via ` + "`tools.gofastsh.run(...)`" + `, ` + "`tools.gofastsh.run_batch(...)`" + `, and ` + "`tools.gofastsh.session(...)`" + `.

## When to prefer gofastsh MCP tools
- **Parallel discovery (` + "`gofastsh_run_batch`" + `):** Combine independent read-only shell commands (` + "`rg`" + `, ` + "`fd`" + `, ` + "`outline`" + `, ` + "`git status`" + `, ` + "`go version`" + `) into a single call to cut tool-call round trips.
- **Fast in-process builtins (` + "`gofastsh_run`" + `):** ` + "`rg`" + `, ` + "`fd`" + `, ` + "`outline`" + `, ` + "`slice`" + `, ` + "`cat`" + `, ` + "`head`" + `, ` + "`tail`" + `, ` + "`wc`" + `, ` + "`diff`" + `, and ` + "`fetch`" + ` run in-process with write-barrier caching and sub-5ms warm latency.
- **Clean web docs (` + "`fetch`" + `):** Use ` + "`gofastsh_run`" + ` with ` + "`fetch <url>`" + ` (and cached drilldowns ` + "`--section`" + `, ` + "`--query`" + `, ` + "`--lines`" + `) for SSRF-guarded, token-compact Markdown maps.
- **Win32 AppContainer kernel sandbox:** Pass ` + "`sandbox: true`" + ` (offline by default; add ` + "`sandbox_net: true`" + ` only if outbound internet is needed) when running untrusted scripts or external build tools on Windows.
- **Warm shells & Windows stability:** Use ` + "`shell: \"powershell\"`" + ` or ` + "`shell: \"gitbash\"`" + ` for persistent warm workers with automatic CP936/GBK decoding and 150ms idle-drain orphan-pipe recovery.
- **Background process cleanup (` + "`gofastsh_session`" + `):** Call ` + "`gofastsh_session`" + ` with ` + "`action: \"list\"`" + ` or ` + "`action: \"kill\"`" + ` to inspect or terminate detached background children or warm shells.
`
}

// stripJSONC removes UTF-8 BOM, // line comments, /* */ block comments, and trailing commas
// outside JSON string literals so OpenCode JSON/JSONC configs parse cleanly with encoding/json.
func stripJSONC(src []byte) []byte {
	src = bytes.TrimPrefix(src, []byte{0xEF, 0xBB, 0xBF})

	// Pass 1: strip // and /* */ comments while preserving string literals verbatim.
	noComments := make([]byte, 0, len(src))
	inString := false
	escaped := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			noComments = append(noComments, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			noComments = append(noComments, c)
			continue
		}
		if c == '/' && i+1 < len(src) {
			next := src[i+1]
			if next == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				if i < len(src) && src[i] == '\n' {
					noComments = append(noComments, '\n')
				}
				continue
			}
			if next == '*' {
				i += 2
				for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
					if src[i] == '\n' {
						noComments = append(noComments, '\n')
					}
					i++
				}
				if i+1 < len(src) {
					i++ // consume '/'
				} else {
					// Unterminated block comment: leave marker so json.Unmarshal reports syntax error.
					return src
				}
				continue
			}
		}
		noComments = append(noComments, c)
	}

	// Pass 2: strip trailing commas immediately before '}' or ']' outside strings.
	out := make([]byte, 0, len(noComments))
	inString = false
	escaped = false
	for i := 0; i < len(noComments); i++ {
		c := noComments[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(noComments) && (noComments[j] == ' ' || noComments[j] == '\t' || noComments[j] == '\r' || noComments[j] == '\n') {
				j++
			}
			if j < len(noComments) && (noComments[j] == '}' || noComments[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func installCodexTOML(client, cfgPath, exePath string, dryRun bool) (Action, error) {
	origBytes, existed, err := readFileIfExists(cfgPath)
	if err != nil {
		return Action{}, err
	}

	newContent, hadEntry := upsertCodexTOML(string(origBytes), exePath)
	backupPath := ""
	if existed {
		backupPath = cfgPath + backupSuffix
	}

	if dryRun {
		status := "would_install"
		if hadEntry {
			status = "would_update"
		}
		return Action{
			Client:     client,
			ConfigPath: cfgPath,
			Status:     status,
			BackupPath: backupPath,
		}, nil
	}

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return Action{}, err
	}
	if existed {
		if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
			return Action{}, fmt.Errorf("write backup: %w", err)
		}
	}
	if err := writeFileAtomic(cfgPath, []byte(newContent), 0o600); err != nil {
		return Action{}, err
	}

	status := "installed"
	if hadEntry {
		status = "updated"
	}
	return Action{
		Client:     client,
		ConfigPath: cfgPath,
		Status:     status,
		BackupPath: backupPath,
	}, nil
}

func uninstallCodexTOML(client, cfgPath string, dryRun bool) (Action, error) {
	origBytes, existed, err := readFileIfExists(cfgPath)
	if err != nil {
		return Action{}, err
	}
	if !existed {
		return Action{Client: client, ConfigPath: cfgPath, Status: "not_installed"}, nil
	}

	newContent, removed := removeCodexTOML(string(origBytes))
	if !removed {
		return Action{Client: client, ConfigPath: cfgPath, Status: "not_installed"}, nil
	}

	backupPath := cfgPath + backupSuffix
	if dryRun {
		return Action{
			Client:     client,
			ConfigPath: cfgPath,
			Status:     "would_uninstall",
			BackupPath: backupPath,
		}, nil
	}

	if err := writeFileAtomic(backupPath, origBytes, 0o600); err != nil {
		return Action{}, fmt.Errorf("write backup: %w", err)
	}
	if err := writeFileAtomic(cfgPath, []byte(newContent), 0o600); err != nil {
		return Action{}, err
	}

	return Action{
		Client:     client,
		ConfigPath: cfgPath,
		Status:     "uninstalled",
		BackupPath: backupPath,
	}, nil
}

func formatCodexSection(exePath string) []string {
	return []string{
		"[mcp_servers.gofastsh]",
		fmt.Sprintf("command = %s", strconv.Quote(exePath)),
		`args = ["mcp"]`,
	}
}

func upsertCodexTOML(content, exePath string) (string, bool) {
	cleaned, hadEntry := removeCodexTOML(content)
	section := strings.Join(formatCodexSection(exePath), "\n") + "\n"

	trimmed := strings.TrimRight(cleaned, "\r\n")
	if trimmed == "" {
		return section, hadEntry
	}
	return trimmed + "\n\n" + section, hadEntry
}

func removeCodexTOML(content string) (string, bool) {
	if content == "" {
		return "", false
	}
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	var kept []string
	skip := false
	removed := false

	for _, line := range lines {
		if tbl, ok := parseTOMLTableHeader(line); ok {
			if isGofastshTOMLTable(tbl) {
				skip = true
				removed = true
				// Drop a single separating blank line right before the removed section if present.
				if len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
					kept = kept[:len(kept)-1]
				}
				continue
			}
			if skip && len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) != "" {
				kept = append(kept, "")
			}
			skip = false
		}
		if !skip {
			kept = append(kept, line)
		}
	}

	if !removed {
		return content, false
	}

	// Trim excess leading/trailing blank lines.
	for len(kept) > 0 && strings.TrimSpace(kept[0]) == "" {
		kept = kept[1:]
	}
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}
	if len(kept) == 0 {
		return "", true
	}
	return strings.Join(kept, "\n") + "\n", true
}

func parseTOMLTableHeader(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	doubleBracket := strings.HasPrefix(trimmed, "[[")
	// Strip trailing inline comment outside quotes.
	inSingle := false
	inDouble := false
	escaped := false
	end := -1
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble && ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if !inSingle && !inDouble && ch == '#' {
			trimmed = strings.TrimSpace(trimmed[:i])
			break
		}
	}
	if doubleBracket {
		if !strings.HasSuffix(trimmed, "]]") {
			return "", false
		}
		return strings.TrimSpace(trimmed[2 : len(trimmed)-2]), true
	}
	if !strings.HasSuffix(trimmed, "]") {
		return "", false
	}
	end = len(trimmed) - 1
	return strings.TrimSpace(trimmed[1:end]), true
}

func isGofastshTOMLTable(table string) bool {
	parts := splitTOMLKey(table)
	if len(parts) < 2 {
		return false
	}
	return parts[0] == "mcp_servers" && parts[1] == serverKey
}

func splitTOMLKey(table string) []string {
	var parts []string
	var cur strings.Builder
	inSingle := false
	inDouble := false

	for i := 0; i < len(table); i++ {
		ch := table[i]
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '.' && !inSingle && !inDouble {
			parts = append(parts, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		parts = append(parts, strings.TrimSpace(cur.String()))
	}
	return parts
}

func readFileIfExists(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return data, true, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".gofastsh-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpPath, perm)
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
