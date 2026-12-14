package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MoeForge/moego/json"
)

func TestClientCodexCodeBuddyCodeModeModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{raw: "config-version: 8\n"},
		{raw: "client: {codex: {codebuddy-code-mode-models: []}}\n", want: []string{}},
		{raw: "client: {codex: {codebuddy-code-mode-models: [deepseek-v4.1-flash, glm-5.3-flash]}}\n", want: []string{"deepseek-v4.1-flash", "glm-5.3-flash"}},
	} {
		raw, want := tc.raw, tc.want
		if errValidate := ValidateV8Config([]byte(raw)); errValidate != nil {
			t.Fatalf("validate: %v", errValidate)
		}
		cfg, errParse := ParseConfigBytes([]byte(raw))
		if errParse != nil {
			t.Fatalf("parse: %v", errParse)
		}
		if !slices.Equal(cfg.Client.Codex.CodeBuddyCodeModeModels, want) {
			t.Fatalf("model list = %v, want %v", cfg.Client.Codex.CodeBuddyCodeModeModels, want)
		}
		encoded, errMarshal := json.Marshal(cfg)
		if errMarshal != nil {
			t.Fatalf("marshal: %v", errMarshal)
		}
		var decoded Config
		if errUnmarshal := json.Unmarshal(encoded, &decoded); errUnmarshal != nil {
			t.Fatalf("unmarshal: %v", errUnmarshal)
		}
		if !slices.Equal(decoded.Client.Codex.CodeBuddyCodeModeModels, want) || !slices.Equal(cfg.ForAPIKey().Client.Codex.CodeBuddyCodeModeModels, want) {
			t.Fatal("JSON round trip or API-key scoping changed the list")
		}
		if errWrite := os.WriteFile(path, []byte(raw), 0600); errWrite != nil {
			t.Fatalf("write: %v", errWrite)
		}
		for _, models := range [][]string{want, {"future-model"}, {}} {
			cfg.Client.Codex.CodeBuddyCodeModeModels = models
			if errSave := SaveConfigPreserveComments(path, cfg, true); errSave != nil {
				t.Fatalf("save: %v", errSave)
			}
			loaded, errLoad := LoadConfig(path)
			if errLoad != nil {
				t.Fatalf("load: %v", errLoad)
			}
			if !slices.Equal(loaded.Client.Codex.CodeBuddyCodeModeModels, models) {
				t.Fatalf("saved list = %v, want %v", loaded.Client.Codex.CodeBuddyCodeModeModels, models)
			}
		}
	}
	for _, raw := range []string{
		"client: {codex: {codebuddy-code-mode-models: false}}",
		"client: {codex: {codebuddy-code-mode-models: model}}",
	} {
		if errValidate := ValidateV8Config([]byte(raw)); errValidate == nil {
			t.Fatalf("accepted invalid config %q", raw)
		}
	}
}
