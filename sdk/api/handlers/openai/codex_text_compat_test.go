package openai

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func codexTextReplayPayloads(t *testing.T) [][]byte {
	t.Helper()
	raw := []string{
		`{"type":"response.created","response":{"id":"resp-text"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg-text","status":"in_progress","role":"assistant","phase":"final_answer","content":[]}}`,
		`{"type":"response.content_part.added","output_index":0,"content_index":0,"item_id":"msg-text","part":{"type":"output_text","text":""}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"msg-text","delta":"first"}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"reasoning","id":"rs_siwc_progress_replay","summary":[]}}`,
		`{"type":"response.reasoning_summary_part.added","output_index":1,"summary_index":0,"item_id":"rs_siwc_progress_replay","part":{"type":"summary_text","text":""}}`,
		`{"type":"response.reasoning_summary_text.delta","output_index":1,"summary_index":0,"item_id":"rs_siwc_progress_replay","delta":"Working"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"reasoning","id":"rs_siwc_progress_replay","summary":[{"type":"summary_text","text":"Working"}]}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"msg-text","delta":"second"}`,
		`{"type":"response.output_text.done","output_index":0,"content_index":0,"item_id":"msg-text","text":"firstsecond"}`,
		`{"type":"response.content_part.done","output_index":0,"content_index":0,"item_id":"msg-text","part":{"type":"output_text","text":"firstsecond"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg-text","status":"completed","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"firstsecond"}]}}`,
		`{"type":"response.completed","response":{"id":"resp-text","status":"completed","output":[{"type":"message","id":"msg-text","content":[{"type":"output_text","text":"firstsecond"}]},{"type":"reasoning","id":"rs_siwc_progress_replay","summary":[{"type":"summary_text","text":"Working"}]}]}}`,
	}
	payloads := make([][]byte, 0, len(raw))
	for i, value := range raw {
		doc := ojson.NewDocString(value)
		if err := doc.Set("sequence_number", i); err != nil {
			t.Fatal(err)
		}
		payloads = append(payloads, doc.Bytes())
	}
	return payloads
}

func codexTextSSEFrames(payloads [][]byte) []byte {
	var output bytes.Buffer
	for i, payload := range payloads {
		_, _ = fmt.Fprintf(&output, "id: event-%d\nevent: %s\ndata: %s\n\n", i, ojson.GetBytesNoCopy(payload, "type").String(), payload)
	}
	return output.Bytes()
}

func codexTextDecodeSSE(t *testing.T, body []byte) [][]byte {
	t.Helper()
	var payloads [][]byte
	for _, frame := range bytes.Split(bytes.TrimSpace(body), []byte("\n\n")) {
		if payload, ok := responsesSSEDataPayload(frame); ok {
			payloads = append(payloads, bytes.Clone(payload))
		}
	}
	return payloads
}

func assertCodexTextReplay(t *testing.T, original, output [][]byte) {
	t.Helper()
	if len(original) != len(output) {
		t.Fatalf("event count = %d, want %d", len(output), len(original))
	}
	expected := make(map[string]int)
	stripSequence := func(payload []byte) string {
		doc := ojson.NewDoc(payload)
		if err := doc.Delete("sequence_number"); err != nil {
			t.Fatal(err)
		}
		return doc.String()
	}
	for _, payload := range original {
		expected[stripSequence(payload)]++
	}
	active := ""
	var text strings.Builder
	for i, payload := range output {
		kind := ojson.GetBytesNoCopy(payload, "type").String()
		switch kind {
		case "response.output_item.added":
			active = ojson.GetBytesNoCopy(payload, "item.id").String()
		case "response.output_item.done":
			active = ""
		case "response.output_text.delta":
			id := ojson.GetBytesNoCopy(payload, "item_id").String()
			if active != id {
				t.Fatalf("text delta for %q has no matching active item at event %d (active=%q)", id, i, active)
			}
			text.WriteString(ojson.GetBytesNoCopy(payload, "delta").String())
		}
		if got := ojson.GetBytesNoCopy(payload, "sequence_number").Int(); got != int64(i) {
			t.Fatalf("sequence = %d, want %d", got, i)
		}
		value := stripSequence(payload)
		if expected[value] == 0 {
			t.Fatalf("changed or fabricated event: %s", value)
		}
		expected[value]--
	}
	if text.String() != "firstsecond" {
		t.Fatalf("text = %q", text.String())
	}
}

