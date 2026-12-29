package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestEnsureCodeBuddyReasoningEffort(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(t.Name(), "codebuddy", []*registry.ModelInfo{
		{ID: "test-codebuddy-required", Type: "codebuddy", Thinking: &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}}},
		{ID: "test-codebuddy-turbo", Type: "codebuddy", Thinking: &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}}},
		{ID: "test-codebuddy-optional", Type: "codebuddy", Thinking: &registry.ThinkingSupport{Levels: []string{"none", "medium"}, ZeroAllowed: true}},
	})
	t.Cleanup(func() { modelRegistry.UnregisterClient(t.Name()) })

	tests := []struct {
		name    string
		payload string
		model   string
		want    string
	}{
		{
			name:    "adds default for model requiring effort",
			payload: `{"model":"test-codebuddy-required","messages":[]}`,
			model:   "test-codebuddy-required",
			want:    "medium",
		},
		{
			name:    "adds default for turbo model requiring effort",
			payload: `{"model":"test-codebuddy-turbo"}`,
			model:   "test-codebuddy-turbo",
			want:    "medium",
		},
		{
			name:    "replaces explicit none",
			payload: `{"model":"test-codebuddy-required","reasoning_effort":"none"}`,
			model:   "test-codebuddy-required",
			want:    "medium",
		},
		{
			name:    "keeps explicit level",
			payload: `{"model":"test-codebuddy-required","reasoning_effort":"max"}`,
			model:   "test-codebuddy-required",
			want:    "max",
		},
		{
			name:    "leaves other models untouched",
			payload: `{"model":"test-codebuddy-optional"}`,
			model:   "test-codebuddy-optional",
			want:    "",
		},
		{
			name:    "leaves invalid payload untouched",
			payload: `not json`,
			model:   "test-codebuddy-required",
			want:    "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := EnsureCodeBuddyReasoningEffort([]byte(tc.payload), tc.model)
			effort := ojson.GetBytes(got, "reasoning_effort").String()
			if effort != tc.want {
				t.Fatalf("reasoning_effort = %q, want %q (payload=%s)", effort, tc.want, got)
			}
		})
	}
}

// TestEnsureCodeBuddyReasoningEffortFollowsCatalog guards against the required
// model list drifting from the catalog: a CodeBuddy model that cannot disable
// thinking needs the default even when it was added by a remote refresh.
func TestEnsureCodeBuddyReasoningEffortFollowsCatalog(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(t.Name(), "codebuddy", []*registry.ModelInfo{
		{
			ID:   "future-coded-model",
			Type: "codebuddy",
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"low", "medium", "high"},
			},
		},
		{
			ID:   "future-optional-model",
			Type: "codebuddy",
			Thinking: &registry.ThinkingSupport{
				Levels:      []string{"low", "medium", "high", "none"},
				ZeroAllowed: true,
			},
		},
	})
	t.Cleanup(func() { modelRegistry.UnregisterClient(t.Name()) })

	for _, tc := range []struct {
		model string
		want  string
	}{
		{model: "future-coded-model", want: codeBuddyDefaultReasoningEffort},
		{model: "future-optional-model", want: ""},
		{model: "unregistered-model", want: ""},
	} {
		t.Run(tc.model, func(t *testing.T) {
			got := EnsureCodeBuddyReasoningEffort([]byte(`{"model":"`+tc.model+`"}`), tc.model)
			if effort := ojson.GetBytes(got, "reasoning_effort").String(); effort != tc.want {
				t.Fatalf("reasoning_effort = %q, want %q (payload=%s)", effort, tc.want, got)
			}
		})
	}
}
