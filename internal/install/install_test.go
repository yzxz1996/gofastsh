package install

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallDryRunRealInstallAndUninstall(t *testing.T) {
	home := t.TempDir()
	paths := DefaultClientPaths(home)
	exePath := `C:\tools\gofastsh\gofastsh.exe`

	// Seed existing JSON configs with an existing-mcp server and unrelated user settings.
	seedJSON := `{
  "theme": "dark",
  "mcpServers": {
    "existing-mcp": {
      "command": "node",
      "args": ["existing.js"]
    }
  }
}
`
	for _, client := range []string{"antigravity", "claude-code", "cursor"} {
		p := paths[client]
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", client, err)
		}
		if err := os.WriteFile(p, []byte(seedJSON), 0o600); err != nil {
			t.Fatalf("seed %s: %v", client, err)
		}
	}

	// Seed existing Codex TOML config with existing-mcp server and top-level setting.
	seedTOML := `model = "gpt-5"

[mcp_servers.existing-mcp]
command = "node"
args = ["existing.js"]
`
	codexPath := paths["codex"]
	if err := os.MkdirAll(filepath.Dir(codexPath), 0o755); err != nil {
		t.Fatalf("mkdir codex: %v", err)
	}
	if err := os.WriteFile(codexPath, []byte(seedTOML), 0o600); err != nil {
		t.Fatalf("seed codex: %v", err)
	}

	// Seed existing OpenCode JSON config with $schema, instructions, and an existing local MCP server.
	seedOpenCode := `{
  "$schema": "https://opencode.ai/config.json",
  "instructions": [
    "C:/Users/demo/.config/opencode/rules/custom.md"
  ],
  "mcp": {
    "existing-mcp": {
      "type": "local",
      "command": ["node", "existing.js"],
      "enabled": true
    }
  }
}
`
	openCodePath := paths["opencode"]
	if err := os.MkdirAll(filepath.Dir(openCodePath), 0o755); err != nil {
		t.Fatalf("mkdir opencode: %v", err)
	}
	if err := os.WriteFile(openCodePath, []byte(seedOpenCode), 0o600); err != nil {
		t.Fatalf("seed opencode: %v", err)
	}

	allClients := []string{"antigravity", "claude-code", "cursor", "codex", "opencode"}

	// 1. Dry-run Install must make ZERO disk changes.
	dryActions, err := Install(exePath, allClients, home, true)
	if err != nil {
		t.Fatalf("dry-run Install failed: %v", err)
	}
	if len(dryActions) != 5 {
		t.Fatalf("expected 5 dry-run actions, got %d", len(dryActions))
	}
	for _, act := range dryActions {
		if act.Status != "would_install" {
			t.Errorf("dry-run %s status=%q, want would_install", act.Client, act.Status)
		}
		if _, err := os.Stat(act.ConfigPath + ".gofastsh.bak"); !os.IsNotExist(err) {
			t.Errorf("dry-run must not create backup %s", act.ConfigPath+".gofastsh.bak")
		}
		raw, err := os.ReadFile(act.ConfigPath)
		if err != nil {
			t.Fatalf("read %s after dry-run: %v", act.ConfigPath, err)
		}
		switch act.Client {
		case "codex":
			if string(raw) != seedTOML {
				t.Errorf("dry-run modified codex config")
			}
		case "opencode":
			if string(raw) != seedOpenCode {
				t.Errorf("dry-run modified opencode config")
			}
		default:
			if string(raw) != seedJSON {
				t.Errorf("dry-run modified %s config", act.Client)
			}
		}
	}

	// 2. Real Install creates .gofastsh.bak, preserves existing-mcp, adds gofastsh, zero PreToolUse hooks.
	actions, err := Install(exePath, allClients, home, false)
	if err != nil {
		t.Fatalf("real Install failed: %v", err)
	}
	for _, act := range actions {
		if act.Status != "installed" {
			t.Errorf("install %s status=%q, want installed", act.Client, act.Status)
		}
		bakPath := act.ConfigPath + ".gofastsh.bak"
		if act.BackupPath != bakPath {
			t.Errorf("install %s backupPath=%q, want %q", act.Client, act.BackupPath, bakPath)
		}
		bakBytes, err := os.ReadFile(bakPath)
		if err != nil {
			t.Fatalf("missing backup for %s: %v", act.Client, err)
		}
		curBytes, err := os.ReadFile(act.ConfigPath)
		if err != nil {
			t.Fatalf("read installed %s: %v", act.Client, err)
		}
		if strings.Contains(string(curBytes), "PreToolUse") {
			t.Errorf("%s config must never contain PreToolUse deny hooks", act.Client)
		}

		switch act.Client {
		case "codex":
			if string(bakBytes) != seedTOML {
				t.Errorf("codex backup content mismatch")
			}
			got := string(curBytes)
			for _, needle := range []string{
				`model = "gpt-5"`,
				`[mcp_servers.existing-mcp]`,
				`[mcp_servers.gofastsh]`,
				`command = "C:\\tools\\gofastsh\\gofastsh.exe"`,
				`args = ["mcp"]`,
			} {
				if !strings.Contains(got, needle) {
					t.Errorf("codex config missing %q:\n%s", needle, got)
				}
			}
		case "opencode":
			if string(bakBytes) != seedOpenCode {
				t.Errorf("opencode backup content mismatch")
			}
			var parsed map[string]any
			if err := json.Unmarshal(curBytes, &parsed); err != nil {
				t.Fatalf("invalid JSON in opencode: %v", err)
			}
			if parsed["$schema"] != openCodeSchemaURL {
				t.Errorf("opencode lost $schema: %v", parsed["$schema"])
			}
			instr, ok := parsed["instructions"].([]any)
			if !ok || len(instr) != 1 || instr[0] != "C:/Users/demo/.config/opencode/rules/custom.md" {
				t.Errorf("opencode lost instructions: %v", parsed["instructions"])
			}
			mcpMap := parsed["mcp"].(map[string]any)
			if _, ok := mcpMap["existing-mcp"]; !ok {
				t.Errorf("opencode lost existing-mcp")
			}
			if _, flatExists := mcpMap["gofastsh"]; flatExists {
				t.Errorf("opencode V2 install must place gofastsh under mcp.servers, not flat mcp.gofastsh")
			}
			serversMap, ok := mcpMap["servers"].(map[string]any)
			if !ok {
				t.Fatalf("opencode missing mcp.servers map")
			}
			gf, ok := serversMap["gofastsh"].(map[string]any)
			if !ok {
				t.Fatalf("opencode missing mcp.servers.gofastsh entry")
			}
			if gf["type"] != "local" {
				t.Errorf("opencode type=%v, want local", gf["type"])
			}
			if _, hasEnabled := gf["enabled"]; hasEnabled {
				t.Errorf("opencode V2 Mcp.LocalConfigEncoded must not set disallowed 'enabled' key")
			}
			if gf["codemode"] != false {
				t.Errorf("opencode codemode=%v, want false", gf["codemode"])
			}
			if gf["protocol"] != "auto" {
				t.Errorf("opencode protocol=%v, want auto", gf["protocol"])
			}
			tObj, ok := gf["timeout"].(map[string]any)
			if !ok || tObj["startup"] != float64(openCodeV2StartupMs) || tObj["catalog"] != float64(openCodeV2CatalogMs) || tObj["execution"] != float64(openCodeV2ExecutionMs) {
				t.Errorf("opencode timeout=%v, want V2 timeout object", gf["timeout"])
			}
			cmdSlice := gf["command"].([]any)
			if len(cmdSlice) != 2 || cmdSlice[0] != exePath || cmdSlice[1] != "mcp" {
				t.Errorf("opencode command=%v, want [%q mcp]", cmdSlice, exePath)
			}
		default:
			if string(bakBytes) != seedJSON {
				t.Errorf("%s backup content mismatch", act.Client)
			}
			var parsed map[string]any
			if err := json.Unmarshal(curBytes, &parsed); err != nil {
				t.Fatalf("invalid JSON in %s: %v", act.Client, err)
			}
			if parsed["theme"] != "dark" {
				t.Errorf("%s lost unrelated top-level setting", act.Client)
			}
			servers := parsed["mcpServers"].(map[string]any)
			if _, ok := servers["existing-mcp"]; !ok {
				t.Errorf("%s lost existing-mcp", act.Client)
			}
			gf, ok := servers["gofastsh"].(map[string]any)
			if !ok {
				t.Fatalf("%s missing gofastsh entry", act.Client)
			}
			if gf["command"] != exePath {
				t.Errorf("%s command=%v, want %q", act.Client, gf["command"], exePath)
			}
			argsSlice := gf["args"].([]any)
			if len(argsSlice) != 1 || argsSlice[0] != "mcp" {
				t.Errorf("%s args=%v, want [mcp]", act.Client, argsSlice)
			}
		}
	}

	// 3. Dry-run Uninstall must make ZERO disk changes.
	dryUn, err := Uninstall(allClients, home, true)
	if err != nil {
		t.Fatalf("dry-run Uninstall failed: %v", err)
	}
	for _, act := range dryUn {
		if act.Status != "would_uninstall" {
			t.Errorf("dry-run uninstall %s status=%q, want would_uninstall", act.Client, act.Status)
		}
		cur, _ := os.ReadFile(act.ConfigPath)
		if !strings.Contains(string(cur), "gofastsh") {
			t.Errorf("dry-run uninstall removed gofastsh from %s", act.Client)
		}
	}

	// 4. Real Uninstall removes ONLY gofastsh while keeping existing-mcp intact.
	unActions, err := Uninstall(allClients, home, false)
	if err != nil {
		t.Fatalf("real Uninstall failed: %v", err)
	}
	for _, act := range unActions {
		if act.Status != "uninstalled" {
			t.Errorf("uninstall %s status=%q, want uninstalled", act.Client, act.Status)
		}
		curBytes, err := os.ReadFile(act.ConfigPath)
		if err != nil {
			t.Fatalf("read after uninstall %s: %v", act.Client, err)
		}
		switch act.Client {
		case "codex":
			got := string(curBytes)
			if strings.Contains(got, "gofastsh") {
				t.Errorf("codex config still contains gofastsh after uninstall:\n%s", got)
			}
			if !strings.Contains(got, "[mcp_servers.existing-mcp]") || !strings.Contains(got, `model = "gpt-5"`) {
				t.Errorf("codex config lost existing-mcp or model after uninstall:\n%s", got)
			}
		case "opencode":
			var parsed map[string]any
			if err := json.Unmarshal(curBytes, &parsed); err != nil {
				t.Fatalf("invalid JSON after uninstall opencode: %v", err)
			}
			if parsed["$schema"] != openCodeSchemaURL {
				t.Errorf("opencode lost $schema after uninstall")
			}
			mcpMap := parsed["mcp"].(map[string]any)
			if _, ok := mcpMap["gofastsh"]; ok {
				t.Errorf("opencode still contains flat gofastsh after uninstall")
			}
			if _, ok := mcpMap["servers"]; ok {
				t.Errorf("empty mcp.servers should be pruned when sibling flat entries remain")
			}
			if _, ok := mcpMap["existing-mcp"]; !ok {
				t.Errorf("opencode lost existing-mcp after uninstall")
			}
		default:
			var parsed map[string]any
			if err := json.Unmarshal(curBytes, &parsed); err != nil {
				t.Fatalf("invalid JSON after uninstall %s: %v", act.Client, err)
			}
			if parsed["theme"] != "dark" {
				t.Errorf("%s lost theme after uninstall", act.Client)
			}
			servers := parsed["mcpServers"].(map[string]any)
			if _, ok := servers["gofastsh"]; ok {
				t.Errorf("%s still contains gofastsh after uninstall", act.Client)
			}
			if _, ok := servers["existing-mcp"]; !ok {
				t.Errorf("%s lost existing-mcp after uninstall", act.Client)
			}
		}
	}
}

