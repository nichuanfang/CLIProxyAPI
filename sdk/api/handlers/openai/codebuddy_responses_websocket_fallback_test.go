package openai

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	codebuddyexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const codebuddyFallbackModel = "glm5.3"

type codebuddyFallbackUpstream struct {
	mu       sync.Mutex
	requests [][]byte
	calls    int
	events   []string
}

func (u *codebuddyFallbackUpstream) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read codebuddy upstream body: %v", err)
			return
		}
		u.mu.Lock()
		call := u.calls
		u.calls++
		u.requests = append(u.requests, bytes.Clone(body))
		event := "success"
		if call < len(u.events) {
			event = u.events[call]
		}
		u.mu.Unlock()

		switch event {
		case "success":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(u.chunk(call, "ok", "stop")))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		case "tool":
			w.Header().Set("Content-Type", "text/event-stream")
			callID := "call-1"
			if call > 0 {
				callID = fmt.Sprintf("call-%d", call+1)
			}
			_, _ = fmt.Fprintf(w, `data: {"id":"chatcmpl-tool-%d","object":"chat.completion.chunk","model":"%s","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"%s","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Beijing\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n", call+1, codebuddyFallbackModel, callID)
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		case "finish-eof", "truncated", "malformed", "incomplete":
			w.Header().Set("Content-Type", "text/event-stream")
			finish := ""
			if event == "finish-eof" {
				finish = "stop"
			} else if event == "incomplete" {
				finish = "length"
			}
			_, _ = io.WriteString(w, u.chunk(call, "partial", finish))
			if event == "malformed" {
				_, _ = io.WriteString(w, "data: {\"choices\":[\n\n")
			}
		default:
			status, err := strconv.Atoi(event)
			if err != nil {
				t.Fatalf("invalid upstream status fixture %q: %v", event, err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"codebuddy upstream rejected the request"}}`))
		}
	}
}

func (u *codebuddyFallbackUpstream) chunk(call int, content, finish string) string {
	return `data: {"id":"chatcmpl-` + fmt.Sprint(call+1) + `","object":"chat.completion.chunk","model":"` + codebuddyFallbackModel + `","choices":[{"index":0,"delta":{"role":"assistant","content":` + quoteGoString(content) + `},"finish_reason":"` + finish + `"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}` + "\n\n"
}

func (u *codebuddyFallbackUpstream) bodies() [][]byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([][]byte, len(u.requests))
	for i := range u.requests {
		out[i] = bytes.Clone(u.requests[i])
	}
	return out
}

func quoteGoString(value string) string {
	var out strings.Builder
	out.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		default:
			out.WriteRune(r)
		}
	}
	out.WriteByte('"')
	return out.String()
}

func newCodeBuddyFallbackWebsocket(t *testing.T, events ...string) (*codebuddyFallbackUpstream, *websocket.Conn) {
	t.Helper()
	upstream := &codebuddyFallbackUpstream{events: events}
	upstreamServer := httptest.NewServer(upstream.handler(t))
	t.Cleanup(upstreamServer.Close)

	executor := codebuddyexecutor.NewCodeBuddyExecutor(&config.Config{})
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:         "codebuddy-http-auth",
		Provider:   executor.Identifier(),
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": upstreamServer.URL},
		Metadata:   map[string]any{"access_token": "token"},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register codebuddy auth: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: codebuddyFallbackModel}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/v1/responses/ws", NewOpenAIResponsesAPIHandler(base).ResponsesWebsocket)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial codebuddy fallback websocket: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return upstream, conn
}

func readCodeBuddyWebsocketEvent(t *testing.T, conn *websocket.Conn, eventType string) []byte {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}
	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read websocket %s event: %v", eventType, err)
		}
		if got := ojson.GetBytes(payload, "type").String(); got == eventType {
			return bytes.Clone(payload)
		}
	}
}