func TestCodexTextCompatibilitySSEProgressInterleaving(t *testing.T) {
	payloads := codexTextReplayPayloads(t)
	input := codexTextSSEFrames(payloads)
	pair, hook := newDiagnosticTestPair()
	framer := &responsesSSEFramer{isCodexClient: true, diagnostics: pair}
	var output bytes.Buffer
	for offset := 0; offset < len(input); {
		end := offset + 37
		if end > len(input) {
			end = len(input)
		}
		framer.WriteChunk(&output, input[offset:end])
		offset = end
	}
	framer.Flush(&output)
	assertCodexTextReplay(t, payloads, codexTextDecodeSSE(t, output.Bytes()))
	if entries := hook.AllEntries(); len(entries) != 1 || entries[0].Data["stream_stage"] != "executor" || entries[0].Data["diagnostic"] != "text_delta_after_item_interleaving" {
		t.Fatalf("expected the original finding only before repair: %v", entries)
	}
	for i := range payloads {
		if !bytes.Contains(output.Bytes(), []byte(fmt.Sprintf("id: event-%d\n", i))) {
			t.Fatalf("SSE id field %d was lost", i)
		}
	}
}

func TestCodexTextCompatibilityPreservesUnrelatedStreams(t *testing.T) {
	for _, codex := range []bool{false, true} {
		t.Run(fmt.Sprintf("codex=%t", codex), func(t *testing.T) {
			payloads := codexTextReplayPayloads(t)
			if codex {
				for i, payload := range payloads {
					payloads[i] = bytes.ReplaceAll(payload, []byte("rs_siwc_progress_replay"), []byte("rs_real_reasoning"))
				}
			}
			input := codexTextSSEFrames(payloads)
			framer := &responsesSSEFramer{isCodexClient: codex}
			var output bytes.Buffer
			framer.WriteChunk(&output, input)
			framer.Flush(&output)
			if !bytes.Equal(input, output.Bytes()) {
				t.Fatal("unrelated stream was changed")
			}
		})
	}
}

func TestCodexTextCompatibilityProgressDoneAfterMessageStarts(t *testing.T) {
	all := codexTextReplayPayloads(t)
	source := [][]byte{all[0], all[4], all[1], all[2], all[3], all[7], all[8], all[9], all[10], all[11], all[12]}
	for i, payload := range source {
		doc := ojson.NewDoc(payload)
		if err := doc.Set("sequence_number", i); err != nil {
			t.Fatal(err)
		}
		source[i] = doc.Bytes()
	}
	compatibility := &codexTextCompatibility{}
	var output [][]byte
	for _, payload := range source {
		output = append(output, compatibility.event(payload)...)
	}
	assertCodexTextReplay(t, source, output)
}

func TestCodexTextCompatibilityComposesWithPrivateSequenceFilter(t *testing.T) {
	original := codexTextReplayPayloads(t)
	source := make([][]byte, 0, len(original)+1)
	source = append(source, original[:4]...)
	source = append(source, []byte(`{"type":"response.subscription_usage","subscription":{"tier":"private"}}`))
	source = append(source, original[4:]...)
	var expected [][]byte
	for i, payload := range source {
		doc := ojson.NewDoc(payload)
		if err := doc.Set("sequence_number", i); err != nil {
			t.Fatal(err)
		}
		source[i] = doc.Bytes()
		if doc.Get("type").String() != "response.subscription_usage" {
			expected = append(expected, source[i])
		}
	}
	input := codexTextSSEFrames(source)
	framer := &responsesSSEFramer{isCodexClient: true}
	var output bytes.Buffer
	framer.WriteChunk(&output, input)
	framer.Flush(&output)
	assertCodexTextReplay(t, expected, codexTextDecodeSSE(t, output.Bytes()))
}

