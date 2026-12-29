package openai

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const diagnosticRequest = `{"model":"diagnostic-model","tools":[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec","description":"PRIVATE-SCHEMA"}]}]}`

func newDiagnosticTestPair() (*responsesStreamDiagnostics, *logtest.Hook) {
	logger, hook := logtest.NewNullLogger()
	return newResponsesStreamDiagnostics(log.NewEntry(logger).WithField("request_id", "diagnostic-test"), []byte(diagnosticRequest), "sse"), hook
}

func TestResponsesStreamDiagnosticsTextLifecycle(t *testing.T) {
	cases := []struct {
		name   string
		events []string
		want   string
	}{
		{
			name:   "missing item",
			events: []string{`{"type":"response.output_text.delta","item_id":"msg-1","delta":"PRIVATE-TEXT"}`},
			want:   "text_delta_without_item",
		},
		{
			name: "closed item",
			events: []string{
				`{"type":"response.output_item.added","item":{"id":"msg-1","type":"message"}}`,
				`{"type":"response.output_item.done","item":{"id":"msg-1","type":"message"}}`,
				`{"type":"response.output_text.delta","item_id":"msg-1","delta":"PRIVATE-TEXT"}`,
			},
			want: "text_delta_after_item_done",
		},
		{
			name: "wrong item type",
			events: []string{
				`{"type":"response.output_item.added","item":{"id":"rs-1","type":"reasoning"}}`,
				`{"type":"response.output_text.delta","item_id":"rs-1","delta":"PRIVATE-TEXT"}`,
			},
			want: "text_delta_for_non_message",
		},
		{
			name: "terminal response",
			events: []string{
				`{"type":"response.completed","response":{"output":[]}}`,
				`{"type":"response.output_text.delta","item_id":"msg-1","delta":"PRIVATE-TEXT"}`,
			},
			want: "text_delta_after_response_done",
		},
		{
			name: "index-only delta",
			events: []string{
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg-1","type":"message"}}`,
				`{"type":"response.output_text.delta","output_index":0,"delta":"PRIVATE-TEXT"}`,
			},
		},
		{
			name: "response reset reuses index and item ID",
			events: []string{
				`{"type":"response.created","response":{"id":"resp-1"}}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg-1","type":"message"}}`,
				`{"type":"response.created","response":{"id":"resp-2"}}`,
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg-1","type":"message"}}`,
				`{"type":"response.output_text.delta","item_id":"msg-1","output_index":0,"delta":"PRIVATE-TEXT"}`,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pair, hook := newDiagnosticTestPair()
			for _, event := range tc.events {
				pair.observe("downstream", []byte(event), "")
			}
			entries := hook.AllEntries()
			if tc.want == "" {
				if len(entries) != 0 {
					t.Fatalf("valid lifecycle produced %d diagnostics", len(entries))
				}
				return
			}
			if len(entries) != 1 || entries[0].Data["diagnostic"] != tc.want {
				t.Fatalf("diagnostic mismatch: entries=%v, want=%s", entries, tc.want)
			}
			if strings.Contains(fmt.Sprint(entries[0].Data), "PRIVATE-TEXT") {
				t.Fatal("diagnostic retained response content")
			}
		})
	}
}

