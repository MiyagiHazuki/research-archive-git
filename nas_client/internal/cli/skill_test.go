package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSkillBeforeSetup(t *testing.T) {
	isolate(t)
	broken := filepath.Join(t.TempDir(), "invalid.toml")
	if err := os.WriteFile(broken, []byte("[unfinished"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		path string
	}{
		{[]string{"skill"}, "SKILL.md"},
		{[]string{"skill", "server"}, "references/server.md"},
		{[]string{"skill", "client"}, "references/client.md"},
	} {
		want, err := os.ReadFile(filepath.Join("..", "..", "skills", "research-archive-git", tc.path))
		if err != nil {
			t.Fatal(err)
		}
		out, stderr := invoke(t, 0, tc.args...)
		if out != string(want) || stderr != "" {
			t.Errorf("%s: offline Markdown differs from the published file", tc.path)
		}
		args := append([]string{"--config", broken, "--json"}, tc.args...)
		out, stderr = invoke(t, 0, args...)
		var reply struct {
			OK   bool              `json:"ok"`
			Data map[string]string `json:"data"`
		}
		if json.Unmarshal([]byte(out), &reply) != nil || !reply.OK || stderr != "" ||
			reply.Data["path"] != tc.path || reply.Data["markdown"] != string(want) {
			t.Errorf("%s: expected a usable document even with broken settings", tc.path)
		}
	}
}
