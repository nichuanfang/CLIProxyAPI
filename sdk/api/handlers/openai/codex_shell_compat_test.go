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
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func shellTestArgs(command, shell string) string {
	doc := ojson.NewDocString(`{"cmd":"","shell":"","sandbox_permissions":"use_default","workdir":"D:\\workspace","login":false,"max_output_tokens":9007199254740993}`)
	_ = doc.Set("cmd", command)
	_ = doc.Set("shell", shell)
	return doc.String()
}

func TestCodexShellCompatibilityArguments(t *testing.T) {
	for _, tc := range []struct {
		command string
		shell   string
		want    bool
	}{
		{`Get-Content -LiteralPath 'D:\workspace\file.cs' | Select-Object -First 5`, "bash", true},
		{`rg --files 'D:\workspace' 2>$null | Select-Object -First 5`, "/usr/bin/bash", true},
		{`(Get-ChildItem -LiteralPath 'D:\workspace')`, "sh", true},
		{`get-command rg`, "", true},
		{`rg --files 2>$null`, "bash", true},
		{`echo $env:USERPROFILE`, "bash", true},
		{`Start-Process -FilePath 'mvn.cmd' -WindowStyle Hidden`, "bash", true},
		{`Stop-Process -Id 1234 -Force`, "bash", true},
		{`Wait-Process -Id 1234`, "bash", true},
		{`$msbuild='D:\soft\MSBuild.exe'; & $msbuild Portal.sln`, "bash", true},
		{`$script:count = 1`, "bash", true},
		{"$body = @'\nToday's report includes << and # text\n'@\npython report.py", "bash", true},
		{"@\"\nGet-Content is quoted data\n\"@", "bash", true},
		{"@'\nToday's report includes << and # text\n'@ | Write-Output", "bash", true},
		{"@\"\r\nreport\r\n\"@; Write-Output done", "bash", true},
		{"$body = @'\nreport\n'@; $body | python report.py", "bash", true},
		{`& 'C:\Windows\System32\cmd.exe' /d /c echo OK`, "bash", true},
		{`& "D:\Program Files\tool.exe" --version`, "bash", true},
		{`& $tool --version`, "bash", true},
		{`git status --short; & 'D:\tools\tool.exe' inspect`, "bash", true},
		{`if (Test-Path -LiteralPath '.') { 'exists' } else { 'missing' }`, "bash", true},
		{`if ($LASTEXITCODE -eq 0) { 'OK' }`, "bash", true},
		{`git status; if($lastexitcode -ne 0){exit $LASTEXITCODE}`, "bash", true},
		{`git status; "exit=$LASTEXITCODE"`, "bash", true},
		{`git status; "exit=${LASTEXITCODE}"`, "bash", true},
		{"git log --all --reverse --format=\"%h %ad %an\" --date=format:\"%Y-%m-%d %H:%M\"; \"`n--- branches ---\"; git branch -a -vv", "bash", true},
		{"\"`r--- status ---\"", "bash", true},
		{"git status; \"column`tvalue\"", "bash", true},
		{`(Get-FileHash deploy\release.sh -Algorithm SHA256).Hash.ToLower()`, "bash", true},
		{`Test-NetConnection -ComputerName 127.0.0.1 -Port 8080`, "bash", true},
		{`[DateTimeOffset]::FromUnixTimeSeconds(1796894032).ToString()`, "bash", true},
		{`[System.DateTime]::IsLeapYear (2024)`, "bash", true},
		{`Get-Content file.cs`, "powershell", false},
		{`Get-Content file.cs`, "pwsh", false},
		{`rg --files | head -5`, "bash", false},
		{`echo 'Get-Content'`, "bash", false},
		{`echo '2>$null $env:USERPROFILE'`, "bash", false},
		{"printf '%s' \"x|Select-Object\"", "bash", false},
		{"# Get-Content file\necho hello", "bash", false},
		{"cat <<'EOF'\nGet-Content file\nEOF", "bash", false},
		{`powershell -Command 'Get-Content file'`, "bash", false},
		{`bash -c 'Get-Content file'`, "bash", false},
		{`x=1; echo "$x"`, "bash", false},
		{`echo '$x = 1'`, "bash", false},
		{`echo $x = 1`, "bash", false},
		{`\$x = 1`, "bash", false},
		{"cat <<'EOF'\n$x = 1\nEOF", "bash", false},
		{"$body = @'\nincomplete", "bash", false},
		{"@'\nreport\n'@not_a_closing_marker", "bash", false},
		{`echo OK && 'printf' '%s' done`, "bash", false},
		{`sleep 1 & 'printf' '%s' done`, "bash", false},
		{`sleep 1 & $tool --version`, "bash", false},
		{`printf '%s' "& 'tool.exe'"`, "bash", false},
		{`printf '%s' 'if (Test-Path .) { 1 }'`, "bash", false},
		{`echo "$LASTEXITCODE"`, "bash", false},
		{"printf '%s' \"`n--- branches ---\"", "bash", false},
		{"\"`uname`\"", "bash", false},
		{"\"`nproc`\"", "bash", false},
		{"\"`touch /tmp/example`\"", "bash", false},
		{"\"\\`n literal\"", "bash", false},
		{"\"``n literal\"", "bash", false},
		{"'\"`n literal\"'", "bash", false},
		{"# \"`n literal\"\necho OK", "bash", false},
		{"cat <<'EOF'\n\"`n literal\"\nEOF", "bash", false},
		{"bash -c '\"`n literal\"'", "bash", false},
		{"\"`n unclosed", "bash", false},
		{`echo $LASTEXITCODE`, "bash", false},
		{`"exit=$LASTEXITCODE_EXTRA"`, "bash", false},
		{`"exit=\$LASTEXITCODE"`, "bash", false},
		{`"exit=` + "`" + `$LASTEXITCODE"`, "bash", false},
		{`echo '[DateTime]::IsLeapYear(2024)'`, "bash", false},
		{`[abc]::filename`, "bash", false},
		{"# & 'tool.exe'; [DateTime]::IsLeapYear(2024)\necho OK", "bash", false},
		{"cat <<'EOF'\n@'\n'@ | Write-Output\n& 'tool.exe'\n[DateTime]::IsLeapYear(2024)\nEOF", "bash", false},
		{`bash -c "& 'tool.exe'"`, "bash", false},
		{`pwsh -Command '[DateTime]::IsLeapYear(2024)'`, "bash", false},
	} {
		t.Run(tc.command+"/"+tc.shell, func(t *testing.T) {
			before := shellTestArgs(tc.command, tc.shell)
			got := newCodexToolCompatibility("powershell", false).arguments(before)
			if !tc.want {
				if got != before {
					t.Fatalf("unexpected argument rewrite: %s", got)
				}
				return
			}
			if ojson.Get(got, "shell").String() != "powershell" || ojson.Get(got, "cmd").String() != tc.command {
				t.Fatalf("incorrect shell or changed command: %s", got)
			}
			doc := ojson.NewDocString(got)
			_ = doc.Set("shell", tc.shell)
			if doc.String() != before {
				t.Fatalf("changed arguments other than shell: %s", got)
			}
		})
	}
	for _, before := range []string{`{`, `[]`, `{"cmd":1,"shell":"bash"}`, `{"cmd":"Get-Content file","shell":false}`} {
		if got := newCodexToolCompatibility("pwsh", false).arguments(before); got != before {
			t.Fatalf("modified invalid arguments %q", before)
		}
	}
	for _, shell := range []string{"powershell", "pwsh", " PWSH "} {
		for _, before := range []string{`{"cmd":"Get-Content file"}`, `{"cmd":"Get-Content file","shell":null}`, `{"cmd":"Get-Content file","shell":"bash"}`} {
			got := newCodexToolCompatibility(shell, false).arguments(before)
			if ojson.Get(got, "shell").String() != "powershell" || ojson.Get(got, "cmd").String() != "Get-Content file" {
				t.Fatalf("shell=%q: did not emit canonical shell or changed command: %s", shell, got)
			}
		}
	}
}