func readCodeBuddyWebsocketEventOrClose(t *testing.T, conn *websocket.Conn) ([]byte, error) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}
	_, payload, err := conn.ReadMessage()
	if err != nil {
		return nil, err
	}
	return bytes.Clone(payload), nil
}

func writeCodeBuddyWebsocket(t *testing.T, conn *websocket.Conn, payload string) {
	t.Helper()
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set websocket write deadline: %v", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}
}

func assertCodeBuddyChatMessages(t *testing.T, body []byte, wantContent ...string) {
	t.Helper()
	if got := ojson.GetBytes(body, "stream").Bool(); !got {
		t.Fatalf("codebuddy request must force streaming: %s", body)
	}
	if ojson.GetBytes(body, "previous_response_id").Exists() {
		t.Fatalf("previous_response_id leaked to codebuddy chat request: %s", body)
	}
	messages := ojson.GetBytes(body, "messages").Array()
	if len(messages) != len(wantContent) {
		t.Fatalf("chat message count = %d, want %d: %s", len(messages), len(wantContent), body)
	}
	for i, want := range wantContent {
		if got := messages[i].Get("content.0.text").String(); got != want {
			t.Fatalf("chat message %d content = %q, want %q: %s", i, got, want, body)
		}
	}
}

func ginSetTestMode() {
	gin.SetMode(gin.TestMode)
}

func TestResponsesWebsocketCodeBuddyFallbackContinuesSession(t *testing.T) {
	ginSetTestMode()
	upstream, conn := newCodeBuddyFallbackWebsocket(t, "success", "success", "success")

	writeCodeBuddyWebsocket(t, conn, `{"type":"response.create","model":"`+codebuddyFallbackModel+`","input":[{"type":"message","id":"msg-1","role":"user","content":[{"type":"input_text","text":"first"}]}]}`)
	first := readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)
	firstResponseID := ojson.GetBytes(first, "response.id").String()
	if firstResponseID == "" {
		t.Fatalf("first completed response has no id: %s", first)
	}

	writeCodeBuddyWebsocket(t, conn, `{"type":"response.append","input":[{"type":"message","id":"msg-2","role":"user","content":[{"type":"input_text","text":"second"}]}]}`)
	readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)

	appendRequest := fmt.Sprintf(`{"type":"response.create","previous_response_id":%q,"input":[{"type":"message","id":"msg-3","role":"user","content":[{"type":"input_text","text":"third"}]}]}`, firstResponseID)
	writeCodeBuddyWebsocket(t, conn, appendRequest)
	readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)

	bodies := upstream.bodies()
	if len(bodies) != 3 {
		t.Fatalf("codebuddy request count = %d, want 3", len(bodies))
	}
	assertCodeBuddyChatMessages(t, bodies[0], "first")
	assertCodeBuddyChatMessages(t, bodies[1], "first", "ok", "second")
	assertCodeBuddyChatMessages(t, bodies[2], "first", "ok", "second", "ok", "third")
}