func TestResponsesStreamDiagnosticsUnknownToolIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, namespace string
		want            bool
	}{
		{name: "exec", namespace: "functions"},
		{name: "functions.exec"},
		{name: "exec"},
		{name: "funcs", want: true},
		{name: "exec", namespace: "wrong", want: true},
	} {
		t.Run(tc.namespace+"/"+tc.name, func(t *testing.T) {
			pair, hook := newDiagnosticTestPair()
			doc := ojson.NewDocString(`{"type":"response.output_item.done","item":{"type":"custom_tool_call","id":"ctc-1","call_id":"call-1","input":"PRIVATE-ARGUMENTS"}}`)
			_ = doc.Set("item.name", tc.name)
			if tc.namespace != "" {
				_ = doc.Set("item.namespace", tc.namespace)
			}
			event := doc.Bytes()
			before := bytes.Clone(event)
			pair.observe("downstream", event, "")
			pair.observe("downstream", event, "")
			if !bytes.Equal(before, event) {
				t.Fatal("diagnostic changed tool call")
			}
			entries := hook.AllEntries()
			if !tc.want {
				if len(entries) != 0 {
					t.Fatalf("declared tool produced diagnostics: %v", entries)
				}
				return
			}
			if len(entries) != 1 {
				t.Fatalf("expected one deduplicated diagnostic, got %d", len(entries))
			}
			fields := entries[0].Data
			if fields["diagnostic"] != "undeclared_tool_call" || fields["call_id"] != "call-1" || fields["tool_name"] != tc.name || fields["request_id"] != "diagnostic-test" {
				t.Fatalf("missing call identity: %v", fields)
			}
			if fields["declared_tool_count"] != 1 || !strings.Contains(fmt.Sprint(fields["declared_tools"]), "functions.exec") {
				t.Fatalf("missing declaration summary: %v", fields)
			}
			if text := fmt.Sprint(fields); strings.Contains(text, "PRIVATE-ARGUMENTS") || strings.Contains(text, "PRIVATE-SCHEMA") {
				t.Fatal("diagnostic leaked arguments or schema")
			}
		})
	}
}

func TestResponsesStreamDiagnosticsSSEProgressReplayPreservesPayload(t *testing.T) {
	pair, hook := newDiagnosticTestPair()
	framer := &responsesSSEFramer{diagnostics: pair}
	events := []string{
		`{"type":"response.created","response":{"id":"resp-replay"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg-1","type":"message"}}`,
		`{"type":"response.output_text.delta","item_id":"msg-1","delta":"PRIVATE-FIRST"}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"id":"rs_siwc_progress_replay","type":"reasoning"}}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"rs_siwc_progress_replay","type":"reasoning"}}`,
		`{"type":"response.output_text.delta","item_id":"msg-1","delta":"PRIVATE-SECOND"}`,
		`{"type":"response.output_item.done","output_index":2,"item":{"id":"fc-1","type":"function_call","call_id":"call-funcs","name":"funcs","arguments":"PRIVATE-ARGUMENTS"}}`,
	}
	original := ""
	var output bytes.Buffer
	for _, event := range events {
		frame := "data: " + event + "\n\n"
		original += frame
		midpoint := len(frame) / 2
		framer.WriteChunk(&output, []byte(frame[:midpoint]))
		framer.WriteChunk(&output, []byte(frame[midpoint:]))
	}
	framer.Flush(&output)
	if output.String() != original {
		t.Fatal("diagnostics changed or dropped an SSE event")
	}
	entries := hook.AllEntries()
	if len(entries) != 4 {
		t.Fatalf("expected two stages for two findings, got %d: %v", len(entries), entries)
	}
	for _, entry := range entries {
		fields := entry.Data
		if fields["stream_stage"] != "executor" && fields["stream_stage"] != "downstream" {
			t.Fatalf("missing observation stage: %v", fields)
		}
		if fields["diagnostic"] == "text_delta_after_item_interleaving" {
			if fields["item_open"] != true || !strings.Contains(fmt.Sprint(fields["recent_events"]), "rs_siwc_progress_replay") {
				t.Fatalf("lost progress interleaving evidence: %v", fields)
			}
		}
		if strings.Contains(fmt.Sprint(fields), "PRIVATE-") {
			t.Fatal("diagnostics logged business content")
		}
	}
}

