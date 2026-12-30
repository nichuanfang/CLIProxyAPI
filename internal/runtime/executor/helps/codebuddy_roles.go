package helps

import (
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// NormalizeCodeBuddyDeveloperRole rewrites OpenAI "developer" messages to
// "system". CodeBuddy's channel verification rejects any request that carries a
// developer-role message with code 11128 ("Illegal API invocation from an
// unapproved channel"), regardless of that message's content and regardless of
// the request headers. The official client only sends system/user/assistant/tool
// roles, and "developer" is the OpenAI alias of "system", so folding one into
// the other keeps the instruction semantics intact.
// Call this before applying user payload rules so explicit overrides remain final.
func NormalizeCodeBuddyDeveloperRole(payload []byte) []byte {
	doc := ojson.NewDoc(payload)
	if !NormalizeCodeBuddyDeveloperRoleDoc(doc) {
		return payload
	}
	return doc.Bytes()
}

// NormalizeEmptyCodeBuddyMessagesDoc removes empty history entries while keeping
// assistant tool calls and reasoning messages valid for CodeBuddy.
func NormalizeEmptyCodeBuddyMessagesDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	messages := doc.Get("messages")
	if !messages.IsArray() {
		return false
	}
	items := messages.Array()
	needsChange := false
	for _, message := range items {
		if needsCodeBuddyEmptyMessageNormalization(message) {
			needsChange = true
			break
		}
	}
	if !needsChange {
		return false
	}
	kept := make([]string, 0, len(items))
	for _, message := range items {
		role := strings.TrimSpace(message.Get("role").String())
		content := message.Get("content")
		if isEmptyCodeBuddyMessageContent(content) && (role == "tool" || role == "assistant" && (hasCodeBuddyToolCalls(message) || strings.TrimSpace(message.Get("reasoning_content").String()) != "")) {
			messageDoc := ojson.NewDocString(message.Raw)
			if errSet := messageDoc.Set("content", " "); errSet == nil {
				kept = append(kept, messageDoc.String())
				continue
			}
		}
		if (role == "assistant" || role == "user" || role == "system") && isEmptyCodeBuddyMessageContent(content) {
			if role != "assistant" || (!hasCodeBuddyToolCalls(message) && strings.TrimSpace(message.Get("reasoning_content").String()) == "") {
				continue
			}
		}
		kept = append(kept, message.Raw)
	}
	return doc.SetRawBytes("messages", JoinRawJSONStrings(kept)) == nil
}

func needsCodeBuddyEmptyMessageNormalization(message ojson.Result) bool {
	role := strings.TrimSpace(message.Get("role").String())
	if !isEmptyCodeBuddyMessageContent(message.Get("content")) {
		return false
	}
	return role == "tool" || role == "user" || role == "system" || role == "assistant"
}

func isEmptyCodeBuddyMessageContent(content ojson.Result) bool {
	if !content.Exists() || content.Type == ojson.Null {
		return true
	}
	if content.Type == ojson.String {
		return strings.TrimSpace(content.String()) == ""
	}
	if content.IsArray() {
		for _, part := range content.Array() {
			if part.Type == ojson.String && strings.TrimSpace(part.String()) != "" {
				return false
			}
			if part.IsObject() {
				text := part.Get("text")
				if text.Exists() && strings.TrimSpace(text.String()) != "" {
					return false
				}
				if !text.Exists() && strings.TrimSpace(part.Get("type").String()) != "text" {
					return false
				}
			}
		}
		return true
	}
	return false
}

func hasCodeBuddyToolCalls(message ojson.Result) bool {
	toolCalls := message.Get("tool_calls")
	return toolCalls.IsArray() && len(toolCalls.Array()) > 0
}

// NormalizeCodeBuddyDeveloperRoleDoc normalizes instruction roles in place.
func NormalizeCodeBuddyDeveloperRoleDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	messages := doc.Get("messages")
	if !messages.IsArray() {
		return false
	}
	changed := false
	for i, message := range messages.Array() {
		if message.Get("role").String() != "developer" {
			continue
		}
		if errSet := doc.Set("messages."+strconv.Itoa(i)+".role", "system"); errSet != nil {
			return changed
		}
		changed = true
	}
	return changed
}