func TestCodexShellCompatibilityWindowsSearchPaths(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    bool
	}{
		{`rg -n -S "DataChangeRecords.Where|InsertOnSubmit\(packaging\)" PortalSHService\CreatePEBom.cs`, true},
		{`rg -n -S "SynchronizerSaleOrder|so_somainsh" PortalSHService\NCSynchronizer.cs`, true},
		{`rg -n "<TargetFramework|ProjectReference|OutputType" Portal.WebApi\Portal.WebApi.csproj`, true},
		{`rg --files sdk\api\handlers\openai -g '*.go'`, true},
		{`rg -nS needle .\sdk\api`, true},
		{`rg -e '\w+\s+' --glob '*.go' sdk\api`, true},
		{`rg --regexp=needle sdk\api`, true},
		{`rg -f patterns.txt sdk\api`, true},
		{`rg -- needle ..\sdk\api`, true},
		{`rg.exe -n needle sdk\api`, true},
		{`rg --files D:\workspace\CLIProxyAPI`, true},
		{`rg --files \\server\share\src`, true},
		{`git status --short; rg -n needle sdk\api`, true},
		{`fd -e go handler sdk\api`, true},
		{`fd --type f handler .\sdk\api`, true},
		{`fd -g '*.go' sdk\api`, true},
		{`rg -n '\w+\s+' sdk/api`, false},
		{`rg -n src\file`, false},
		{`rg -e src\file .`, false},
		{`rg --regexp=src\file .`, false},
		{`rg -g src\file needle .`, false},
		{`rg --glob=src\file needle .`, false},
		{`rg --replace src\file needle .`, false},
		{`rg --ignore-file src\ignore needle .`, false},
		{`rg --unknown src\pattern sdk\api`, false},
		{`rg needle sdk\api --unknown`, false},
		{`rg needle sdk\api --pre bash`, false},
		{`rg --files sdk\api\`, true},
		{`rg needle 'sdk\api'`, false},
		{`rg needle "sdk\api"`, false},
		{`rg needle 'unterminated sdk\api`, false},
		{`rg needle sdk\\api`, false},
		{`rg needle sdk\ api`, false},
		{`rg needle /tmp/sdk\api`, false},
		{`rg needle src\[abc]`, false},
		{`rg needle src\*.go`, false},
		{`rg needle . # sdk\api`, false},
		{`echo rg needle sdk\api`, false},
		{`bash -c 'rg needle sdk\api'`, false},
		{`wsl rg needle sdk\api`, false},
		{`git status; bash -c 'rg needle sdk\api'`, false},
		{"rg needle sdk\\api <<'EOF'\ntext\nEOF", false},
		{"cat <<'EOF'\nrg needle sdk\\api\nEOF", false},
		{`fd -e src\file needle .`, false},
		{`fd src\file .`, false},
	} {
		t.Run(tc.command, func(t *testing.T) {
			before := shellTestArgs(tc.command, "bash")
			got := newCodexToolCompatibility("powershell", false).arguments(before)
			want := before
			if tc.want {
				want = shellTestArgs(tc.command, "powershell")
			}
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			if disabled := newCodexToolCompatibility("", true).arguments(before); disabled != before {
				t.Fatalf("disabled shell compatibility changed arguments: %s", disabled)
			}
		})
	}
}