func TestResponsesStreamDiagnosticsSnapshotBoundsAndPrivacy(t *testing.T) {
	pair, hook := newDiagnosticTestPair()
	for i := 0; i < 20; i++ {
		pair.observe("downstream", []byte(fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"missing-%d","delta":"PRIVATE-TEXT"}`, i)), "")
	}
	if len(hook.AllEntries()) != responsesDiagnosticWarnings || pair.downstream.traceCount != len(pair.downstream.trace) {
		t.Fatal("diagnostics exceeded warning or history bounds")
	}
	pair, _ = newDiagnosticTestPair()
	for i := 0; i < responsesDiagnosticItems+10; i++ {
		pair.observe("downstream", []byte(fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"id":"msg-%d","type":"message"}}`, i, i)), "")
	}
	if len(pair.downstream.items) != responsesDiagnosticItems || !pair.downstream.trackingLimited {
		t.Fatal("item tracking was not bounded")
	}
	if got := responsesDiagnosticLabel("Authorization: Bearer top-secret\nnew-line"); strings.Contains(got, "top-secret") || strings.ContainsAny(got, "\r\n") {
		t.Fatalf("diagnostic label was not sanitized: %q", got)
	}
	original := []byte(`{"type":"response.output_item.added","item":{"id":"stable-id","type":"message"}}`)
	pair, hook = newDiagnosticTestPair()
	pair.observe("downstream", original, "")
	for i := range original {
		original[i] = 'x'
	}
	pair.observe("downstream", []byte(`{"type":"response.output_text.delta","item_id":"stable-id","delta":"PRIVATE-TEXT"}`), "")
	if len(hook.AllEntries()) != 0 {
		t.Fatal("observer retained aliases into reused transport buffers")
	}
}

func TestResponsesStreamDiagnosticsNonStreamAndDuplex(t *testing.T) {
	pair, hook := newDiagnosticTestPair()
	pair.observeResponse("downstream", []byte(`{"id":"resp-nonstream","output":[{"type":"function_call","id":"fc-1","call_id":"call-1","name":"funcs","arguments":"PRIVATE-ARGUMENTS"}]}`))
	if entries := hook.AllEntries(); len(entries) != 1 || entries[0].Data["response_id"] != "resp-nonstream" {
		t.Fatalf("missing nonstream diagnostic: %v", entries)
	}
	pair, hook = newDiagnosticTestPair()
	pair.observe("downstream", []byte(`{"type":"response.created","response":{"id":"resp-1"}}`), "")
	pair.observe("downstream", []byte(`{"type":"response.created","response":{"id":"resp-2"}}`), "")
	pair.observe("downstream", []byte(`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc-2","name":"newly-declared-tool"}}`), "")
	if len(hook.AllEntries()) != 0 {
		t.Fatal("later duplex turns were checked against a stale declaration snapshot")
	}
}

func TestResponsesStreamDiagnosticsWebsocketUnknownTool(t *testing.T) {
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	events := []string{
		`{"type":"response.created","response":{"id":"resp-ws"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc-ws","call_id":"call-ws","name":"funcs","arguments":"PRIVATE-ARGUMENTS"}}`,
		`{"type":"response.completed","response":{"id":"resp-ws","status":"completed","output":[{"type":"function_call","id":"fc-ws","call_id":"call-ws","name":"funcs","arguments":"PRIVATE-ARGUMENTS"}]}}`,
	}
	finished := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := responsesWebsocketUpgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			finished <- errUpgrade
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
				t.Errorf("close server websocket: %v", errClose)
			}
		}()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = r.WithContext(util.WithRequestID(r.Context(), "ws-diagnostic-test"))
		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
		chunks := make(chan []byte, len(events))
		for _, event := range events {
			chunks <- []byte(event)
		}
		close(chunks)
		errs := make(chan *interfaces.ErrorMessage)
		close(errs)
		_, _, _, _, errForward := h.forwardResponsesWebsocket(c, newResponsesWebsocketWriter(conn), func(...interface{}) {}, chunks, errs, newInMemoryWebsocketTimelineLog(), "diagnostic-session", responsesWebsocketForwardOptions{diagnosticRequest: []byte(diagnosticRequest)})
		finished <- errForward
	}))
	defer server.Close()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), http.Header{"User-Agent": []string{"codex_cli_rs/1.0"}})
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
			t.Errorf("close client websocket: %v", errClose)
		}
	}()
	if errDeadline := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatal(errDeadline)
	}
	for range events {
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatal(errRead)
		}
		if item := ojson.GetBytesNoCopy(payload, "item"); item.Exists() {
			if item.Get("name").String() != "funcs" || item.Get("arguments").String() != "PRIVATE-ARGUMENTS" {
				t.Fatal("unknown tool call was rewritten or dropped")
			}
		}
	}
	if errForward := <-finished; errForward != nil {
		t.Fatal(errForward)
	}
	count := 0
	for _, entry := range hook.AllEntries() {
		if entry.Data["request_id"] != "ws-diagnostic-test" {
			continue
		}
		count++
		if entry.Data["diagnostic"] != "undeclared_tool_call" || entry.Data["transport"] != "websocket" || strings.Contains(fmt.Sprint(entry.Data), "PRIVATE-ARGUMENTS") {
			t.Fatalf("bad websocket diagnostic: %v", entry.Data)
		}
	}
	if count != 2 {
		t.Fatalf("expected executor and downstream diagnostics, got %d", count)
	}
}

