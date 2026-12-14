package models

import "testing"

func TestCodeBuddyCodeModeModels(t *testing.T) {
	for _, tc := range []struct {
		name       string
		id         string
		configured []string
		providers  []string
		baseRoute  bool
		want       bool
	}{
		{name: "default disabled", id: "deepseek-v4.1-flash", providers: []string{"codebuddy"}},
		{name: "explicit empty", id: "deepseek-v4.1-flash", configured: []string{}, providers: []string{"codebuddy"}},
		{name: "GLM opt in", id: "glm-5.3-flash", configured: []string{"glm-5.3-flash"}, providers: []string{"codebuddy"}, want: true},
		{name: "base matches prefix", id: "cb/glm-5.3-flash", configured: []string{"glm-5.3-flash"}, providers: []string{"codebuddy"}, want: true},
		{name: "base route resolves alias", id: "cb/glm-5.3-flash", configured: []string{"cb/glm-5.3-flash"}, providers: []string{"codebuddy"}, baseRoute: true, want: true},
		{name: "exact alias", id: "cb/my-model", configured: []string{"cb/my-model"}, providers: []string{"codebuddy"}, want: true},
		{name: "trim whitespace", id: "glm-5.3-flash", configured: []string{"", " glm-5.3-flash "}, providers: []string{"CodeBuddy", "codebuddy"}, want: true},
		{name: "no wildcard", id: "glm-5.3-flash", configured: []string{"glm-*"}, providers: []string{"codebuddy"}},
		{name: "case sensitive", id: "glm-5.3-flash", configured: []string{"GLM-5.3-FLASH"}, providers: []string{"codebuddy"}},
		{name: "mixed veto", id: "glm-5.3-flash", configured: []string{"glm-5.3-flash"}, providers: []string{"codebuddy", "codex"}},
		{name: "mixed alias overrides pure base", id: "cb/glm-5.3-flash", configured: []string{"glm-5.3-flash"}, providers: []string{"codebuddy", "codex"}},
		{name: "unknown veto", id: "glm-5.3-flash", configured: []string{"glm-5.3-flash"}},
		{name: "unknown member veto", id: "glm-5.3-flash", configured: []string{"glm-5.3-flash"}, providers: []string{"codebuddy", ""}},
		{name: "other provider", id: "glm-5.3-flash", configured: []string{"glm-5.3-flash"}, providers: []string{"openai-compatibility"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers := func(id string) []string {
				if (!tc.baseRoute && id == tc.id) || (tc.baseRoute && id == codexClientBaseModelID(tc.id)) {
					return tc.providers
				}
				if id == codexClientBaseModelID(tc.id) && id != tc.id {
					return []string{"codebuddy"}
				}
				return nil
			}
			payload := BuildResponseForClient([]map[string]any{{"id": tc.id}}, providers, false, "0.163.0-alpha.10.2")
			ApplyCodeBuddyCodeMode(payload, providers, tc.configured)
			entries := payload["models"].([]map[string]any)
			if len(entries) != 1 {
				t.Fatalf("models = %v", entries)
			}
			wantMode := "direct"
			if tc.want {
				wantMode = "code_mode_only"
			}
			if entry := entries[0]; entry["tool_mode"] != wantMode || entry["use_responses_lite"] != tc.want {
				t.Fatalf("mode = %v, lite = %v; want %s, %t", entry["tool_mode"], entry["use_responses_lite"], wantMode, tc.want)
			}
		})
	}
}