// Use split JSON argument tokens and an interleaved unrelated tool. Clients must
// reconstruct exactly the same arguments from deltas, done, and terminal output.
func shellTestEvents() [][]byte {
	args := shellTestArgs("@'\n中文 report\n'@ | Write-Output", "bash")
	item := ojson.NewDocString(`{"id":"fc_shell","type":"function_call","name":"exec_command","call_id":"call_shell","arguments":""}`)
	_ = item.Set("arguments", args)
	full := item.String()
	_ = item.Set("arguments", "")
	parts := []struct{ kind, raw string }{
		{"response.created", `"response":{"id":"resp_shell"}`},
		{"response.output_item.added", `"output_index":0,"item":` + item.String()},
		{"response.function_call_arguments.delta", `"output_index":0,"item_id":"fc_shell","delta":""`},
		{"response.output_item.done", `"output_index":1,"item":{"id":"fc_other","type":"function_call","name":"other","arguments":"{}"}`},
		{"response.function_call_arguments.delta", `"output_index":0,"item_id":"fc_shell","delta":""`},
		{"response.function_call_arguments.done", `"output_index":0,"item_id":"fc_shell","arguments":""`},
		{"response.output_item.done", `"output_index":0,"item":` + full},
		{"response.completed", `"response":{"id":"resp_shell","status":"completed","output":[` + full + `,{"id":"fc_other","type":"function_call","name":"other","arguments":"{}"}]}`},
	}
	var events [][]byte
	split := strings.Index(args, `\n`) + 1
	for i, part := range parts {
		doc := ojson.NewDocString(fmt.Sprintf(`{"type":%q,"sequence_number":%d,%s}`, part.kind, i, part.raw))
		switch i {
		case 2:
			_ = doc.Set("delta", args[:split])
		case 4:
			_ = doc.Set("delta", args[split:])
		case 5:
			_ = doc.Set("arguments", args)
		}
		events = append(events, doc.Bytes())
	}
	return events
}

