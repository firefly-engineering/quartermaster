package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/worklog/internal/trust"
)

// agyAgent is playpen's agent kind for antigravity, which moves HOME to the profile's agent
// state directory, <agents>/<profile>/agy (playpen ADR 0031).
const agyAgent = "agy"

// LoginProfile is the playpen profile an antigravity account signs in under, and keeps its login
// in: qm-login-<account>. No dispatch runs under it.
func LoginProfile(account string) string { return "qm-login-" + account }

// Login is the kept login of account: the two files agy writes under its moved HOME, the token
// first, under agents, playpen's directory of agent state directories. ok is false unless both
// are there. Neither file is read.
func Login(agents, account string) (files [2]string, ok bool) {
	files = loginFiles(geminiDir(agents, LoginProfile(account)))
	for _, f := range files {
		if fi, err := os.Stat(f); err != nil || !fi.Mode().IsRegular() {
			return files, false
		}
	}
	return files, true
}

// LoginRun prepares `<program> login --no-browser`, or with status `login --status`, for account
// inside playpen, under LoginProfile: its policy grants one empty directory of Dir, and the
// program and toolchain read-only; no credential route, no area, and no HOME, which playpen's agy
// kind sets. It returns the command line, playpen first, and the directory to start it in.
func (p Playpen) LoginRun(account, program string, toolchain []string, status bool) (argv []string, dir string, err error) {
	switch {
	case p.Exe == "":
		return nil, "", errors.New("playpen not found: install it, or set playpen.command")
	case p.Dir == "" || p.Agents == "":
		return nil, "", errors.New("no state directory for the sandbox's policy: set HOME or XDG_STATE_HOME")
	case !filepath.IsLocal(account) || strings.ContainsAny(account, `/\`):
		return nil, "", fmt.Errorf("account %q cannot name a directory", account)
	}
	exe, err := lookPath(program, p.Env)
	if err != nil {
		return nil, "", err
	}
	run := filepath.Join(p.Dir, "login", account)
	dir = filepath.Join(run, "work")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", err
	}
	profile := LoginProfile(account)
	doc, err := loginPolicy(profile, dir, append([]string{exe}, toolchain...))
	if err != nil {
		return nil, "", err
	}
	file := filepath.Join(run, "policy.yaml")
	if err := writeFile(file, doc, 0o444); err != nil {
		return nil, "", err
	}
	verb := "--no-browser"
	if status {
		verb = "--status"
	}
	return []string{p.Exe, "run", "--policy", file, "--profile", profile, "--agent", agyAgent, "--", exe, "login", verb}, dir, nil
}

// loginPolicy is the policy of a login under profile name: root dir, read-write, and the paths
// of toolchain read-only.
func loginPolicy(name, dir string, toolchain []string) ([]byte, error) {
	tc := make([]root, len(toolchain))
	for i, t := range toolchain {
		tc[i] = root{Path: t}
	}
	doc := document{
		Version:    1,
		Workspaces: map[string]workspace{name: {Roots: []root{{Path: dir, Mode: "readwrite"}}}},
		Profiles: map[string]profile{name: {
			Workspaces: []string{name},
			Toolchain:  tc,
			Env:        env{Set: map[string]any{"PATH": hostPath}},
		}},
	}
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return b.Bytes(), enc.Close()
}

// geminiDir is agy's .gemini under profile's moved HOME, under agents.
func geminiDir(agents, profile string) string {
	return filepath.Join(agents, profile, agyAgent, ".gemini")
}

// loginFiles are the two files of agy's login under gemini, its .gemini: the token first.
func loginFiles(gemini string) [2]string {
	return [2]string{
		filepath.Join(gemini, "antigravity-cli", "antigravity-oauth-token-unified"),
		filepath.Join(gemini, "antigravity-unified-session"),
	}
}

// settingsFile is agy's settings file under gemini, which holds its trusted folders.
func settingsFile(gemini string) string {
	return filepath.Join(gemini, "antigravity-cli", "settings.json")
}

// seedAgy readies gemini, the .gemini of a run's agy profile, for an unattended start: the kept
// login's files copied in, onboarding marked done, work's real path trusted, and the developer's
// GEMINI.md and skills copied through their symlinks. playpen writes .gemini/AGENTS.md itself.
// The login is copied by bytes, and an error names paths only: the token never leaves the files.
func (p Playpen) seedAgy(gemini string, login [2]string, work string) error {
	cli := filepath.Join(gemini, "antigravity-cli")
	if err := os.MkdirAll(filepath.Join(cli, "cache"), 0o700); err != nil {
		return err
	}
	for i, dst := range loginFiles(gemini) {
		b, err := os.ReadFile(login[i])
		if err != nil {
			return err
		}
		if err := writeFile(dst, b, 0o600); err != nil {
			return err
		}
	}
	if err := setTrue(filepath.Join(cli, "cache", "onboarding.json"), 0o600, "consumerOnboardingComplete", "onboardingComplete"); err != nil {
		return err
	}
	// agy matches the folder it starts in by its real path, symlinks resolved.
	real, err := filepath.EvalSymlinks(work)
	if err != nil {
		return err
	}
	if err := trust.Add(settingsFile(gemini), real); err != nil {
		return err
	}
	if p.Home == "" {
		return nil
	}
	if err := refresh(filepath.Join(p.Home, ".gemini", "GEMINI.md"), filepath.Join(gemini, "GEMINI.md")); err != nil {
		return err
	}
	return refresh(filepath.Join(p.Home, ".gemini", "skills"), filepath.Join(gemini, "skills"))
}

// Untrust drops a finished run of repo, whose checkout ws is called name, from the trusted
// folders of repo's agy profiles under agents: ws from the worker's, its reviewer's directory
// under dir from the reviewer's. A profile that has no settings file is left alone. Call it
// before Remove: a path is matched by its real path, resolved through its parent once it is gone.
func Untrust(agents, dir, repo, name, ws string) error {
	return errors.Join(
		trust.Remove(settingsFile(geminiDir(agents, AgyProfile(Profile(repo)))), realPath(ws)),
		trust.Remove(settingsFile(geminiDir(agents, AgyProfile(ReviewProfile(repo)))), realPath(ReviewDir(dir, repo, name))),
	)
}

// realPath is path with its symlinks resolved, through its parent when path is gone, else path.
func realPath(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	if r, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(r, filepath.Base(path))
	}
	return path
}