func TestCodexTextCompatibilityTerminalsResetAndEOF(t *testing.T) {
	for _, terminal := range []string{"response.completed", "response.failed", "response.incomplete", "error", "response.created", "envelope", "EOF"} {
		t.Run(terminal, func(t *testing.T) {
			compatibility := &codexTextCompatibility{}
			source := codexTextReplayPayloads(t)[:8]
			var output [][]byte
			for _, payload := range source {
				output = append(output, compatibility.event(payload)...)
			}
			if len(output) != 4 || len(compatibility.pending) != 4 {
				t.Fatal("synthetic progress was not deferred")
			}
			if terminal == "EOF" {
				output = append(output, compatibility.flushEvents()...)
			} else {
				event := ojson.NewDocString(`{}`)
				if terminal == "envelope" {
					if err := event.Set("error", map[string]any{"message": "upstream failed"}); err != nil {
						t.Fatal(err)
					}
				} else if err := event.Set("type", terminal); err != nil {
					t.Fatal(err)
				}
				sequence := 8
				if terminal == "response.created" {
					sequence = 0
				}
				if err := event.Set("sequence_number", sequence); err != nil {
					t.Fatal(err)
				}
				source = append(source, event.Bytes())
				output = append(output, compatibility.event(event.Bytes())...)
			}
			if len(output) != len(source) || len(compatibility.pending) != 0 || compatibility.pendingBytes != 0 {
				t.Fatal("progress was lost at a turn boundary")
			}
			for i, payload := range output {
				want := int64(i)
				if terminal == "response.created" && i == len(output)-1 {
					want = 0
				}
				if got := ojson.GetBytesNoCopy(payload, "sequence_number").Int(); got != want {
					t.Fatalf("sequence=%d, want=%d", got, want)
				}
			}
			if terminal == "response.created" && (compatibility.messageOpen || compatibility.disabled || compatibility.renumber) {
				t.Fatal("turn state was not reset")
			}
		})
	}
}

func TestCodexTextCompatibilityBufferBoundsAndOwnership(t *testing.T) {
	source := codexTextReplayPayloads(t)
	compatibility := &codexTextCompatibility{}
	_ = compatibility.event(source[1])
	progress := bytes.Clone(source[4])
	if output := compatibility.event(progress); len(output) != 0 {
		t.Fatal("progress should be deferred")
	}
	for i := range progress {
		progress[i] = 'x'
	}
	output := compatibility.event(source[11])
	if len(output) != 2 || ojson.GetBytesNoCopy(output[1], "item.id").String() != "rs_siwc_progress_replay" {
		t.Fatal("buffer aliases a reused upstream payload")
	}

	for _, oversized := range []bool{false, true} {
		t.Run(fmt.Sprintf("oversized=%t", oversized), func(t *testing.T) {
			compatibility := &codexTextCompatibility{}
			_ = compatibility.event(source[1])
			progress := source[4]
			total := codexTextProgressFrames + 1
			if oversized {
				doc := ojson.NewDoc(progress)
				if err := doc.Set("padding", strings.Repeat("x", codexTextProgressBytes)); err != nil {
					t.Fatal(err)
				}
				progress = doc.Bytes()
				total = 1
			}
			emitted := 0
			for i := 0; i < total; i++ {
				emitted += len(compatibility.event(progress))
				if len(compatibility.pending) > codexTextProgressFrames || compatibility.pendingBytes > codexTextProgressBytes {
					t.Fatal("buffer limit exceeded")
				}
			}
			if emitted != total || len(compatibility.pending) != 0 || !compatibility.disabled {
				t.Fatal("buffer limit did not fail open without losing events")
			}
		})
	}
}

func TestCodexTextCompatibilityWebsocketProgressInterleaving(t *testing.T) {
	gin.SetMode(gin.TestMode)
	source := codexTextReplayPayloads(t)
	finished := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := responsesWebsocketUpgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			finished <- errUpgrade
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
				t.Errorf("close server socket: %v", errClose)
			}
		}()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = r
		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
		data := make(chan []byte, len(source))
		for _, payload := range source {
			data <- payload
		}
		close(data)
		errs := make(chan *interfaces.ErrorMessage)
		close(errs)
		_, _, _, _, errForward := h.forwardResponsesWebsocket(c, newResponsesWebsocketWriter(conn), func(...interface{}) {}, data, errs, newInMemoryWebsocketTimelineLog(), "text-compat", responsesWebsocketForwardOptions{preserveCompletionOutput: func() bool { return true }})
		finished <- errForward
	}))
	defer server.Close()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), http.Header{"User-Agent": []string{"codex_cli_rs/1.0"}})
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
			t.Errorf("close client socket: %v", errClose)
		}
	}()
	if errDeadline := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatal(errDeadline)
	}
	var output [][]byte
	for range source {
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatal(errRead)
		}
		output = append(output, payload)
	}
	if errForward := <-finished; errForward != nil {
		t.Fatal(errForward)
	}
	assertCodexTextReplay(t, source, output)
}
