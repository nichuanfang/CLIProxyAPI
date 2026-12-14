package openai

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

const (
	codexShellBufferBytes  = 1 << 20
	codexShellBufferFrames = 4096
)

// codexToolCompatibility repairs one downstream response's function arguments.
// Buffer tool events until item.done so deltas, final arguments, and replay agree.
type codexToolCompatibility struct {
	shell       string
	deduplicate bool
	pending     [][]byte
	bytes       int
	active      map[string]bool
	indexes     map[string]string
	rewrites    map[string]codexShellRewrite
	disabled    bool
	sseFrames   [][]byte
	sseBytes    int
}

// sseFrame retains SSE fields while the JSON event buffer waits for a full call.
func (s *codexToolCompatibility) sseFrame(frame []byte) [][]byte {
	if s == nil {
		return [][]byte{frame}
	}
	payload, _ := responsesSSEDataPayload(frame)
	s.sseFrames = append(s.sseFrames, bytes.Clone(frame))
	s.sseBytes += len(frame)
	var events [][]byte
	if s.sseBytes > codexShellBufferBytes || len(s.sseFrames) > codexShellBufferFrames {
		s.disabled = true
		events = append(s.drain(false), payload)
	} else if bytes.Equal(payload, []byte("[DONE]")) {
		events = append(s.drain(false), payload)
	} else {
		events = s.event(payload)
	}
	return s.sseOutput(events)
}

func (s *codexToolCompatibility) sseOutput(events [][]byte) [][]byte {
	frames := make([][]byte, 0, len(events))
	for i, payload := range events {
		frame := s.sseFrames[i]
		s.sseBytes -= len(frame)
		original, _ := responsesSSEDataPayload(frame)
		if !bytes.Equal(original, payload) {
			frame = responsesSSEFrameWithData(frame, payload)
		}
		frames = append(frames, frame)
	}
	s.sseFrames = s.sseFrames[len(events):]
	if len(s.sseFrames) == 0 {
		s.sseFrames = nil
	}
	return frames
}

type codexShellRewrite struct {
	before string
	after  string
}

func (h *OpenAIResponsesAPIHandler) newCodexToolCompatibility(c *gin.Context) *codexToolCompatibility {
	if h == nil || h.BaseAPIHandler == nil || !isCodexResponsesClientRequest(c) {
		return nil
	}
	cfg := h.CurrentConfig()
	if cfg == nil {
		return nil
	}
	return newCodexToolCompatibility(cfg.Client.Codex.ShellCompatibility, cfg.Client.Codex.DeduplicateToolArguments)
}

func newCodexToolCompatibility(shell string, deduplicate bool) *codexToolCompatibility {
	shell = strings.ToLower(strings.TrimSpace(shell))
	if shell == "pwsh" {
		shell = "powershell"
	}
	if shell != "powershell" {
		shell = ""
	}
	if shell == "" && !deduplicate {
		return nil
	}
	return &codexToolCompatibility{shell: shell, deduplicate: deduplicate, active: make(map[string]bool), indexes: make(map[string]string), rewrites: make(map[string]codexShellRewrite)}
}

func (s *codexToolCompatibility) handlesItem(item ojson.Result) bool {
	return item.Get("type").String() == "function_call" && (s.deduplicate || isCodexExecCommand(item))
}

func (s *codexToolCompatibility) itemArguments(item ojson.Result) string {
	return s.repairArguments(item.Get("arguments").String(), isCodexExecCommand(item))
}

func isCodexExecCommand(item ojson.Result) bool {
	if item.Get("type").String() != "function_call" {
		return false
	}
	switch item.Get("name").String() {
	case "exec_command", "functions.exec_command", "functions__exec_command", "mcp__codex_app__exec_command":
		return true
	default:
		return false
	}
}

func codexShellItemKey(event ojson.Result) string {
	if id := event.Get("item.id").String(); id != "" {
		return id
	}
	if id := event.Get("item_id").String(); id != "" {
		return id
	}
	if index := event.Get("output_index"); index.Exists() {
		return "index:" + index.Raw
	}
	return ""
}

func (s *codexToolCompatibility) itemKey(event ojson.Result) string {
	key := codexShellItemKey(event)
	if strings.HasPrefix(key, "index:") {
		if id := s.indexes[key]; id != "" {
			return id
		}
	}
	return key
}

func (s *codexToolCompatibility) arguments(arguments string) string {
	return s.repairArguments(arguments, true)
}

