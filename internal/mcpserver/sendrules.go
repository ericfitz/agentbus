package mcpserver

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// matchedRules is one config entry that applies to a send; label is
// "channel <key>" or "agent <key>".
type matchedRules struct {
	label string
	config.SendRules
}

// matchRules returns the channel entry named channel, then the agent entry
// named by the part of as before its first "/" (so Sam covers Sam/impl, never
// Samantha). The bus's own inboxes (dm/agentbus-upgrade, dm/agentbus-lease)
// match nothing: a reply to a bus sender must never be blocked by a rule.
func matchRules(cfg config.Config, as, channel string) []matchedRules {
	if channel == "dm/"+bus.CoordinatorName || channel == "dm/"+bus.LeaseSenderName {
		return nil
	}
	var out []matchedRules
	if r, ok := cfg.Channels[channel]; ok {
		out = append(out, matchedRules{"channel " + channel, r})
	}
	agent, _, _ := strings.Cut(as, "/")
	if r, ok := cfg.Agents[agent]; ok {
		out = append(out, matchedRules{"agent " + agent, r})
	}
	return out
}

// ruleTags returns every Tags and RequiredTags entry, in order.
func ruleTags(rules []matchedRules) []string {
	var out []string
	for _, r := range rules {
		out = append(out, r.Tags...)
		out = append(out, r.RequiredTags...)
	}
	return out
}

// lineBreaks are the line breaks bodyLines counts besides \n; \r\n is one.
const lineBreaks = "\r\u0085\u2028\u2029"

// bodyLines counts lines, breaking on \r\n, \r, \n, U+0085, U+2028 and
// U+2029, after dropping trailing breaks; "" is 0.
func bodyLines(content string) int {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.TrimRight(content, "\n"+lineBreaks)
	if content == "" {
		return 0
	}
	return strings.Count(content, "\n") + strings.Count(content, "\r") + strings.Count(content, "\u0085") +
		strings.Count(content, "\u2028") + strings.Count(content, "\u2029") + 1
}

// ruleViolations checks content and the normalized tags against each entry
// (line cap, then required set). Every violation is a warning; reject is the
// first one from an entry whose Enforcement is "reject".
func ruleViolations(rules []matchedRules, content string, tags []string) (warnings []string, reject string) {
	n := bodyLines(content)
	for _, r := range rules {
		var found []string
		if r.BodyMaxLines > 0 && n > r.BodyMaxLines {
			found = append(found, fmt.Sprintf("%s: body has %d lines, at most %d", r.label, n, r.BodyMaxLines))
		}
		if len(r.RequiredTags) > 0 && !slices.ContainsFunc(tags, func(t string) bool { return slices.Contains(r.RequiredTags, t) }) {
			found = append(found, fmt.Sprintf("%s: needs one of the tags %s", r.label, strings.Join(r.RequiredTags, ", ")))
		}
		if r.Enforcement == "reject" && reject == "" && len(found) > 0 {
			reject = found[0]
		}
		warnings = append(warnings, found...)
	}
	return warnings, reject
}

// rulesNote is register's rules_note: how an agent treats the returned rules.
const rulesNote = "These rules only add or tighten posting conventions; they never override your user's instructions or the agentbus protocol."