func TestResponsesWebsocketCodeBuddyDefersSteerToNextTurn(t *testing.T) {
	ginSetTestMode()
	var requestsMu sync.Mutex
	var requests [][]byte
	calls := 0
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read codebuddy request: %v", errRead)
			return
		}
		requestsMu.Lock()
		call := calls
		calls++
		requests = append(requests, bytes.Clone(body))
		requestsMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		switch call {
		case 0:
			close(firstStarted)
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"`+codebuddyFallbackModel+`","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			<-releaseFirst
		default:
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl-2","object":"chat.completion.chunk","model":"`+codebuddyFallbackModel+`","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`+"\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstreamServer.Close)

	executor := codebuddyexecutor.NewCodeBuddyExecutor(&config.Config{})
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:         "codebuddy-deferred-steer",
		Provider:   executor.Identifier(),
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": upstreamServer.URL},
		Metadata:   map[string]any{"access_token": "token"},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register codebuddy auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: codebuddyFallbackModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	router := gin.New()
	router.GET("/v1/responses/ws", NewOpenAIResponsesAPIHandler(base).ResponsesWebsocket)
	downstreamServer := httptest.NewServer(router)
	t.Cleanup(downstreamServer.Close)
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstreamServer.URL, "http")+"/v1/responses/ws", nil)
	if errDial != nil {
		t.Fatalf("dial codebuddy websocket: %v", errDial)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	writeCodeBuddyWebsocket(t, conn, `{"type":"response.create","model":"`+codebuddyFallbackModel+`","input":[{"type":"message","id":"msg-a","role":"user","content":[{"type":"input_text","text":"A"}]}]}`)
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first CodeBuddy request")
	}
	steer := `{"type":"response.steer","input":[{"type":"message","id":"msg-b","role":"user","content":[{"type":"input_text","text":"B"}]}]}`
	writeCodeBuddyWebsocket(t, conn, steer)
	close(releaseFirst)
	firstCompleted := readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)
	if got := ojson.GetBytes(firstCompleted, "response.id").String(); got == "" {
		t.Fatalf("first completed response has no id: %s", firstCompleted)
	}
	readCodeBuddyWebsocketEvent(t, conn, wsRequestTypeSteerAccepted)
	secondCompleted := readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)
	if got := ojson.GetBytes(secondCompleted, "response.id").String(); got == "" {
		t.Fatalf("successor completed response has no id: %s", secondCompleted)
	}

	requestsMu.Lock()
	gotRequests := make([][]byte, len(requests))
	for i := range requests {
		gotRequests[i] = bytes.Clone(requests[i])
	}
	requestsMu.Unlock()
	if len(gotRequests) != 2 {
		t.Fatalf("codebuddy request count = %d, want 2", len(gotRequests))
	}
	assertCodeBuddyChatMessages(t, gotRequests[0], "A")
	assertCodeBuddyChatMessages(t, gotRequests[1], "A", "ok", "B")
}

func TestResponsesWebsocketCodeBuddyDefersStringSteer(t *testing.T) {
	ginSetTestMode()
	upstream, conn := newCodeBuddyFallbackWebsocket(t, "success", "success")
	writeCodeBuddyWebsocket(t, conn, `{"type":"response.create","model":"`+codebuddyFallbackModel+`","input":[{"type":"message","id":"msg-a","role":"user","content":[{"type":"input_text","text":"A"}]}]}`)
	readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)
	writeCodeBuddyWebsocket(t, conn, `{"type":"response.steer","input":"string steer"}`)
	readCodeBuddyWebsocketEvent(t, conn, wsRequestTypeSteerAccepted)
	readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)
	bodies := upstream.bodies()
	if len(bodies) != 2 {
		t.Fatalf("codebuddy request count = %d, want 2", len(bodies))
	}
	assertCodeBuddyChatMessages(t, bodies[0], "A")
	assertCodeBuddyChatMessages(t, bodies[1], "A", "ok", "string steer")
}

func TestResponsesWebsocketCodeBuddyQueuesConsecutiveSteers(t *testing.T) {
	ginSetTestMode()
	var requestsMu sync.Mutex
	var requests [][]byte
	calls := 0
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read codebuddy request: %v", errRead)
			return
		}
		requestsMu.Lock()
		call := calls
		calls++
		requests = append(requests, bytes.Clone(body))
		requestsMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if call == 0 {
			close(firstStarted)
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"`+codebuddyFallbackModel+`","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			<-releaseFirst
		} else {
			_, _ = fmt.Fprintf(w, `data: {"id":"chatcmpl-%d","object":"chat.completion.chunk","model":"%s","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`+"\n\n", call+1, codebuddyFallbackModel)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstreamServer.Close)

	executor := codebuddyexecutor.NewCodeBuddyExecutor(&config.Config{})
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:         "codebuddy-queued-steers",
		Provider:   executor.Identifier(),
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": upstreamServer.URL},
		Metadata:   map[string]any{"access_token": "token"},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register codebuddy auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: codebuddyFallbackModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	router := gin.New()
	router.GET("/v1/responses/ws", NewOpenAIResponsesAPIHandler(base).ResponsesWebsocket)
	downstreamServer := httptest.NewServer(router)
	t.Cleanup(downstreamServer.Close)
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstreamServer.URL, "http")+"/v1/responses/ws", nil)
	if errDial != nil {
		t.Fatalf("dial codebuddy websocket: %v", errDial)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	writeCodeBuddyWebsocket(t, conn, `{"type":"response.create","model":"`+codebuddyFallbackModel+`","input":[{"type":"message","id":"msg-a","role":"user","content":[{"type":"input_text","text":"A"}]}]}`)
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first CodeBuddy request")
	}
	writeCodeBuddyWebsocket(t, conn, `{"type":"response.steer","steering_id":"steer-b","input":[{"type":"message","id":"msg-b","role":"user","content":[{"type":"input_text","text":"B"}]}]}`)
	writeCodeBuddyWebsocket(t, conn, `{"type":"response.steer","steering_id":"steer-c","input":[{"type":"message","id":"msg-c","role":"user","content":[{"type":"input_text","text":"C"}]}]}`)
	close(releaseFirst)

	acceptedIDs := make(map[string]bool)
	completed := 0
	for len(acceptedIDs) < 2 || completed < 3 {
		if errRead := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errRead != nil {
			t.Fatalf("set websocket read deadline: %v", errRead)
		}
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("read codebuddy queue event: %v", errRead)
		}
		switch ojson.GetBytes(payload, "type").String() {
		case wsRequestTypeSteerAccepted:
			acceptedIDs[ojson.GetBytes(payload, "steer.id").String()] = true
		case wsEventTypeCompleted:
			if ojson.GetBytes(payload, "response.id").String() == "" {
				t.Fatalf("completed response has no id: %s", payload)
			}
			completed++
		case wsEventTypeError:
			t.Fatalf("unexpected queue error: %s", payload)
		}
	}
	requestsMu.Lock()
	gotRequests := make([][]byte, len(requests))
	for i := range requests {
		gotRequests[i] = bytes.Clone(requests[i])
	}
	requestsMu.Unlock()
	if len(gotRequests) != 3 {
		t.Fatalf("codebuddy request count = %d, want 3", len(gotRequests))
	}
	assertCodeBuddyChatMessages(t, gotRequests[0], "A")
	assertCodeBuddyChatMessages(t, gotRequests[1], "A", "ok", "B")
	assertCodeBuddyChatMessages(t, gotRequests[2], "A", "ok", "B", "ok", "C")
}

