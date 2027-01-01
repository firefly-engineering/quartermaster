package exectest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// JJGit returns the jj config that names the git on the test's PATH as jj's git executable. A
// fixture's environment may have no PATH, or one without git, and jj would then start whatever
// the OS provides: on macOS, Apple's shim, which needs tools a sandbox denies.
func JJGit(t *testing.T) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("git not found: run the tests in the dev shell")
	}
	return fmt.Sprintf("[git]\nexecutable-path = %q\n", git)
}

// GitConfig returns the base gitconfig for tests that start real git children: a test user
// identity, main as the default branch, and auto maintenance and auto gc disabled so detached
// background processes do not race with t.TempDir cleanup. Callers that need extra or
// overriding sections can append them to the returned text.
func GitConfig() string {
	return "[user]\n\tname = Test\n\temail = test@example.com\n" +
		"[init]\n\tdefaultBranch = main\n" +
		"[maintenance]\n\tauto = false\n" +
		"[gc]\n\tauto = 0\n" +
		"[receive]\n\tautogc = false\n"
}

// VCSEnv returns a scrubbed environment for tests that start real git or jj children: a temp
// HOME holding minimal test jj and git configs, with GIT_CONFIG_NOSYSTEM=1 so neither tool
// reads the host's /etc/gitconfig (which a playpen sandbox denies). The jj config names the
// test's own git (see JJGit), and the git config (see GitConfig) turns off auto maintenance
// and auto gc so detached background processes do not race with t.TempDir cleanup.
// Its PATH holds the system's tools (see Path); a later one in the environment stands over it.
func VCSEnv(t *testing.T) []string {
	t.Helper()
	home := t.TempDir()
	jjCfg, gitCfg := filepath.Join(home, "jj.toml"), filepath.Join(home, "gitconfig")
	for path, body := range map[string]string{
		jjCfg:  "[user]\nname = \"Test\"\nemail = \"test@example.com\"\n" + JJGit(t),
		gitCfg: GitConfig(),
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
		"PATH=" + Path(),
	}
}
