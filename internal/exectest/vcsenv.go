package exectest

import (
	"os"
	"path/filepath"
	"testing"
)

// VCSEnv returns a scrubbed environment for tests that start real git or jj children: a temp
// HOME holding minimal test jj and git configs, with GIT_CONFIG_NOSYSTEM=1 so neither tool
// reads the host's /etc/gitconfig (which a playpen sandbox denies).
func VCSEnv(t *testing.T) []string {
	t.Helper()
	home := t.TempDir()
	jjCfg, gitCfg := filepath.Join(home, "jj.toml"), filepath.Join(home, "gitconfig")
	for path, body := range map[string]string{
		jjCfg:  "[user]\nname = \"Test\"\nemail = \"test@example.com\"\n",
		gitCfg: "[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return []string{
		"HOME=" + home,
		"JJ_CONFIG=" + jjCfg,
		"GIT_CONFIG_GLOBAL=" + gitCfg,
		"GIT_CONFIG_NOSYSTEM=1",
	}
}