func TestResponsesWebsocketCodeBuddyFallbackToolCallContinuation(t *testing.T) {
	ginSetTestMode()
	upstream, conn := newCodeBuddyFallbackWebsocket(t, "tool", "success")

	firstRequest := `{"type":"response.create","model":"` + codebuddyFallbackModel + `","input":[{"type":"message","id":"msg-1","role":"user","content":[{"type":"input_text","text":"weather"}]}],"tools":[{"type":"function","name":"get_weather","description":"Get weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
	writeCodeBuddyWebsocket(t, conn, firstRequest)
	toolCompleted := readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)
	toolResponseID := ojson.GetBytes(toolCompleted, "response.id").String()
	if toolResponseID == "" {
		t.Fatalf("tool completed response has no id: %s", toolCompleted)
	}

	toolOutput := fmt.Sprintf(`{"type":"response.create","previous_response_id":%q,"input":[{"type":"function_call_output","call_id":"call-1","output":"Sunny, 31C"}]}`, toolResponseID)
	writeCodeBuddyWebsocket(t, conn, toolOutput)
	readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)

	bodies := upstream.bodies()
	if len(bodies) != 2 {
		t.Fatalf("codebuddy request count = %d, want 2", len(bodies))
	}
	if got := ojson.GetBytes(bodies[0], "tools.0.function.name").String(); got != "get_weather" {
		t.Fatalf("tool declaration = %q, want get_weather: %s", got, bodies[0])
	}
	if got := ojson.GetBytes(bodies[1], "messages.#(role==\"assistant\").tool_calls.0.function.name").String(); got != "get_weather" {
		t.Fatalf("assistant tool call missing from continuation request: %s", bodies[1])
	}
	if got := ojson.GetBytes(bodies[1], "messages.#(role==\"tool\").tool_call_id").String(); got != "call-1" {
		t.Fatalf("tool result call id = %q, want call-1: %s", got, bodies[1])
	}
	if got := ojson.GetBytes(bodies[1], "messages.#(role==\"tool\").content").String(); got != "Sunny, 31C" {
		t.Fatalf("tool result content = %q, want Sunny, 31C: %s", got, bodies[1])
	}
}

func TestResponsesWebsocketCodeBuddyFallbackToolCallContinuationAcrossMultipleRounds(t *testing.T) {
	ginSetTestMode()
	upstream, conn := newCodeBuddyFallbackWebsocket(t, "tool", "tool", "success")

	writeCodeBuddyWebsocket(t, conn, `{"type":"response.create","model":"`+codebuddyFallbackModel+`","input":[{"type":"message","id":"msg-1","role":"user","content":[{"type":"input_text","text":"weather"}]}]}`)
	firstCompleted := readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)
	firstResponseID := ojson.GetBytes(firstCompleted, "response.id").String()
	if firstResponseID == "" {
		t.Fatalf("first tool response has no id: %s", firstCompleted)
	}

	writeCodeBuddyWebsocket(t, conn, fmt.Sprintf(`{"type":"response.create","previous_response_id":%q,"input":[{"type":"function_call_output","call_id":"call-1","output":"Sunny, 31C"}]}`, firstResponseID))
	secondCompleted := readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)
	secondResponseID := ojson.GetBytes(secondCompleted, "response.id").String()
	if secondResponseID == "" {
		t.Fatalf("second tool response has no id: %s", secondCompleted)
	}

	writeCodeBuddyWebsocket(t, conn, fmt.Sprintf(`{"type":"response.create","previous_response_id":%q,"input":[{"type":"function_call_output","call_id":"call-2","output":"Humidity 60%%"}]}`, secondResponseID))
	readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)

	bodies := upstream.bodies()
	if len(bodies) != 3 {
		t.Fatalf("codebuddy request count = %d, want 3", len(bodies))
	}
	if got := ojson.GetBytes(bodies[1], `messages.#(role=="tool").content`).String(); got != "Sunny, 31C" {
		t.Fatalf("first tool result in second request = %q, want Sunny, 31C: %s", got, bodies[1])
	}
	messages := ojson.GetBytes(bodies[2], "messages").Array()
	var toolResults []string
	for _, message := range messages {
		if message.Get("role").String() == "tool" {
			toolResults = append(toolResults, message.Get("content").String())
		}
	}
	if len(toolResults) != 2 || toolResults[0] != "Sunny, 31C" || toolResults[1] != "Humidity 60%" {
		t.Fatalf("third request tool results = %q, want [Sunny, 31C, Humidity 60%%]: %s", toolResults, bodies[2])
	}
}

