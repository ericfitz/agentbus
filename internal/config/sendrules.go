package config

import (
	"fmt"
	"regexp"
	"slices"
)

// SendRules is one channel's or agent's send rules for the MCP send tool
// (#106, ADR 0042): extra allowed tags, tags of which a chat send needs one,
// a body line cap (0 means none) and what a violation does. Enforcement is
// "", "warn" or "reject"; only "reject" refuses.
type SendRules struct {
	Tags         []string `json:"tags"`
	RequiredTags []string `json:"required_tags"`
	BodyMaxLines int      `json:"body_max_lines"`
	Enforcement  string   `json:"enforcement"`
}

const maxBodyMaxLines = 1000

var (
	channelKeyRe = regexp.MustCompile(`^(general/)?[A-Za-z0-9._-]{1,128}$`)
	agentKeyRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

// validateSendRules checks one map; it never writes an entry back.
func validateSendRules(name string, m map[string]SendRules, channel bool) error {
	re := agentKeyRe
	if channel {
		re = channelKeyRe
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !re.MatchString(k) {
			return fmt.Errorf("%s: %q is not a valid key (%s)", name, k, re)
		}
		r := m[k]
		for _, t := range slices.Concat(r.Tags, r.RequiredTags) {
			if !ValidTag(t) {
				return fmt.Errorf("%s: %q: %q is not a valid tag", name, k, t)
			}
		}
		if r.BodyMaxLines < 0 || r.BodyMaxLines > maxBodyMaxLines {
			return fmt.Errorf("%s: %q: body_max_lines must be 0-%d, got %d", name, k, maxBodyMaxLines, r.BodyMaxLines)
		}
		switch r.Enforcement {
		case "", "warn", "reject":
		default:
			return fmt.Errorf("%s: %q: enforcement must be one of warn, reject, got %q", name, k, r.Enforcement)
		}
	}
	return nil
}