func TestInstallValidationAndCorruptJSONProtection(t *testing.T) {
	home := t.TempDir()

	// Reject unknown client before touching disk.
	if _, err := Install(`C:\gofastsh.exe`, []string{"unknown-ide"}, home, false); err == nil {
		t.Fatalf("expected error for unknown client")
	}

	// Reject malformed existing JSON without overwriting it.
	cursorPath := DefaultClientPaths(home)["cursor"]
	if err := os.MkdirAll(filepath.Dir(cursorPath), 0o755); err != nil {
		t.Fatalf("mkdir cursor: %v", err)
	}
	corrupt := "{not valid json"
	if err := os.WriteFile(cursorPath, []byte(corrupt), 0o600); err != nil {
		t.Fatalf("write corrupt cursor json: %v", err)
	}
	if _, err := Install(`C:\gofastsh.exe`, []string{"cursor"}, home, false); err == nil {
		t.Fatalf("expected error on corrupt existing JSON")
	}
	after, _ := os.ReadFile(cursorPath)
	if string(after) != corrupt {
		t.Fatalf("corrupt file was modified unexpectedly: %q", string(after))
	}
}

func TestCodexMiddleSectionRemoval(t *testing.T) {
	orig := `[mcp_servers.alpha]
command = "alpha"

[mcp_servers.gofastsh]
command = "C:\\old\\gofastsh.exe"
args = ["mcp"]

[mcp_servers.beta]
command = "beta"
`
	got, removed := removeCodexTOML(orig)
	if !removed {
		t.Fatalf("expected gofastsh section to be removed")
	}
	want := `[mcp_servers.alpha]
command = "alpha"

[mcp_servers.beta]
command = "beta"
`
	if got != want {
		t.Fatalf("unexpected TOML after middle removal:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestInstallOpenCodeFreshAndCustomFieldPreservation(t *testing.T) {
	home := t.TempDir()
	exe1 := `D:\tools\v1\gofastsh.exe`
	exe2 := `D:\tools\v2\gofastsh.exe`

	// Fresh install into nonexistent ~/.config/opencode/opencode.json writes canonical V2 mcp.servers.gofastsh.
	actions, err := Install(exe1, []string{"opencode"}, home, false)
	if err != nil {
		t.Fatalf("fresh opencode install: %v", err)
	}
	if len(actions) != 1 || actions[0].Status != "installed" || actions[0].BackupPath != "" {
		t.Fatalf("unexpected fresh action: %+v", actions)
	}

	cfgPath := DefaultClientPaths(home)["opencode"]
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read fresh opencode.json: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid fresh opencode.json: %v", err)
	}
	if parsed["$schema"] != openCodeSchemaURL {
		t.Fatalf("missing $schema on fresh opencode.json: %v", parsed["$schema"])
	}

	// Simulate user customizing V2 fields (pool, cwd, codemode, protocol, environment, timeout),
	// then re-installing with a new binary path.
	gf := parsed["mcp"].(map[string]any)["servers"].(map[string]any)["gofastsh"].(map[string]any)
	gf["environment"] = map[string]any{"GOFASTSH_ROOT": `D:\workspace`}
	gf["cwd"] = "~"
	gf["pool"] = true
	gf["codemode"] = true
	gf["protocol"] = "2026-07-28"
	gf["timeout"] = map[string]any{"startup": 45000, "catalog": 45000, "execution": 300000}
	customized, _ := json.MarshalIndent(parsed, "", "  ")
	if err := os.WriteFile(cfgPath, customized, 0o600); err != nil {
		t.Fatalf("write customized opencode.json: %v", err)
	}

	updActions, err := Install(exe2, []string{"opencode-v2"}, home, false)
	if err != nil {
		t.Fatalf("update opencode install: %v", err)
	}
	if len(updActions) != 1 || updActions[0].Status != "updated" || updActions[0].BackupPath == "" {
		t.Fatalf("unexpected update action: %+v", updActions)
	}

	raw2, _ := os.ReadFile(cfgPath)
	var parsed2 map[string]any
	if err := json.Unmarshal(raw2, &parsed2); err != nil {
		t.Fatalf("invalid updated opencode.json: %v", err)
	}
	gf2 := parsed2["mcp"].(map[string]any)["servers"].(map[string]any)["gofastsh"].(map[string]any)
	cmd2 := gf2["command"].([]any)
	if len(cmd2) != 2 || cmd2[0] != exe2 || cmd2[1] != "mcp" {
		t.Fatalf("command not updated: %v", cmd2)
	}
	if gf2["cwd"] != "~" || gf2["pool"] != true || gf2["codemode"] != true || gf2["protocol"] != "2026-07-28" {
		t.Fatalf("user V2 overrides were not preserved: %+v", gf2)
	}
	tObj := gf2["timeout"].(map[string]any)
	if tObj["execution"] != float64(300000) || tObj["startup"] != float64(45000) {
		t.Fatalf("custom V2 timeout was overwritten: %v", gf2["timeout"])
	}
	envMap, ok := gf2["environment"].(map[string]any)
	if !ok || envMap["GOFASTSH_ROOT"] != `D:\workspace` {
		t.Fatalf("custom environment was lost: %v", gf2["environment"])
	}
}

func TestInstallOpenCodeMigratesLegacyFlatToV2(t *testing.T) {
	home := t.TempDir()
	cfgPath := DefaultClientPaths(home)["opencode"]
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	seedV1 := `{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "pencil": {
      "type": "local",
      "command": ["C:\\pencil.exe"],
      "enabled": true
    },
    "gofastsh": {
      "type": "local",
      "command": ["D:\\old\\gofastsh.exe", "mcp"],
      "cwd": "D:\\work",
      "environment": {"GOFASTSH_SANDBOX": "1"},
      "enabled": false,
      "timeout": 45000
    }
  }
}
`
	if err := os.WriteFile(cfgPath, []byte(seedV1), 0o600); err != nil {
		t.Fatalf("seed v1: %v", err)
	}

	exe := `D:\search\gofastsh\gofastsh.exe`
	actions, err := Install(exe, []string{"opencode"}, home, false)
	if err != nil {
		t.Fatalf("migrate v1->v2: %v", err)
	}
	if len(actions) != 1 || actions[0].Status != "updated" {
		t.Fatalf("expected updated status on migration, got %+v", actions)
	}

	raw, _ := os.ReadFile(cfgPath)
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal migrated: %v", err)
	}
	mcpObj := parsed["mcp"].(map[string]any)
	if _, flatStillThere := mcpObj["gofastsh"]; flatStillThere {
		t.Fatalf("legacy flat mcp.gofastsh must be removed during V2 migration")
	}
	if _, pencilStillThere := mcpObj["pencil"]; !pencilStillThere {
		t.Fatalf("sibling flat mcp entry 'pencil' must be preserved untouched")
	}
	gf := mcpObj["servers"].(map[string]any)["gofastsh"].(map[string]any)
	if _, hasEnabled := gf["enabled"]; hasEnabled {
		t.Fatalf("migrated V2 entry must not contain disallowed 'enabled' key")
	}
	if gf["disabled"] != true {
		t.Fatalf("legacy enabled=false should migrate to disabled=true, got %+v", gf)
	}
	if gf["cwd"] != `D:\work` {
		t.Fatalf("migrated cwd=%v, want D:\\work", gf["cwd"])
	}
	if gf["environment"].(map[string]any)["GOFASTSH_SANDBOX"] != "1" {
		t.Fatalf("migrated environment lost: %v", gf["environment"])
	}
	tObj := gf["timeout"].(map[string]any)
	if tObj["execution"] != float64(45000) {
		t.Fatalf("migrated timeout=%v, want execution=45000", tObj)
	}
}

