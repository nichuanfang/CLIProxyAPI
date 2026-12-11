package openai

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestCodexToolCompatibilityDuplicateArguments(t *testing.T) {
	for _, tc := range []struct {
		name, before, want string
	}{
		{"workdir", `{"cmd":"rg --files","workdir":"D:\\workspace","workdir":"D:\\workspace"}`, `{"cmd":"rg --files","workdir":"D:\\workspace"}`},
		{"permissions", `{"sandbox_permissions":"use_default","sandbox_permissions":"use_default","prefix_rule":[],"prefix_rule":[]}`, `{"sandbox_permissions":"use_default","prefix_rule":[]}`},
		{"precision", `{"n":9007199254740993,"n":9007199254740993}`, `{"n":9007199254740993}`},
		{"escaped-key-and-value", `{"a.b":"x","a\u002eb":"\u0078","":"value","":"value"}`, `{"a.b":"x","":"value"}`},
		{"nested-untouched", `{"x":{"k":1,"k":1},"n":1,"n":1}`, `{"x":{"k":1,"k":1},"n":1}`},
		{"conflict", `{"workdir":"D:\\a","workdir":"D:\\b"}`, ""},
		{"permission-conflict", `{"sandbox_permissions":"use_default","sandbox_permissions":"require_escalated"}`, ""},
		{"numeric-conflict", `{"n":9007199254740992,"n":9007199254740993}`, ""},
		{"numeric-spelling", `{"n":1,"n":1.0}`, ""},
		{"type-conflict", `{"n":1,"n":"1"}`, ""},
		{"partial-conflict", `{"a":1,"a":1,"b":1,"b":2}`, ""},
		{"unchanged", ` { "n" : 9007199254740993 } `, ""},
		{"array", `[{"a":1,"a":1}]`, ""},
		{"invalid", `{"a":1,`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.want
			if want == "" {
				want = tc.before
			}
			got := newCodexToolCompatibility("", true).repairArguments(tc.before, false)
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			if gotDisabled := newCodexToolCompatibility("", false).repairArguments(tc.before, false); gotDisabled != tc.before {
				t.Fatal("disabled deduplication changed arguments")
			}
		})
	}
}

func TestCodexToolCompatibilityDuplicateShellOrdering(t *testing.T) {
	s := newCodexToolCompatibility("powershell", true)
	before := `{"cmd":"Get-Content file","shell":"bash","shell":"bash","n":9007199254740993}`
	got := s.repairArguments(before, true)
	if got != `{"cmd":"Get-Content file","shell":"powershell","n":9007199254740993}` {
		t.Fatalf("deduplication and shell repair did not compose: %s", got)
	}
	for _, conflict := range []string{
		`{"cmd":"Get-Content file","shell":"bash","shell":"pwsh"}`,
		`{"cmd":"Get-Content file","shell":"bash","sandbox_permissions":"use_default","sandbox_permissions":"require_escalated"}`,
	} {
		if got := s.repairArguments(conflict, true); got != conflict {
			t.Fatalf("shell repair masked conflicting fields: %s", got)
		}
	}
	if got := s.repairArguments(before, false); ojson.Get(got, "shell").String() != "bash" {
		t.Fatal("shell changed on an unrelated tool")
	}
}

func duplicateToolEvents(arguments string) [][]byte {
	events := shellTestEvents()
	for i, event := range events {
		doc := ojson.NewDoc(event)
		switch i {
		case 1:
			_ = doc.Set("item.name", "other_tool")
		case 2:
			_ = doc.Set("delta", arguments[:len(arguments)/2])
		case 4:
			_ = doc.Set("delta", arguments[len(arguments)/2:])
		case 5:
			_ = doc.Set("arguments", arguments)
		case 6:
			_ = doc.Set("item.name", "other_tool")
			_ = doc.Set("item.arguments", arguments)
		case 7:
			_ = doc.Set("response.output.0.name", "other_tool")
			_ = doc.Set("response.output.0.arguments", arguments)
		}
		events[i] = doc.Bytes()
	}
	return events
}

func checkDuplicateToolEvents(t *testing.T, events [][]byte, want string) {
	t.Helper()
	if len(events) != 8 {
		t.Fatalf("got %d events, want 8", len(events))
	}
	var delta strings.Builder
	for i, event := range events {
		root := ojson.ParseBytes(event)
		if root.Get("sequence_number").Int() != int64(i) {
			t.Fatalf("event order changed: %s", event)
		}
		switch i {
		case 2, 4:
			delta.WriteString(root.Get("delta").String())
		case 5:
			if root.Get("arguments").String() != want {
				t.Fatalf("arguments.done differs: %s", event)
			}
		case 6:
			if root.Get("item.arguments").String() != want {
				t.Fatalf("item.done differs: %s", event)
			}
		case 7:
			if root.Get("response.output.0.arguments").String() != want {
				t.Fatalf("completion differs: %s", event)
			}
		}
	}
	if delta.String() != want {
		t.Fatalf("deltas differ: %s", delta.String())
	}
}