func TestResponsesStreamDiagnosticsCatalogAndScope(t *testing.T) {
	logger, hook := logtest.NewNullLogger()
	request := []byte(`{"tools":[{"type":"namespace","name":"one","tools":[{"type":"function","name":"exec"}]},{"type":"namespace","name":"two","tools":[{"type":"function","name":"exec"}]}]}`)
	pair := newResponsesStreamDiagnostics(log.NewEntry(logger), request, "sse")
	pair.observeResponse("downstream", []byte(`{"output":[{"type":"function_call","name":"exec","id":"ambiguous"},{"type":"function_call","name":"exec","namespace":"one","id":"declared"},{"type":"web_search_call","id":"builtin"}]}`))
	entries := hook.AllEntries()
	if len(entries) != 1 || entries[0].Data["item_id"] != "ambiguous" {
		t.Fatalf("namespace ambiguity or builtin handling mismatch: %v", entries)
	}

	tools := make([]map[string]any, 0, responsesDiagnosticTools+1)
	for i := 0; i < responsesDiagnosticTools+1; i++ {
		tools = append(tools, map[string]any{"type": "function", "name": fmt.Sprintf("tool-%d", i)})
	}
	doc := ojson.NewDocString(`{}`)
	if err := doc.Set("tools", tools); err != nil {
		t.Fatal(err)
	}
	catalog := newResponsesDiagnosticCatalog(doc.Bytes())
	if catalog.known || len(catalog.names) != responsesDiagnosticTools || len(catalog.sample) != 8 {
		t.Fatal("tool declaration snapshot was not bounded")
	}

	h, _, c, _ := newResponsesStreamTestHandler(t)
	if h.newResponsesStreamDiagnostics(c, []byte(diagnosticRequest), "sse") != nil {
		t.Fatal("diagnostics must be scoped to Codex clients")
	}
	c.Request.Header.Set("User-Agent", "codex_cli_rs/1.0")
	if h.newResponsesStreamDiagnostics(c, []byte(diagnosticRequest), "sse") == nil {
		t.Fatal("Codex diagnostics were not enabled")
	}
}

func TestResponsesStreamDiagnosticsIdentityAndSSEEventFallback(t *testing.T) {
	pair, hook := newDiagnosticTestPair()
	for _, event := range []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg-0","type":"message"}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"id":"msg-1","type":"message"}}`,
		`{"type":"response.output_text.delta","output_index":1,"item_id":"msg-0","delta":"PRIVATE-TEXT"}`,
	} {
		pair.observe("downstream", []byte(event), "")
	}
	if entries := hook.AllEntries(); len(entries) != 1 || entries[0].Data["diagnostic"] != "text_delta_item_index_mismatch" {
		t.Fatalf("missing identity mismatch: %v", entries)
	}
	pair, hook = newDiagnosticTestPair()
	pair.observeSSE("downstream", []byte("event: response.output_text.delta\ndata: {\"item_id\":\"missing\",\"delta\":\"PRIVATE-TEXT\"}\n\n"))
	if entries := hook.AllEntries(); len(entries) != 1 || entries[0].Data["diagnostic"] != "text_delta_without_item" {
		t.Fatalf("SSE event-name fallback was not diagnosed: %v", entries)
	}
}