func TestInstallOpenCodeV1LegacyAlias(t *testing.T) {
	home := t.TempDir()
	exe := `D:\search\gofastsh\gofastsh.exe`
	actions, err := Install(exe, []string{"opencode-v1"}, home, false)
	if err != nil {
		t.Fatalf("install opencode-v1: %v", err)
	}
	if len(actions) != 1 || actions[0].Client != "opencode-v1" || actions[0].Status != "installed" {
		t.Fatalf("unexpected v1 action: %+v", actions)
	}
	raw, _ := os.ReadFile(DefaultClientPaths(home)["opencode"])
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal v1: %v", err)
	}
	gf := parsed["mcp"].(map[string]any)["gofastsh"].(map[string]any)
	if gf["enabled"] != true || gf["timeout"] != float64(openCodeV1TimeoutMs) {
		t.Fatalf("unexpected opencode-v1 entry: %+v", gf)
	}
}

func TestInstallOpenCodeV2ServersSchema(t *testing.T) {
	home := t.TempDir()
	cfgPath := DefaultClientPaths(home)["opencode"]
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	seedV2 := `{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "other": {
        "type": "local",
        "command": ["npx", "-y", "other-mcp"]
      }
    }
  }
}
`
	if err := os.WriteFile(cfgPath, []byte(seedV2), 0o600); err != nil {
		t.Fatalf("seed v2: %v", err)
	}

	exe := `D:\search\gofastsh\gofastsh.exe`
	actions, err := Install(exe, []string{"opencode"}, home, false)
	if err != nil {
		t.Fatalf("install v2: %v", err)
	}
	if len(actions) != 1 || actions[0].Status != "installed" {
		t.Fatalf("unexpected v2 action: %+v", actions)
	}

	raw, _ := os.ReadFile(cfgPath)
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal v2: %v", err)
	}
	mcpObj := parsed["mcp"].(map[string]any)
	if _, flatExists := mcpObj["gofastsh"]; flatExists {
		t.Fatalf("v2 config must place gofastsh under mcp.servers, not flat mcp.gofastsh")
	}
	servers := mcpObj["servers"].(map[string]any)
	if _, ok := servers["other"]; !ok {
		t.Fatalf("v2 install lost existing server")
	}
	gf := servers["gofastsh"].(map[string]any)
	if _, hasEnabled := gf["enabled"]; hasEnabled {
		t.Fatalf("v2 Mcp.LocalConfigEncoded must not set disallowed 'enabled' key")
	}
	if gf["type"] != "local" || gf["codemode"] != false || gf["protocol"] != "auto" {
		t.Fatalf("unexpected v2 fields: %+v", gf)
	}
	timeoutObj, ok := gf["timeout"].(map[string]any)
	if !ok || timeoutObj["execution"] != float64(openCodeV2ExecutionMs) {
		t.Fatalf("v2 timeout=%v, want {execution: %d}", gf["timeout"], openCodeV2ExecutionMs)
	}

	// Uninstall cleans mcp.servers.gofastsh while preserving other.
	unActs, err := Uninstall([]string{"opencode"}, home, false)
	if err != nil {
		t.Fatalf("uninstall v2: %v", err)
	}
	if len(unActs) != 1 || unActs[0].Status != "uninstalled" {
		t.Fatalf("unexpected v2 uninstall action: %+v", unActs)
	}
	rawAfter, _ := os.ReadFile(cfgPath)
	var parsedAfter map[string]any
	if err := json.Unmarshal(rawAfter, &parsedAfter); err != nil {
		t.Fatalf("unmarshal after v2 uninstall: %v", err)
	}
	serversAfter := parsedAfter["mcp"].(map[string]any)["servers"].(map[string]any)
	if _, exists := serversAfter["gofastsh"]; exists {
		t.Fatalf("gofastsh still present in mcp.servers after uninstall")
	}
	if _, exists := serversAfter["other"]; !exists {
		t.Fatalf("existing server lost after v2 uninstall")
	}
}

