package openai

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func TestCodexClientModelsCodeBuddyCodeModeFollowsConfig(t *testing.T) {
	const clientID = "catalog-codebuddy-code-mode"
	const modelID = "cb/catalog-code-mode-test"
	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(clientID, "codebuddy", []*registry.ModelInfo{{ID: modelID}})
	t.Cleanup(func() { modelRegistry.UnregisterClient(clientID) })
	base := handlers.NewBaseAPIHandlers(&config.SDKConfig{}, nil)
	handler := NewOpenAIAPIHandler(base)
	for _, models := range [][]string{nil, {"catalog-code-mode-test"}, {"cb/catalog-code-mode-test"}, {}} {
		cfg := &config.SDKConfig{}
		cfg.Client.Codex.CodeBuddyCodeModeModels = models
		base.UpdateClients(cfg)
		payload := handler.codexClientModelsResponse("0.163.0-alpha.10.2")
		found := false
		for _, entry := range payload["models"].([]map[string]any) {
			if entry["slug"] != modelID {
				continue
			}
			found = true
			wantMode := "direct"
			wantLite := len(models) != 0
			if wantLite {
				wantMode = "code_mode_only"
			}
			if entry["tool_mode"] != wantMode || entry["use_responses_lite"] != wantLite {
				t.Fatalf("configured %v: mode = %v, lite = %v; want %s, %t", models, entry["tool_mode"], entry["use_responses_lite"], wantMode, wantLite)
			}
		}
		if !found {
			t.Fatalf("missing model %q", modelID)
		}
	}
}
