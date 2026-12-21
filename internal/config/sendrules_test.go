package config

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSendRulesLoad(t *testing.T) {
	t.Setenv("AGENTBUS_DATA_DIR", "")
	c, _, err := Load(write(t, t.TempDir(), `{"channels":{"general/agentmesh":{"tags":["request"],"required_tags":["request","verdict"],"body_max_lines":15},
		"general":{"body_max_lines":20,"enforcement":"reject"}},"agents":{"agentmesh-codex":{"tags":["team-x"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Channels["general/agentmesh"].BodyMaxLines != 15 || c.Channels["general"].Enforcement != "reject" ||
		!slices.Equal(c.Agents["agentmesh-codex"].Tags, []string{"team-x"}) {
		t.Fatalf("rules wrong: %+v %+v", c.Channels, c.Agents)
	}
	c, _, err = Load(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil || c.Channels != nil || c.Agents != nil {
		t.Fatalf("missing file: %v %+v %+v", err, c.Channels, c.Agents)
	}
}

func TestSendRulesRejected(t *testing.T) { // a subagent key would load and silently never match
	t.Setenv("AGENTBUS_DATA_DIR", "")
	_, _, err := Load(write(t, t.TempDir(), `{"agents":{"Sam/impl":{"body_max_lines":5}}}`))
	if err == nil || !strings.Contains(err.Error(), `"Sam/impl"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestSendRulesWrongShape(t *testing.T) { // the repo file's list form pasted into the config
	t.Setenv("AGENTBUS_DATA_DIR", "")
	path := write(t, t.TempDir(), `{"channels":["general"]}`)
	_, _, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "must be an object") {
		t.Fatalf("err = %v", err)
	}
}
