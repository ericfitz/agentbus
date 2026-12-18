package cli

import (
	"encoding/json"
	"os"
	"testing"
)

// agyPayload reads a recorded SessionStart payload from testdata/agy. The home
// directory, workspace, ids and lastUserInput are redacted; everything from
// .gemini onward in both paths is as recorded.
//   - session-start-cli.json: agy 1.5.30, run as `agy -p` in a scratch
//     workspace with a workspace .agents/hooks.json whose SessionStart handler
//     copied stdin to a file.
//   - session-start-desktop.json: Antigravity Desktop (Homebrew cask
//     antigravity), first of two conversations in one window, captured
//     2026-12-17 by a SessionStart handler in ~/.gemini/config/hooks.json.
//     A conversation in Antigravity IDE 1.107.0 with the repository open,
//     recorded the same evening, is identical after redaction: the IDE's agent
//     ran in the Desktop app's language server and wrote under
//     .gemini/antigravity, not .gemini/antigravity-ide.
//   - session-start-ide-no-folder.json: the same IDE, in a window with no
//     folder open: cwd is the conversation's scratch directory and
//     workspacePaths is empty.
func agyPayload(t *testing.T, name string) HookInput {
	t.Helper()
	data, err := os.ReadFile("testdata/agy/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var hi HookInput
	if err := json.Unmarshal(data, &hi); err != nil {
		t.Fatal(err)
	}
	return hi
}

func TestAgyProduct(t *testing.T) {
	cases := []struct{ path, want string }{
		{"/Users/u/.gemini/antigravity-cli/brain/x/transcript.jsonl", "cli"},
		{"/w/.gemini/antigravity/transcript.jsonl", "desktop"},
		{"/w/.gemini/antigravity-ide/artifacts", "ide"},
		{`C:\Users\u\.gemini\antigravity\artifacts`, "desktop"},
		{"/Users/u/Projects/antigravity/.gemini/antigravity-cli/t.jsonl", "cli"},
		{"/Users/u/.gemini/antigravity-cli/scratch/ws/.gemini/antigravity/t.jsonl", "desktop"},
		{"/Users/u/antigravity/t.jsonl", ""},
		{"/Users/u/.gemini/antigravity-cli-old/t.jsonl", ""},
		{"/Users/u/.gemini/Antigravity/t.jsonl", ""},
		{"/Users/u/.gemini", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := agyProduct(tc.path); got != tc.want {
			t.Errorf("agyProduct(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
	recorded := []struct {
		file, product string
		multi         bool
	}{
		{"session-start-cli.json", "cli", false},
		{"session-start-desktop.json", "desktop", true},
		{"session-start-ide-no-folder.json", "desktop", true},
	}
	for _, rc := range recorded {
		hi := agyPayload(t, rc.file)
		for _, p := range []string{string(hi.TranscriptPath), string(hi.ArtifactDirectoryPath)} {
			if got := agyProduct(p); got != rc.product {
				t.Errorf("%s: path %q = %q, want %s", rc.file, p, got, rc.product)
			}
		}
		if got := agyMultiConversation(hi); got != rc.multi {
			t.Errorf("%s: agyMultiConversation = %v, want %v", rc.file, got, rc.multi)
		}
	}
}

// The scan walks from the last .gemini backward: a last .gemini followed by an
// unrecognized name is skipped, and an earlier .gemini pair that classifies
// decides the product.
func TestAgyProductEarlierPairWinsWhenLastGeminiIsUnrecognized(t *testing.T) {
	for p, want := range map[string]string{
		"/u/.gemini/antigravity/scratch/.gemini/other/t.jsonl":       "desktop",
		"/u/.gemini/antigravity-ide/w/.gemini/antigravity-cli-old/t": "ide",
		"/u/.gemini/other/w/.gemini/other/t.jsonl":                   "",
	} {
		if got := agyProduct(p); got != want {
			t.Errorf("agyProduct(%q) = %q, want %q", p, got, want)
		}
	}
}

func TestAgyMultiConversation(t *testing.T) {
	const (
		cli     = "/u/.gemini/antigravity-cli/t"
		desktop = "/u/.gemini/antigravity/t"
		ide     = "/u/.gemini/antigravity-ide/t"
	)
	cases := []struct {
		name         string
		transcript   string
		artifactPath string
		want         bool
	}{
		{"cli, cli", cli, cli, false},
		{"desktop, none", desktop, "", true},
		{"none, ide", "", ide, true},
		{"cli, desktop", cli, desktop, true},
		{"none, none", "", "", false},
	}
	for _, tc := range cases {
		hi := HookInput{TranscriptPath: pathField(tc.transcript), ArtifactDirectoryPath: pathField(tc.artifactPath)}
		if got := agyMultiConversation(hi); got != tc.want {
			t.Errorf("%s: agyMultiConversation = %v, want %v", tc.name, got, tc.want)
		}
	}
}
