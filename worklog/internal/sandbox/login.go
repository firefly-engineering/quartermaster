package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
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
	gemini := filepath.Join(agents, LoginProfile(account), agyAgent, ".gemini")
	files = [2]string{
		filepath.Join(gemini, "antigravity-cli", "antigravity-oauth-token-unified"),
		filepath.Join(gemini, "antigravity-unified-session"),
	}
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