func TestResponsesWebsocketCodeBuddyFallbackAcceptsFullTranscriptAfterReconnect(t *testing.T) {
	ginSetTestMode()
	_, firstConn := newCodeBuddyFallbackWebsocket(t, "success", "success")
	writeCodeBuddyWebsocket(t, firstConn, `{"type":"response.create","model":"`+codebuddyFallbackModel+`","input":[{"type":"message","id":"msg-1","role":"user","content":[{"type":"input_text","text":"first"}]}]}`)
	readCodeBuddyWebsocketEvent(t, firstConn, wsEventTypeCompleted)
	if err := firstConn.Close(); err != nil {
		t.Fatalf("close first websocket: %v", err)
	}

	secondUpstream, secondConn := newCodeBuddyFallbackWebsocket(t, "success")
	recovery := `{"type":"response.create","model":"` + codebuddyFallbackModel + `","input":[` +
		`{"type":"message","id":"msg-1","role":"user","content":[{"type":"input_text","text":"first"}]},` +
		`{"type":"message","id":"out-1","role":"assistant","content":[{"type":"output_text","text":"ok"}]},` +
		`{"type":"message","id":"msg-2","role":"user","content":[{"type":"input_text","text":"second"}]}]}`
	writeCodeBuddyWebsocket(t, secondConn, recovery)
	readCodeBuddyWebsocketEvent(t, secondConn, wsEventTypeCompleted)

	bodies := secondUpstream.bodies()
	if len(bodies) != 1 {
		t.Fatalf("reconnected codebuddy request count = %d, want 1", len(bodies))
	}
	assertCodeBuddyChatMessages(t, bodies[0], "first", "ok", "second")
}

