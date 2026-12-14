package cli

import "strings"

// agyProduct names the Antigravity product a hook path belongs to, from the
// product directory under .gemini (hooks.md, "Common Input Fields"): "cli"
// for antigravity-cli, "desktop" for antigravity (Antigravity 2.0), "ide" for
// antigravity-ide. It splits p on / and \ and takes the last .gemini segment
// that is followed by exactly one of those three names (whole segment, case
// sensitive). Anything else, including an empty or relative-only path, is "".
func agyProduct(p string) string {
	segs := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
	for i := len(segs) - 2; i >= 0; i-- {
		if segs[i] != ".gemini" {
			continue
		}
		switch segs[i+1] {
		case "antigravity-cli":
			return "cli"
		case "antigravity":
			return "desktop"
		case "antigravity-ide":
			return "ide"
		}
	}
	return ""
}

// agyMultiConversation reports whether either hook path names Antigravity
// Desktop or the IDE, which hold several conversations in one process: a new
// conversationId there is a new tab, not /clear.
func agyMultiConversation(hi HookInput) bool {
	for _, p := range []string{string(hi.TranscriptPath), string(hi.ArtifactDirectoryPath)} {
		if pr := agyProduct(p); pr == "desktop" || pr == "ide" {
			return true
		}
	}
	return false
}
