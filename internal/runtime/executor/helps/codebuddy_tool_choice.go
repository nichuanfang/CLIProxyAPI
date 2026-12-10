package helps

import (
	"errors"

	"github.com/MoeForge/moego/ojson"
)

// NormalizeCodeBuddyToolChoiceDoc enforces disabled tools without changing history.
// The gateway accepts but ignores "none" while tool definitions are present.
func NormalizeCodeBuddyToolChoiceDoc(doc *ojson.Doc) {
	if doc != nil && doc.Get("tool_choice").String() == "none" {
		_ = doc.Delete("tools")
	}
}

// ValidateCodeBuddyToolChoiceDoc rejects forced tool choices that CodeBuddy
// cannot enforce. The gateway rejects OpenAI objects and silently treats
// "required" and function-name strings as automatic selection (live-verified
// on 2026-12-10). Validate after payload rules so operators can normalize them.
func ValidateCodeBuddyToolChoiceDoc(doc *ojson.Doc) error {
	if doc == nil {
		return nil
	}
	choice := doc.Get("tool_choice")
	if !choice.Exists() || choice.Type == ojson.Null {
		return nil
	}
	if choice.Type == ojson.String {
		switch choice.String() {
		case "none":
			if tools := doc.Get("tools"); tools.IsArray() && len(tools.Array()) > 0 {
				return errors.New("codebuddy: tool_choice none cannot be enforced with tools present; also filter tools in payload rules")
			}
			return nil
		case "", "auto":
			return nil
		}
	}
	return errors.New("codebuddy: forced tool_choice is not supported by the upstream; use auto or none")
}
