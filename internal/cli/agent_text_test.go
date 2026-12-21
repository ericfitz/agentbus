package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// normWS collapses whitespace so assertions survive reflowing.
func normWS(s string) string { return strings.Join(strings.Fields(s), " ") }

// skillText is every file of the using-agentbus skill, SKILL.md first.
func skillText() string {
	var b strings.Builder
	for _, f := range skillFiles("") {
		b.Write(f.content)
		b.WriteString("\n")
	}
	return b.String()
}

// TestAgentFacingTextHasNoBannedPhrases guards ADR 0025: no agent-facing text
// models the retired Monitor/watch/-filter advice.
func TestAgentFacingTextHasNoBannedPhrases(t *testing.T) {
	banned := []string{"Monitor", "agentbus watch -filter", "-filter @", "timeout_ms", "under the Monitor"}
	cfg := config.Default()
	cfg.DataDirectory = t.TempDir()
	cwd := t.TempDir()
	me := filepath.Base(cwd)
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Register(me, "", "", false); err != nil {
		t.Fatal(err)
	}
	other, err := b.Register("Other", me, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(other.Sender, bus.SendInput{Channel: "dm/" + me, Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	hookIn, _ := json.Marshal(map[string]any{"cwd": cwd, "agent_type": "general-purpose", "hook_event_name": "SubagentStart"})
	var stop, sub bytes.Buffer
	StopHook(cfg, bytes.NewReader(hookIn), &stop, io.Discard)
	SubagentHook(cfg, bytes.NewReader(hookIn), &sub, io.Discard)
	if stop.Len() == 0 || sub.Len() == 0 {
		t.Fatalf("hooks printed nothing: stop=%q sub=%q", stop.String(), sub.String())
	}
	texts := map[string]string{
		"protocol":      protocol,
		"ConfigPrompt":  ConfigPrompt,
		"skill":         skillText(),
		"stop-hook":     stop.String(),
		"subagent-hook": sub.String(),
	}
	for name, text := range texts {
		for _, bad := range banned {
			if strings.Contains(text, bad) {
				t.Errorf("%s mentions %q", name, bad)
			}
		}
	}
}

// TestAgentTextStatusProtocol pins the status protocol text (ADR 0026): the
// skill's Status section, the park rule, and the SessionStart protocol lines.
func TestAgentTextStatusProtocol(t *testing.T) {
	skill := normWS(string(skillMD))
	for _, want := range []string{
		"## Status", "set_status", "status_history",
		"Set `idle` before `agentbus park`",
		"Subagents do not set a status",
		"agentbus wait -as <your as>", "no live session",
	} {
		if !strings.Contains(skill, want) {
			t.Errorf("SKILL.md lacks %q", want)
		}
	}
	for _, tag := range bus.SettableStatusTags {
		if !strings.Contains(skill, "`"+tag+"`") {
			t.Errorf("SKILL.md lacks tag %q", tag)
		}
	}
	p := normWS(protocol)
	for _, want := range []string{
		"Call set_status (tag, one-line text, optional problem) at the start of each task and when the kind of work changes; set idle when you have nothing in hand.",
		`set idle with set_status first, then run "agentbus park -as <your as>"`,
		"agentbus wait -as <your as>", "no live session",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("protocol lacks %q", want)
		}
	}
	if strings.Index(p, "set idle with set_status") > strings.Index(p, `then run "agentbus park -as <your as>"`) {
		t.Error("protocol: idle must come before agentbus park")
	}
}

// TestNoLiveInitReferences: `agentbus init` only prints the split message, so
// no text an agent or user is shown may tell them to run it.
func TestNoLiveInitReferences(t *testing.T) {
	re := regexp.MustCompile(`agentbus init|init --global`)
	texts := map[string]string{
		"ConfigPrompt": ConfigPrompt,
		"codexPrompt":  codexPrompt,
		"grokRule":     grokRule,
		"skill":        skillText(),
	}
	for name, text := range texts {
		if m := re.FindString(text); m != "" {
			t.Errorf("%s mentions %q", name, m)
		}
	}
}

// TestAgentTextMemoryFeedback pins the memory feedback guidance (ADR 0033).
func TestAgentTextMemoryFeedback(t *testing.T) {
	p := normWS(protocol)
	for _, want := range []string{
		"After relying on a memory, report it with memory_feedback (verdict USED).",
		"flag it INCORRECT only when you do not know the right answer",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("protocol lacks %q", want)
		}
	}
	skill := normWS(string(skillMD))
	for _, want := range []string{
		"## Memory feedback", "memory_feedback", "`USED`", "`INCORRECT`",
		"`edit_memory`", "memory_noise_serves", "memory_incorrect_prune_hours",
	} {
		if !strings.Contains(skill, want) {
			t.Errorf("SKILL.md lacks %q", want)
		}
	}
}

// TestSkillMentionsUpgrade: the skill tells agents how to follow an upgrade.
func TestSkillMentionsUpgrade(t *testing.T) {
	for _, want := range []string{"agentbus-upgrade", "upgrade_in_progress", "restart_required", "exits 5", "`maintenance` `upgrade`"} {
		if !strings.Contains(skillText(), want) {
			t.Errorf("skill lacks %q", want)
		}
	}
}

// TestSkillReferencesExist: every references/ file SKILL.md names ships with
// the skill, and every shipped reference file is named (#105).
func TestSkillReferencesExist(t *testing.T) {
	named := regexp.MustCompile("`(references/[a-z-]+\\.md)`").FindAllStringSubmatch(string(skillMD), -1)
	shipped := map[string]bool{}
	for _, f := range skillFiles("") {
		if rel, ok := strings.CutPrefix(f.path, "skills/using-agentbus/"); ok && rel != "SKILL.md" {
			shipped[rel] = true
		}
	}
	seen := map[string]bool{}
	for _, m := range named {
		seen[m[1]] = true
		if !shipped[m[1]] {
			t.Errorf("SKILL.md names %s, which does not ship", m[1])
		}
	}
	for rel := range shipped {
		if !seen[rel] {
			t.Errorf("%s ships but SKILL.md never names it", rel)
		}
	}
}

// TestAgentTextClosedCodexWake pins the agent-facing sentences on waking a
// closed Codex thread (ADR 0039).
func TestAgentTextClosedCodexWake(t *testing.T) {
	if want := "An offline agent receives nothing until it comes back online; a closed Codex thread can be reopened by a direct message when the machine sets codex_wake_unloaded."; !strings.Contains(normWS(protocol), want) {
		t.Errorf("protocol lacks %q", want)
	}
	want := "With `codex_wake_unloaded` set on the machine, a direct message can also start a turn in your thread after it was closed; the same limits apply."
	if !strings.Contains(normWS(skillText()), want) {
		t.Errorf("skill lacks %q", want)
	}
}

// TestDefaultTagsMatchVocabularyFile ties config.DefaultTags to the skill's
// vocabulary: every backticked tag from the Activity line up to the
// Repository line, continuation lines included.
func TestDefaultTagsMatchVocabularyFile(t *testing.T) {
	body := string(mustReadSkill("skills/using-agentbus/references/tag-vocabulary.md"))
	i := strings.Index(body, "- Activity")
	j := strings.Index(body, "- Repository")
	if i < 0 || j < i {
		t.Fatal("vocabulary file lost its Activity or Repository line")
	}
	want := map[string]bool{}
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(body[i:j], -1) {
		want[m[1]] = true
	}
	got := map[string]bool{}
	for _, d := range config.DefaultTags() {
		got[d] = true
	}
	if len(want) != 35 || !maps.Equal(want, got) {
		t.Fatalf("vocabulary file has %d tags, DefaultTags %d; they must match:\nfile: %v\ndefault: %v", len(want), len(got), want, got)
	}
}

// TestPostingRulesText pins #106's posting rules and that the old guidance is gone.
func TestPostingRulesText(t *testing.T) {
	skill := normWS(skillText())
	for _, want := range []string{
		"## Posting rules", "### Project rules and channel settings",
		"`<object>: <outcome or ask>`", "`rules_file`", "`ignored_rules`", "`warnings`", "`required_tags`",
		"A lock is a lease, never a chat thread", "never relax the secrets rule",
	} {
		if !strings.Contains(skill, want) {
			t.Errorf("skill missing %q", want)
		}
	}
	for _, bad := range []string{
		"Post once per state change", "win where they differ",
		"Starting a task that touches shared surfaces", "Started/finished on trivial tasks",
		"as well as `general/<repo>`",
	} {
		if strings.Contains(normWS(protocol), bad) || strings.Contains(skill, bad) {
			t.Errorf("old guidance %q still present", bad)
		}
	}
}