func checkShellTestEvents(t *testing.T, events [][]byte) {
	t.Helper()
	if len(events) != 8 {
		t.Fatalf("got %d events, want 8", len(events))
	}
	var deltas strings.Builder
	var done, itemDone, terminal string
	for i, body := range events {
		root := ojson.ParseBytes(body)
		if root.Get("sequence_number").Int() != int64(i) {
			t.Fatalf("event order changed at %d: %s", i, body)
		}
		switch root.Get("type").String() {
		case "response.function_call_arguments.delta":
			deltas.WriteString(root.Get("delta").String())
		case "response.function_call_arguments.done":
			done = root.Get("arguments").String()
		case "response.output_item.done":
			if root.Get("item.id").String() == "fc_shell" {
				itemDone = root.Get("item.arguments").String()
			} else if root.Get("item.arguments").String() != "{}" {
				t.Fatal("unrelated tool arguments changed")
			}
		case "response.completed":
			terminal = root.Get("response.output.0.arguments").String()
		}
	}
	if done != deltas.String() || done != itemDone || done != terminal || ojson.Get(done, "shell").String() != "powershell" {
		t.Fatalf("inconsistent tool arguments: delta=%q done=%q item=%q terminal=%q", deltas.String(), done, itemDone, terminal)
	}
}

func TestCodexShellCompatibilitySSE(t *testing.T) {
	var output bytes.Buffer
	framer := &responsesSSEFramer{toolCompatibility: newCodexToolCompatibility("powershell", false)}
	for _, event := range shellTestEvents() {
		frame := append(append([]byte("id: preserved\ndata: "), event...), '\n', '\n')
		// Exercise transport chunks split inside JSON strings.
		for len(frame) > 0 {
			n := min(11, len(frame))
			framer.WriteChunk(&output, frame[:n])
			frame = frame[n:]
		}
	}
	framer.Flush(&output)
	var events [][]byte
	for _, frame := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n\n")) {
		if !bytes.Contains(frame, []byte("id: preserved")) {
			t.Fatal("SSE metadata was lost")
		}
		body, _ := responsesSSEDataPayload(frame)
		events = append(events, body)
	}
	checkShellTestEvents(t, events)
}

func TestCodexShellCompatibilityStandaloneStringTransports(t *testing.T) {
	command := "git log --all --reverse --format=\"%h %ad %an\" --date=format:\"%Y-%m-%d %H:%M\"; \"`n--- branches ---\"; git branch -a -vv"
	checkShellCompatibilityCommandTransports(t, command)
}

func TestCodexShellCompatibilityWindowsPathTransports(t *testing.T) {
	checkShellCompatibilityCommandTransports(t, `rg -n "<TargetFramework|ProjectReference|OutputType" Portal.WebApi\Portal.WebApi.csproj`)
}

func checkShellCompatibilityCommandTransports(t *testing.T, command string) {
	t.Helper()
	arguments := shellTestArgs(command, "bash")
	events := shellTestEvents()
	for i, event := range events {
		doc := ojson.NewDoc(event)
		switch i {
		case 2:
			_ = doc.Set("delta", arguments[:len(arguments)/2])
		case 4:
			_ = doc.Set("delta", arguments[len(arguments)/2:])
		case 5:
			_ = doc.Set("arguments", arguments)
		case 6:
			_ = doc.Set("item.arguments", arguments)
		case 7:
			_ = doc.Set("response.output.0.arguments", arguments)
		}
		events[i] = doc.Bytes()
	}
	for _, sse := range []bool{false, true} {
		s := newCodexToolCompatibility("powershell", true)
		var output [][]byte
		for _, event := range events {
			if !sse {
				output = append(output, s.event(event)...)
				continue
			}
			frame := append(append([]byte("data: "), event...), '\n', '\n')
			for _, out := range s.sseFrame(frame) {
				payload, _ := responsesSSEDataPayload(out)
				output = append(output, payload)
			}
		}
		checkShellTestEvents(t, output)
		if got := ojson.GetBytes(output[6], "item.arguments").String(); ojson.Get(got, "cmd").String() != command {
			t.Fatal("stream repair changed command text")
		}
	}
	response := []byte(ojson.GetBytes(events[7], "response").Raw)
	got := newCodexToolCompatibility("powershell", true).response(response)
	args := ojson.GetBytes(got, "output.0.arguments").String()
	if ojson.Get(args, "shell").String() != "powershell" || ojson.Get(args, "cmd").String() != command {
		t.Fatalf("incorrect non-stream repair: %s", got)
	}
}

