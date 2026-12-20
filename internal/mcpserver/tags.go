package mcpserver

import "strings"

// unknownTag is a send tag outside the allowed list, with the allowed tag it
// most likely meant ("" when none).
type unknownTag struct {
	Tag     string `json:"tag"`
	Suggest string `json:"suggest,omitempty"`
}

// unknownTags returns, in order, the tags that are neither in allowed nor a
// repo:<name> tag.
func unknownTags(tags, allowed []string) []unknownTag {
	known := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		known[a] = true
	}
	var out []unknownTag
	for _, t := range tags {
		if known[t] || strings.HasPrefix(t, "repo:") {
			continue
		}
		out = append(out, unknownTag{Tag: t, Suggest: suggestTag(t, allowed)})
	}
	return out
}

// suggestTag returns the first allowed tag whose part after ":" equals tag
// (gotcha -> kind:gotcha), or that equals tag's part after ":"
// (status:failed -> failed); "" when none.
func suggestTag(tag string, allowed []string) string {
	_, tagTail, tagHas := strings.Cut(tag, ":")
	for _, a := range allowed {
		_, aTail, aHas := strings.Cut(a, ":")
		if (aHas && aTail == tag) || (tagHas && !aHas && a == tagTail) {
			return a
		}
	}
	return ""
}
