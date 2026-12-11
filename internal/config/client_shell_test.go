package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/json"
)

func TestClientCodexShellCompatibilityConfig(t *testing.T) {
	for _, shell := range []string{"", "powershell", "pwsh"} {
		t.Run("shell="+shell, func(t *testing.T) {
			raw := []byte("config-version: 8\nclient:\n  codex:\n    shell-compatibility: \"" + shell + "\"\n")
			if errValidate := ValidateV8Config(raw); errValidate != nil {
				t.Fatal(errValidate)
			}
			cfg, errParse := ParseConfigBytes(raw)
			if errParse != nil {
				t.Fatal(errParse)
			}
			if cfg.Client.Codex.ShellCompatibility != shell || cfg.ForAPIKey().Client.Codex.ShellCompatibility != shell {
				t.Fatal("client shell setting lost during parsing or API-key projection")
			}
			encoded, errMarshal := json.Marshal(cfg)
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			var restored Config
			if errUnmarshal := json.Unmarshal(encoded, &restored); errUnmarshal != nil {
				t.Fatal(errUnmarshal)
			}
			if restored.Client.Codex.ShellCompatibility != shell {
				t.Fatal("JSON round trip lost client shell setting")
			}
			path := filepath.Join(t.TempDir(), "config.yaml")
			if errWrite := os.WriteFile(path, raw, 0600); errWrite != nil {
				t.Fatal(errWrite)
			}
			if errSave := SaveConfigPreserveComments(path, cfg, true); errSave != nil {
				t.Fatal(errSave)
			}
			loaded, errLoad := LoadConfig(path)
			if errLoad != nil {
				t.Fatal(errLoad)
			}
			if loaded.Client.Codex.ShellCompatibility != shell {
				t.Fatal("config save/load lost client shell setting")
			}
		})
	}
	if errValidate := ValidateV8Config([]byte("client: {codex: {shell-compatibility: bash}}\n")); errValidate == nil {
		t.Fatal("accepted unsupported compatibility shell")
	}
	if _, errParse := ParseConfigBytes([]byte("client: {codex: {shell-compatibility: bash}}\n")); errParse == nil {
		t.Fatal("loaded unsupported compatibility shell")
	}
}

func TestClientCodexDeduplicateToolArgumentsConfig(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		raw := []byte("client:\n  codex:\n    deduplicate-tool-arguments: false\n")
		if enabled {
			raw = []byte("client:\n  codex:\n    deduplicate-tool-arguments: true\n")
		}
		if errValidate := ValidateV8Config(raw); errValidate != nil {
			t.Fatal(errValidate)
		}
		cfg, errParse := ParseConfigBytes(raw)
		if errParse != nil {
			t.Fatal(errParse)
		}
		encoded, errMarshal := json.Marshal(cfg.ForAPIKey())
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		var restored SDKConfig
		if errUnmarshal := json.Unmarshal(encoded, &restored); errUnmarshal != nil {
			t.Fatal(errUnmarshal)
		}
		if cfg.Client.Codex.DeduplicateToolArguments != enabled || restored.Client.Codex.DeduplicateToolArguments != enabled {
			t.Fatal("deduplication setting lost in config or API-key projection")
		}
		path := filepath.Join(t.TempDir(), "config.yaml")
		if errWrite := os.WriteFile(path, raw, 0600); errWrite != nil {
			t.Fatal(errWrite)
		}
		if errSave := SaveConfigPreserveComments(path, cfg, true); errSave != nil {
			t.Fatal(errSave)
		}
		loaded, errLoad := LoadConfig(path)
		if errLoad != nil || loaded.Client.Codex.DeduplicateToolArguments != enabled {
			t.Fatalf("config round trip failed: %v", errLoad)
		}
	}
}