func (s *codexToolCompatibility) repairArguments(arguments string, repairShell bool) string {
	if s == nil || len(arguments) > codexShellBufferBytes || !ojson.Valid(arguments) {
		return arguments
	}
	root := ojson.Parse(arguments)
	if !root.IsObject() {
		return arguments
	}
	var keys []string
	values := make(map[string]ojson.Result)
	duplicate, conflict := false, false
	root.ForEach(func(key, value ojson.Result) bool {
		name := key.String()
		if before, exists := values[name]; exists {
			duplicate = true
			// Compare raw numbers to retain precision and numeric spelling. Strings
			// may differ only in JSON escaping; nested values stay byte-exact.
			equal := before.Type == value.Type && (before.Raw == value.Raw || (value.Type == ojson.String && before.String() == value.String()))
			if !equal {
				conflict = true
				return false
			}
			return true
		}
		values[name] = value
		keys = append(keys, name)
		return true
	})
	if conflict || (duplicate && !s.deduplicate) {
		return arguments
	}
	doc := ojson.NewDocString(arguments)
	changed := false
	if duplicate {
		doc = ojson.NewDocString("{}")
		for _, key := range keys {
			if errSet := doc.SetRaw(":"+ojson.Escape(key), values[key].Raw); errSet != nil {
				return arguments
			}
		}
		changed = true
	}
	if repairShell && s.shell != "" && doc.Get("cmd").Type == ojson.String && codexBashShell(doc.Get("shell")) && hasPowerShellCommand(doc.Get("cmd").String()) {
		if errSet := doc.Set("shell", s.shell); errSet != nil {
			return arguments
		}
		changed = true
	}
	if changed {
		return doc.String()
	}
	return arguments
}

func codexBashShell(shell ojson.Result) bool {
	if shell.Exists() && shell.Type != ojson.Null {
		if shell.Type != ojson.String {
			return false
		}
		name := strings.ToLower(strings.TrimSpace(shell.String()))
		name = strings.ReplaceAll(name, "\\", "/")
		name = name[strings.LastIndexByte(name, '/')+1:]
		name = strings.TrimSuffix(name, ".exe")
		if name != "" && name != "bash" && name != "sh" {
			return false
		}
	}
	return true
}