func TestInstallOpenCodeJSONCAndCorruptProtection(t *testing.T) {
	home := t.TempDir()
	cfgPath := DefaultClientPaths(home)["opencode"]
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Include UTF-8 BOM, // comment, /* block */ comment, URL containing //, escaped backslashes, and trailing commas.
	jsonc := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{
  // OpenCode schema URL must not be mangled by // comment stripping
  "$schema": "https://opencode.ai/config.json",
  /* Multi-line
     block comment */
  "mcp": {
    "pencil": {
      "type": "local",
      "command": ["C:\\Users\\demo\\tool.exe", "--flag"], // inline comment
      "enabled": true,
    },
  },
}
`)...)
	if err := os.WriteFile(cfgPath, jsonc, 0o600); err != nil {
		t.Fatalf("write jsonc: %v", err)
	}

	if _, err := Install(`D:\gofastsh.exe`, []string{"opencode"}, home, false); err != nil {
		t.Fatalf("install over JSONC failed: %v", err)
	}

	raw, _ := os.ReadFile(cfgPath)
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid JSON after JSONC install: %v", err)
	}
	if parsed["$schema"] != "https://opencode.ai/config.json" {
		t.Fatalf("$schema URL mangled: %v", parsed["$schema"])
	}
	pencil := parsed["mcp"].(map[string]any)["pencil"].(map[string]any)
	if pencil["command"].([]any)[0] != `C:\Users\demo\tool.exe` {
		t.Fatalf("existing escaped Windows path mangled: %v", pencil["command"])
	}
	if _, ok := parsed["mcp"].(map[string]any)["servers"].(map[string]any)["gofastsh"]; !ok {
		t.Fatalf("mcp.servers.gofastsh missing after JSONC install")
	}

	// Unterminated block comment / corrupt JSON must fail without touching disk.
	corrupt := `{"$schema": "https://opencode.ai/config.json", /* unterminated`
	if err := os.WriteFile(cfgPath, []byte(corrupt), 0o600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}
	if _, err := Install(`D:\gofastsh.exe`, []string{"opencode"}, home, false); err == nil {
		t.Fatalf("expected error on corrupt opencode JSONC")
	}
	after, _ := os.ReadFile(cfgPath)
	if string(after) != corrupt {
		t.Fatalf("corrupt opencode file was modified: %q", string(after))
	}
}

func TestOpenCodeSkillLifecycleAndUserProtection(t *testing.T) {
	home := t.TempDir()
	skillPath := OpenCodeSkillPath(home)

	// Dry-run makes zero disk changes.
	dryAct, err := InstallOpenCodeSkill(home, true)
	if err != nil {
		t.Fatalf("dry-run skill install: %v", err)
	}
	if dryAct.Status != "would_install" {
		t.Fatalf("dry-run skill status=%q, want would_install", dryAct.Status)
	}
	if _, err := os.Stat(skillPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not write skill file")
	}

	// Real skill install writes valid OpenCode SKILL.md frontmatter and managed marker.
	act, err := InstallOpenCodeSkill(home, false)
	if err != nil {
		t.Fatalf("real skill install: %v", err)
	}
	if act.Status != "installed" {
		t.Fatalf("skill status=%q, want installed", act.Status)
	}
	data, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("read skill: %v", err)
	}
	text := string(data)
	for _, needle := range []string{"name: gofastsh", "description:", openCodeSkillMarker, "run_batch"} {
		if !strings.Contains(text, needle) {
			t.Errorf("SKILL.md missing %q", needle)
		}
	}

	// Uninstall([]string{"opencode"}, ...) automatically cleans up the managed skill too.
	unActs, err := Uninstall([]string{"opencode"}, home, false)
	if err != nil {
		t.Fatalf("uninstall opencode with skill: %v", err)
	}
	foundSkillUninstall := false
	for _, a := range unActs {
		if a.Client == "opencode-skill" && a.Status == "uninstalled" {
			foundSkillUninstall = true
		}
	}
	if !foundSkillUninstall {
		t.Fatalf("expected opencode-skill uninstalled action, got %+v", unActs)
	}
	if _, err := os.Stat(skillPath); !os.IsNotExist(err) {
		t.Fatalf("managed skill file still exists after uninstall")
	}

	// A user-authored skill without the gofastsh marker must NEVER be deleted.
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		t.Fatalf("mkdir custom skill: %v", err)
	}
	custom := "---\nname: gofastsh\ndescription: user custom skill\n---\nKeep me.\n"
	if err := os.WriteFile(skillPath, []byte(custom), 0o644); err != nil {
		t.Fatalf("write custom skill: %v", err)
	}
	skipAct, err := UninstallOpenCodeSkill(home, false)
	if err != nil {
		t.Fatalf("uninstall custom skill: %v", err)
	}
	if skipAct.Status != "not_installed" {
		t.Fatalf("custom skill status=%q, want not_installed", skipAct.Status)
	}
	stillThere, err := os.ReadFile(skillPath)
	if err != nil || string(stillThere) != custom {
		t.Fatalf("user-authored skill was unexpectedly altered or deleted")
	}
}