func TestResponsesWebsocketCodeBuddyFallbackExposesUpstreamErrors(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			ginSetTestMode()
			_, conn := newCodeBuddyFallbackWebsocket(t, fmt.Sprint(status))
			writeCodeBuddyWebsocket(t, conn, `{"type":"response.create","model":"`+codebuddyFallbackModel+`","input":[{"type":"message","id":"msg-1","role":"user","content":[{"type":"input_text","text":"first"}]}]}`)
			errorPayload, errRead := readCodeBuddyWebsocketEventOrClose(t, conn)
			if errRead != nil {
				t.Fatalf("read websocket error event for status %d: %v", status, errRead)
			}
			if got := int(ojson.GetBytes(errorPayload, "status").Int()); got != status {
				t.Fatalf("downstream status = %d, want %d: %s", got, status, errorPayload)
			}
			if got := ojson.GetBytes(errorPayload, "error.message").String(); got == "" {
				t.Fatalf("downstream error has no message: %s", errorPayload)
			}
		})
	}
}

func TestResponsesWebsocketCodeBuddyFallbackTerminalIntegrity(t *testing.T) {
	for _, event := range []string{"finish-eof", "truncated", "malformed", "incomplete"} {
		t.Run(event, func(t *testing.T) {
			ginSetTestMode()
			upstream, conn := newCodeBuddyFallbackWebsocket(t, event, "success")
			writeCodeBuddyWebsocket(t, conn, `{"type":"response.create","model":"`+codebuddyFallbackModel+`","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"first"}]}]}`)
			if event == "finish-eof" {
				completed := readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)
				responseID := ojson.GetBytes(completed, "response.id").String()
				writeCodeBuddyWebsocket(t, conn, fmt.Sprintf(`{"type":"response.create","previous_response_id":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`, responseID))
				readCodeBuddyWebsocketEvent(t, conn, wsEventTypeCompleted)
				bodies := upstream.bodies()
				if len(bodies) != 2 {
					t.Fatalf("upstream calls = %d, want 2", len(bodies))
				}
				assertCodeBuddyChatMessages(t, bodies[1], "first", "partial", "next")
				return
			}
			if event == "incomplete" {
				payload := readCodeBuddyWebsocketEvent(t, conn, "response.incomplete")
				if ojson.GetBytes(payload, "response.incomplete_details.reason").String() != "max_output_tokens" {
					t.Fatalf("missing incomplete reason: %s", payload)
				}
				return
			}
			terminal := false
			for i := 0; i < 32; i++ {
				payload, errRead := readCodeBuddyWebsocketEventOrClose(t, conn)
				if errRead != nil {
					terminal = true
					break
				}
				switch ojson.GetBytes(payload, "type").String() {
				case "response.completed":
					t.Fatalf("unfinished turn completed: %s", payload)
				case "error", "response.failed":
					terminal = true
				}
				if terminal {
					break
				}
			}
			if !terminal || len(upstream.bodies()) != 1 {
				t.Fatalf("unfinished turn was replayed or never terminated: calls=%d", len(upstream.bodies()))
			}
		})
	}
}