// Recognize PowerShell syntax and bare Windows search paths at command positions.
// Bash wrappers and heredocs can intentionally contain PowerShell source text.
func hasPowerShellCommand(command string) bool {
	trimmed := strings.TrimLeft(command, " \t\r\n(")
	first := strings.Fields(trimmed)
	if len(first) == 0 {
		return false
	}
	switch strings.ToLower(first[0]) {
	case "bash", "sh", "zsh", "wsl", "wsl.exe", "powershell", "powershell.exe", "pwsh", "pwsh.exe", "cmd", "cmd.exe":
		return false
	}
	quote := byte(0)
	quotedExpression := false
	start, found := true, false
	for i := 0; i < len(command); {
		ch := command[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else if (ch == '\\' && quote != '\'' || ch == '`' && quote == '"') && i+1 < len(command) {
				i++
			} else if quote == '"' && quotedExpression && isPowerShellLastExitCode(command[i:]) {
				found = true
			}
			i++
			continue
		}
		if ch == '@' && i+2 < len(command) && (command[i+1] == '\'' || command[i+1] == '"') && (command[i+2] == '\r' || command[i+2] == '\n') {
			// Here-string contents are literal command data, including quotes,
			// comment markers, and Bash heredoc text.
			closing := string(command[i+1]) + "@"
			end := i + 2
			closed := false
			for end < len(command) {
				next := strings.IndexByte(command[end:], '\n')
				lineEnd := len(command)
				if next >= 0 {
					lineEnd = end + next
				}
				line := strings.TrimLeft(command[end:lineEnd], " \t")
				if strings.HasPrefix(line, closing) && (len(line) == len(closing) || strings.ContainsRune(" \t\r|;),}", rune(line[len(closing)]))) {
					// Resume after the marker so a trailing pipe or statement is scanned.
					i = end + len(command[end:lineEnd]) - len(line) + len(closing)
					found, start, closed = true, false, true
					break
				}
				end = lineEnd + 1
			}
			if !closed {
				return false
			}
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			if ch == '"' && start && hasPowerShellStringEscape(command[i+1:]) {
				found = true
			}
			quotedExpression = start
			quote, start = ch, false
			i++
			continue
		}
		if ch == '#' {
			for i < len(command) && command[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '<' && i+1 < len(command) && command[i+1] == '<' {
			return false
		}
		if ch == '&' {
			if i+1 < len(command) && command[i+1] == '&' {
				start = true
				i += 2
				continue
			}
			// A call operator starts a command; Bash's background operator ends one.
			operand := strings.TrimLeft(command[i+1:], " \t")
			if start && len(operand) > 0 && (operand[0] == '\'' || operand[0] == '"' || operand[0] == '$') {
				found = true
			}
		}
		if strings.ContainsRune("|;\n&", rune(ch)) {
			start = true
			i++
			continue
		}
		if strings.ContainsRune(" \t\r()", rune(ch)) {
			i++
			continue
		}
		if start && (isPowerShellAssignment(command[i:]) || isPowerShellLastExitCode(command[i:]) || isPowerShellStaticCall(command[i:])) {
			found = true
		}
		end := i
		for end < len(command) && !strings.ContainsRune(" \t\r\n|;&()'\"`", rune(command[end])) {
			end++
		}
		token := strings.ToLower(command[i:end])
		if strings.HasPrefix(token, "$env:") || strings.HasSuffix(token, ">$null") {
			found = true
		}
		if start {
			switch token {
			case "rg", "rg.exe", "fd", "fd.exe":
				found = found || hasWindowsSearchPath(command[end:], strings.TrimSuffix(token, ".exe"))
			case "if", "elseif":
				if strings.HasPrefix(strings.TrimLeft(command[end:], " \t"), "(") {
					start, i = true, end
					continue
				}
			case "get-content", "get-childitem", "get-command", "get-item", "get-location", "get-process", "get-filehash",
				"start-process", "stop-process", "wait-process",
				"select-object", "select-string", "sort-object", "where-object", "foreach-object",
				"format-list", "format-table", "test-path", "test-netconnection", "join-path", "split-path", "resolve-path",
				"set-content", "add-content", "out-file", "out-null", "write-output", "write-host",
				"new-item", "copy-item", "move-item", "remove-item", "set-location",
				"convertfrom-json", "convertto-json", "measure-object":
				found = true
			}
		}
		start = false
		i = end
	}
	return found
}

// Only positional search paths provide evidence; patterns and option values may
// contain backslashes intentionally. Unknown options leave the command alone.
func hasWindowsSearchPath(command, tool string) bool {
	patternSeen, positional, found := false, false, false
	for {
		word, rest, bare := codexSearchArgument(command)
		if word == "" {
			return found
		}
		command = rest
		if !positional && strings.HasPrefix(strings.TrimLeft(word, "'\""), "-") && word != "-" {
			if !bare {
				return false
			}
			option, _, attached := strings.Cut(word, "=")
			if tool == "rg" {
				switch option {
				case "--files":
					patternSeen = true
					continue
				case "-e", "--regexp", "-f", "--file":
					patternSeen = true
					if !attached {
						_, command, _ = codexSearchArgument(command)
					}
					continue
				}
			}
			if tool == "fd" && (option == "-g" || option == "--glob") {
				continue
			}
			switch option {
			case "--":
				positional = true
			case "-g", "--glob", "--iglob", "--type", "--type-not", "--ignore-file",
				"--replace", "--encoding", "--max-depth", "--max-count", "--max-filesize",
				"--color", "--sort", "--sortr", "--threads", "--exclude", "--extension",
				"-e", "-E", "-t", "-T", "-r", "-A", "-B", "-C", "-m", "-j", "-d":
				if !attached {
					_, command, _ = codexSearchArgument(command)
				}
			case "--hidden", "--no-ignore", "--follow", "--fixed-strings", "--ignore-case",
				"--case-sensitive", "--smart-case", "--line-number", "--with-filename",
				"--files-with-matches", "--files-without-match", "--count", "--quiet",
				"--multiline", "--text", "--absolute-path", "--full-path":
			default:
				flags := "nNiIvVsSwWxXoOlLqzUuFPHh0ac"
				if tool == "fd" {
					flags = "HILsSiql0apF"
				}
				if attached || strings.TrimLeft(word[1:], flags) != "" {
					return false
				}
			}
			continue
		}
		if !patternSeen {
			patternSeen = true
			continue
		}
		if bare && isBareWindowsSearchPath(word) {
			found = true
		}
	}
}

// Retain raw words so quoted paths and escaped shell characters cannot trigger
// repair. Stop at shell operators instead of scanning another command's data.
func codexSearchArgument(command string) (word, rest string, bare bool) {
	command = strings.TrimLeft(command, " \t\r")
	quote := byte(0)
	bare = true
	i := 0
	for i < len(command) {
		ch := command[i]
		if quote == 0 && strings.ContainsRune(" \t\r\n|;&()<>#", rune(ch)) {
			break
		}
		if quote == 0 && (ch == '\'' || ch == '"' || ch == '`') {
			quote, bare = ch, false
		} else if ch == quote {
			quote = 0
		} else if ch == '\\' && quote != '\'' && i+1 < len(command) {
			if strings.ContainsRune(" \t\r\n|;&()<>#'\"`", rune(command[i+1])) {
				bare = false
			}
			i++
		}
		i++
	}
	if quote != 0 {
		return "", "", false
	}
	return command[:i], command[i:], bare
}

func isBareWindowsSearchPath(word string) bool {
	if strings.ContainsAny(word, "/$`'\"[]{}()*?+!<>=,#") {
		return false
	}
	path := strings.TrimPrefix(word, `\\`)
	separator := strings.IndexByte(path, '\\')
	return separator > 0 && separator < len(path)-1 && !strings.Contains(path, `\\`)
}

// An unmatched backtick escape in a standalone string is PowerShell syntax.
// Paired backticks may be intentional Bash command substitution.
func hasPowerShellStringEscape(command string) bool {
	backticks, escapedWhitespace := 0, false
	for i := 0; i < len(command); i++ {
		switch command[i] {
		case '\\':
			i++
		case '"':
			return escapedWhitespace && backticks%2 != 0
		case '`':
			backticks++
			if i+1 < len(command) && strings.ContainsRune("nrt", rune(command[i+1])) {
				escapedWhitespace = true
			}
		}
	}
	return false
}

func isPowerShellLastExitCode(command string) bool {
	const name = "$LASTEXITCODE"
	const braced = "${LASTEXITCODE}"
	if len(command) >= len(braced) && strings.EqualFold(command[:len(braced)], braced) {
		return true
	}
	if len(command) < len(name) || !strings.EqualFold(command[:len(name)], name) {
		return false
	}
	return len(command) == len(name) || !isPowerShellNameByte(command[len(name)])
}

func isPowerShellNameByte(ch byte) bool {
	return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_'
}

// Require a static method call, rather than a Bash glob such as [abc]::filename.
func isPowerShellStaticCall(command string) bool {
	if !strings.HasPrefix(command, "[") {
		return false
	}
	end := 1
	for end < len(command) && (isPowerShellNameByte(command[end]) || command[end] == '.' || command[end] == '+') {
		end++
	}
	if end == 1 || !strings.HasPrefix(command[end:], "]::") {
		return false
	}
	member := end + 3
	end = member
	for end < len(command) && isPowerShellNameByte(command[end]) {
		end++
	}
	return end > member && strings.HasPrefix(strings.TrimLeft(command[end:], " \t"), "(")
}

func isPowerShellAssignment(command string) bool {
	if len(command) < 3 || command[0] != '$' {
		return false
	}
	i := 1
	for i < len(command) {
		ch := command[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' || (i > 1 && ch >= '0' && ch <= '9') || ch == ':' {
			i++
			continue
		}
		break
	}
	if i == 1 {
		return false
	}
	rest := strings.TrimLeft(command[i:], " \t")
	return strings.HasPrefix(rest, "=") && !strings.HasPrefix(rest, "==")
}

func (s *codexToolCompatibility) response(body []byte) []byte {
	if s == nil || !ojson.ValidBytes(body) {
		return body
	}
	doc := ojson.NewDoc(body)
	changed := false
	for i, item := range doc.Get("output").Array() {
		if !s.handlesItem(item) || item.Get("arguments").Type != ojson.String {
			continue
		}
		before := item.Get("arguments").String()
		if after := s.itemArguments(item); after != before {
			_ = doc.Set("output."+strconv.Itoa(i)+".arguments", after)
			changed = true
		}
	}
	if changed {
		return doc.Bytes()
	}
	return body
}

// event preserves event count and sequence numbers, including interleaved tools.
// Oversized or incomplete tool streams pass through without argument repair.
func (s *codexToolCompatibility) event(body []byte) [][]byte {
	if s == nil {
		return [][]byte{body}
	}
	root := ojson.ParseBytes(body)
	kind := root.Get("type").String()
	if kind == "response.created" {
		// Duplex sockets can carry multiple responses through the same forwarder.
		pending := s.drain(false)
		s.disabled = false
		s.rewrites = make(map[string]codexShellRewrite)
		s.indexes = make(map[string]string)
		return append(pending, body)
	}
	if s.disabled {
		return [][]byte{body}
	}
	key := s.itemKey(root)
	if id, index := root.Get("item.id").String(), root.Get("output_index"); id != "" && index.Exists() {
		s.indexes["index:"+index.Raw] = id
	}
	if len(s.indexes) > codexShellBufferFrames {
		s.disabled = true
		return append(s.drain(false), body)
	}
	if kind == "response.output_item.added" && key != "" && s.handlesItem(root.Get("item")) {
		s.active[key] = true
	}
	if len(s.pending) == 0 && len(s.active) == 0 {
		return [][]byte{s.rewriteEvent(body, nil)}
	}
	s.pending = append(s.pending, append([]byte(nil), body...))
	s.bytes += len(body)
	if s.bytes > codexShellBufferBytes || len(s.pending) > codexShellBufferFrames {
		s.disabled = true
		return s.drain(false)
	}
	if kind == "response.output_item.done" {
		delete(s.active, key)
	}
	if kind == "response.failed" || kind == "response.incomplete" || kind == "error" || kind == "[DONE]" {
		return s.drain(false)
	}
	if len(s.active) == 0 || kind == "response.completed" || kind == "response.done" {
		return s.drain(true)
	}
	return nil
}

func (s *codexToolCompatibility) drain(repair bool) [][]byte {
	if s == nil {
		return nil
	}
	pending := s.pending
	s.pending, s.bytes, s.active = nil, 0, make(map[string]bool)
	if !repair {
		return pending
	}
	deltas := make(map[string]*strings.Builder)
	for _, body := range pending {
		root := ojson.ParseBytes(body)
		key := s.itemKey(root)
		if root.Get("type").String() == "response.output_item.done" && s.handlesItem(root.Get("item")) && root.Get("item.arguments").Type == ojson.String {
			before := root.Get("item.arguments").String()
			if after := s.itemArguments(root.Get("item")); after != before {
				s.rewrites[key] = codexShellRewrite{before, after}
			}
		}
		if root.Get("type").String() == "response.function_call_arguments.delta" {
			if deltas[key] == nil {
				deltas[key] = &strings.Builder{}
			}
			deltas[key].WriteString(root.Get("delta").String())
		}
	}
	for key, delta := range deltas {
		if edit, ok := s.rewrites[key]; ok && delta.String() != edit.before {
			delete(s.rewrites, key)
		}
	}
	// Reject inconsistent final snapshots instead of changing only part of a call.
	for _, body := range pending {
		root := ojson.ParseBytes(body)
		key := s.itemKey(root)
		if edit, ok := s.rewrites[key]; ok {
			var args ojson.Result
			switch root.Get("type").String() {
			case "response.function_call_arguments.done":
				args = root.Get("arguments")
			case "response.output_item.added":
				args = root.Get("item.arguments")
			}
			if args.Exists() && args.String() != "" && args.String() != edit.before {
				delete(s.rewrites, key)
			}
		}
	}
	emitted := make(map[string]bool)
	for i, body := range pending {
		pending[i] = s.rewriteEvent(body, emitted)
	}
	return pending
}

func (s *codexToolCompatibility) rewriteEvent(body []byte, emitted map[string]bool) []byte {
	if len(s.rewrites) == 0 {
		return body
	}
	doc := ojson.NewDoc(body)
	changed := false
	kind := doc.Get("type").String()
	key := s.itemKey(ojson.ParseBytes(body))
	if edit, ok := s.rewrites[key]; ok {
		switch kind {
		case "response.function_call_arguments.delta":
			if emitted != nil {
				delta := ""
				if !emitted[key] {
					delta, emitted[key] = edit.after, true
				}
				_ = doc.Set("delta", delta)
				changed = true
			}
		case "response.function_call_arguments.done":
			_ = doc.Set("arguments", edit.after)
			changed = true
		case "response.output_item.added", "response.output_item.done":
			if doc.Get("item.arguments").String() == edit.before {
				_ = doc.Set("item.arguments", edit.after)
				changed = true
			}
		}
	}
	if kind == "response.completed" || kind == "response.done" {
		for i, item := range doc.Get("response.output").Array() {
			if edit, ok := s.rewrites[item.Get("id").String()]; ok && s.handlesItem(item) && item.Get("arguments").String() == edit.before {
				_ = doc.Set("response.output."+strconv.Itoa(i)+".arguments", edit.after)
				changed = true
			}
		}
	}
	if changed {
		return doc.Bytes()
	}
	return body
}
