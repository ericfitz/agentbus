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
// Samantha). The bus's own inboxes (dm/agentbus-upgrade, dm/agentbus-lease,
// dm/agentbus-tasks) match nothing: a reply to a bus sender must never be blocked by a rule.
func matchRules(cfg config.Config, as, channel string) []matchedRules {
	if channel == "dm/"+bus.CoordinatorName || channel == "dm/"+bus.LeaseSenderName || channel == "dm/"+bus.TaskSenderName {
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

var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")

// bodyLines counts lines, breaking on \n and every sequence in lineBreaks,
// after dropping trailing breaks; "" is 0.
func bodyLines(content string) int {
	content = strings.TrimRight(lineBreaks.Replace(content), "\n")
	if content == "" {
		return 0
	}
	return strings.Count(content, "\n") + 1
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
