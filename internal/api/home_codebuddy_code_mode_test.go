package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	responsesclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/responses"
)

func TestHomeCodexClientModelsCodeBuddyCodeMode(t *testing.T) {
	server := newTestServer(t)
	server.cfg.Home.Enabled = true
	server.cfg.Client.Codex.CodeBuddyCodeModeModels = []string{"home-code-mode", "mixed-code-mode"}
	engine := gin.New()
	engine.GET("/v1/models", server.unifiedModelsHandler(nil, nil))
	client := newHomeCatalogClient(t, `{"codebuddy":[{"id":"home-code-mode"},{"id":"mixed-code-mode"}],"codex":[{"id":"mixed-code-mode"}]}`)
	previousHome := home.Current()
	home.SetCurrent(client)
	t.Cleanup(func() { home.SetCurrent(previousHome) })
	previousSearch := responsesclaude.ClientToolSearchEnabled()
	t.Cleanup(func() { responsesclaude.SetClientToolSearchEnabled(previousSearch) })
	for _, searchEnabled := range []bool{false, true} {
		responsesclaude.SetClientToolSearchEnabled(searchEnabled)
		request := httptest.NewRequest(http.MethodGet, "/v1/models?client_version=0.163.0-alpha.10.2", nil)
		request.Header.Set("Authorization", "Bearer scoped-key")
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
		}
		body := recorder.Body.Bytes()
		if got := ojson.GetBytes(body, `models.#(slug=="home-code-mode").tool_mode`).String(); got != "code_mode_only" {
			t.Fatalf("search=%t: CodeBuddy tool_mode = %q, body=%s", searchEnabled, got, body)
		}
		if !ojson.GetBytes(body, `models.#(slug=="home-code-mode").use_responses_lite`).Bool() {
			t.Fatalf("search=%t: CodeBuddy Responses Lite disabled", searchEnabled)
		}
		// Compare the mixed route to the unconfigured catalog, since Home preserves template capabilities.
		server.cfg.Client.Codex.CodeBuddyCodeModeModels = nil
		baseline := httptest.NewRecorder()
		engine.ServeHTTP(baseline, request.Clone(request.Context()))
		if baseline.Code != http.StatusOK {
			t.Fatalf("baseline status = %d", baseline.Code)
		}
		for _, field := range []string{"tool_mode", "use_responses_lite"} {
			path := `models.#(slug=="mixed-code-mode").` + field
			if ojson.GetBytes(body, path).Raw != ojson.GetBytes(baseline.Body.Bytes(), path).Raw {
				t.Fatalf("search=%t: configured override changed mixed route %s", searchEnabled, field)
			}
		}
		server.cfg.Client.Codex.CodeBuddyCodeModeModels = []string{"home-code-mode", "mixed-code-mode"}
	}
}