func TestCodexToolCompatibilityDuplicateTransports(t *testing.T) {
	for _, before := range []string{`{"n":9007199254740993,"n":9007199254740993}`, `{"n":1,"n":2}`} {
		want := before
		if strings.Contains(before, "9007199254740993") {
			want = `{"n":9007199254740993}`
		}
		events := duplicateToolEvents(before)
		for _, sse := range []bool{false, true} {
			s := newCodexToolCompatibility("", true)
			var got [][]byte
			for _, event := range events {
				if !sse {
					got = append(got, s.event(event)...)
					continue
				}
				frame := append(append([]byte("data: "), event...), '\n', '\n')
				for _, out := range s.sseFrame(frame) {
					payload, _ := responsesSSEDataPayload(out)
					got = append(got, payload)
				}
			}
			checkDuplicateToolEvents(t, got, want)
		}
		response := []byte(ojson.GetBytes(events[7], "response").Raw)
		got := newCodexToolCompatibility("", true).response(response)
		if ojson.GetBytes(got, "output.0.arguments").String() != want {
			t.Fatalf("non-stream arguments differ: %s", got)
		}
		if bytes.Equal(got, response) != (before == want) {
			t.Fatal("non-stream passthrough changed unexpectedly")
		}
	}
}

func TestCodexToolCompatibilityDuplicateHTTPAndConfigUpdate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	before := `{"shell":"bash","n":9007199254740993,"n":9007199254740993}`
	response := []byte(ojson.GetBytes(duplicateToolEvents(before)[7], "response").Raw)
	executor := &shellResponseExecutor{payload: response}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: "tool-dedup-http", Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "tool-dedup-model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.POST("/v1/responses", h.Responses)
	for _, tc := range []struct{ enabled, codex bool }{{false, true}, {true, true}, {true, false}, {false, true}} {
		cfg := &sdkconfig.SDKConfig{}
		cfg.Client.Codex.DeduplicateToolArguments = tc.enabled
		h.UpdateClients(cfg)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"tool-dedup-model","input":"hello"}`))
		if tc.codex {
			req.Header.Set("User-Agent", "codex_cli_rs/0.177.0")
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		want := before
		if tc.enabled && tc.codex {
			want = `{"shell":"bash","n":9007199254740993}`
		}
		if recorder.Code != http.StatusOK || ojson.GetBytes(recorder.Body.Bytes(), "output.0.arguments").String() != want {
			t.Fatalf("settings=%+v: status=%d body=%s", tc, recorder.Code, recorder.Body.String())
		}
	}
}

func TestCodexToolCompatibilityDuplicateWebsocket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	before := `{"prefix_rule":[],"prefix_rule":[],"sandbox_permissions":"use_default","sandbox_permissions":"use_default"}`
	serverResult := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := responsesWebsocketUpgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			serverResult <- errUpgrade
			return
		}
		defer func() { _ = conn.Close() }()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = r
		cfg := &sdkconfig.SDKConfig{}
		cfg.Client.Codex.DeduplicateToolArguments = true
		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(cfg, nil))
		data := make(chan []byte, 8)
		for _, event := range duplicateToolEvents(before) {
			data <- event
		}
		close(data)
		output, _, _, errMsg, errForward := h.forwardResponsesWebsocket(c, newResponsesWebsocketWriter(conn), func(...interface{}) {}, data, make(chan *interfaces.ErrorMessage), newInMemoryWebsocketTimelineLog(), "dedup-test")
		if errMsg != nil {
			serverResult <- errMsg.Error
		} else if errForward != nil {
			serverResult <- errForward
		} else if ojson.GetBytes(output, "0.arguments").String() != `{"prefix_rule":[],"sandbox_permissions":"use_default"}` {
			serverResult <- fmt.Errorf("websocket replay retained duplicate fields: %s", output)
		} else {
			serverResult <- nil
		}
	}))
	defer server.Close()
	conn, _, errDial := websocket.DefaultDialer.DialContext(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), http.Header{"User-Agent": {"codex_cli_rs/0.177.0"}})
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() { _ = conn.Close() }()
	var events [][]byte
	for range 8 {
		_, body, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatal(errRead)
		}
		events = append(events, body)
	}
	checkDuplicateToolEvents(t, events, `{"prefix_rule":[],"sandbox_permissions":"use_default"}`)
	if errServer := <-serverResult; errServer != nil {
		t.Fatal(errServer)
	}
}