func TestCodexShellCompatibilityClientScopeAndResponse(t *testing.T) {
	h, _, c, _ := newResponsesStreamTestHandler(t)
	cfg := &sdkconfig.SDKConfig{}
	cfg.Client.Codex.ShellCompatibility = "powershell"
	h.UpdateClients(cfg)
	if h.newCodexToolCompatibility(c) != nil {
		t.Fatal("enabled compatibility for a non-Codex client")
	}
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.0")
	s := h.newCodexToolCompatibility(c)
	if s == nil {
		t.Fatal("configured Codex client was not enabled")
	}
	response := ojson.GetBytes(shellTestEvents()[7], "response").Raw
	got := s.response([]byte(response))
	if ojson.Get(ojson.GetBytes(got, "output.0.arguments").String(), "shell").String() != "powershell" {
		t.Fatalf("non-stream response was not repaired: %s", got)
	}
	if newCodexToolCompatibility("", false) != nil || newCodexToolCompatibility("bash", false) != nil {
		t.Fatal("disabled or unsupported shell enabled compatibility")
	}
}

type shellResponseExecutor struct {
	compactCaptureExecutor
	payload []byte
}

func (e *shellResponseExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	if e.payload != nil {
		return coreexecutor.Response{Payload: e.payload}, nil
	}
	return coreexecutor.Response{Payload: []byte(ojson.GetBytes(shellTestEvents()[7], "response").Raw)}, nil
}

func TestCodexShellCompatibilityHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	executor := &shellResponseExecutor{}
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: "shell-http-test", Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "shell-test-model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	for _, shell := range []string{"", "powershell", "pwsh"} {
		cfg := &sdkconfig.SDKConfig{}
		cfg.Client.Codex.ShellCompatibility = shell
		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(cfg, manager))
		router := gin.New()
		router.POST("/v1/responses", h.Responses)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"shell-test-model","input":"hello"}`))
		req.Header.Set("User-Agent", "codex_cli_rs/0.177.0")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		want := "powershell"
		if shell == "" {
			want = "bash"
		}
		args := ojson.GetBytes(recorder.Body.Bytes(), "output.0.arguments").String()
		if recorder.Code != http.StatusOK || ojson.Get(args, "shell").String() != want {
			t.Fatalf("shell=%q: status=%d body=%s", shell, recorder.Code, recorder.Body.String())
		}
	}
}

func TestCodexShellCompatibilityWebsocket(t *testing.T) {
	gin.SetMode(gin.TestMode)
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
		cfg.Client.Codex.ShellCompatibility = "powershell"
		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(cfg, nil))
		data := make(chan []byte, 8)
		for _, event := range shellTestEvents() {
			data <- event
		}
		close(data)
		_, _, _, errMsg, errForward := h.forwardResponsesWebsocket(c, newResponsesWebsocketWriter(conn), func(...interface{}) {}, data, make(chan *interfaces.ErrorMessage), newInMemoryWebsocketTimelineLog(), "shell-test")
		if errMsg != nil {
			serverResult <- errMsg.Error
		} else {
			serverResult <- errForward
		}
	}))
	defer server.Close()
	header := http.Header{"User-Agent": {"codex_cli_rs/0.177.0"}}
	conn, _, errDial := websocket.DefaultDialer.DialContext(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), header)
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
	checkShellTestEvents(t, events)
	if errServer := <-serverResult; errServer != nil {
		t.Fatal(errServer)
	}
}

func TestCodexShellCompatibilityIncompleteAndOversized(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		s := newCodexToolCompatibility("powershell", false)
		events := shellTestEvents()[1:3]
		if oversized {
			doc := ojson.NewDoc(events[1])
			_ = doc.Set("delta", strings.Repeat("x", codexShellBufferBytes))
			events[1] = doc.Bytes()
		}
		var got [][]byte
		for _, event := range events {
			got = append(got, s.event(event)...)
		}
		got = append(got, s.drain(false)...)
		if len(got) != len(events) {
			t.Fatal("lost incomplete tool events")
		}
		for i := range got {
			if !bytes.Equal(got[i], events[i]) {
				t.Fatal("modified incomplete or oversized arguments")
			}
		}
	}
}

func TestCodexShellCompatibilityStreamVariants(t *testing.T) {
	for _, variant := range []string{"disabled", "index-only", "inconsistent-delta", "inconsistent-done"} {
		t.Run(variant, func(t *testing.T) {
			events := shellTestEvents()
			s := newCodexToolCompatibility("powershell", false)
			switch variant {
			case "disabled":
				s = nil
			case "index-only":
				for _, i := range []int{2, 4, 5} {
					doc := ojson.NewDoc(events[i])
					_ = doc.Delete("item_id")
					events[i] = doc.Bytes()
				}
			case "inconsistent-delta", "inconsistent-done":
				i, path := 2, "delta"
				if variant == "inconsistent-done" {
					i, path = 5, "arguments"
				}
				doc := ojson.NewDoc(events[i])
				_ = doc.Set(path, "inconsistent")
				events[i] = doc.Bytes()
			}
			var got [][]byte
			for _, event := range events {
				got = append(got, s.event(event)...)
			}
			if variant == "index-only" {
				checkShellTestEvents(t, got)
				return
			}
			if len(got) != len(events) {
				t.Fatalf("lost events: %d", len(got))
			}
			for i := range events {
				if !bytes.Equal(got[i], events[i]) {
					t.Fatalf("changed passthrough event %d: %s", i, got[i])
				}
			}
		})
	}
}

func TestCodexShellCompatibilityInterleavedCalls(t *testing.T) {
	s := newCodexToolCompatibility("powershell", false)
	events := shellTestEvents()
	var got [][]byte
	for _, i := range []int{1, 2, 4, 5, 6} {
		for _, id := range []string{"fc_a", "fc_b"} {
			doc := ojson.NewDoc(events[i])
			if doc.Get("item").Exists() {
				_ = doc.Set("item.id", id)
			} else {
				_ = doc.Set("item_id", id)
			}
			index := 0
			if id == "fc_b" {
				index = 1
			}
			_ = doc.Set("output_index", index)
			got = append(got, s.event(doc.Bytes())...)
		}
	}
	if len(got) != 10 {
		t.Fatalf("lost interleaved events: %d", len(got))
	}
	for _, id := range []string{"fc_a", "fc_b"} {
		var delta strings.Builder
		var final string
		for _, event := range got {
			root := ojson.ParseBytes(event)
			if root.Get("item_id").String() == id {
				delta.WriteString(root.Get("delta").String())
			}
			if root.Get("item.id").String() == id && root.Get("type").String() == "response.output_item.done" {
				final = root.Get("item.arguments").String()
			}
		}
		if final != delta.String() || ojson.Get(final, "shell").String() != "powershell" {
			t.Fatalf("inconsistent interleaved call %s: delta=%s final=%s", id, delta.String(), final)
		}
	}
}

func TestCodexShellCompatibilitySSECommentsAndFlush(t *testing.T) {
	for _, complete := range []bool{false, true} {
		s := newCodexToolCompatibility("powershell", false)
		var got [][]byte
		events := shellTestEvents()[1:7]
		if !complete {
			events = events[:2]
		}
		comment := []byte(": keep-alive\n\n")
		for i, event := range events {
			got = append(got, s.sseFrame(append(append([]byte("data: "), event...), '\n', '\n'))...)
			if i == 0 {
				got = append(got, s.sseFrame(comment)...)
			}
		}
		got = append(got, s.sseOutput(s.drain(false))...)
		if len(got) != len(events)+1 || !bytes.Equal(got[1], comment) {
			t.Fatal("SSE comment or incomplete events lost")
		}
		if !complete {
			for i, event := range events {
				index := i
				if i > 0 {
					index++
				}
				payload, _ := responsesSSEDataPayload(got[index])
				if !bytes.Equal(event, payload) {
					t.Fatal("incomplete SSE arguments modified")
				}
			}
		}
	}
}
