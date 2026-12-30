// Package identitytest makes identities with a gh configuration directory on disk, for tests.
package identitytest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/identity"
)

// LoggedIn is the identity called name, complete, with a login in a directory of its own.
func LoggedIn(t testing.TB, name string) identity.Identity {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "gh-"+name)
	Login(t, dir, name)
	return identity.Identity{Name: name, GHConfigDir: dir, UserName: "Octo " + name, Email: "octo@" + name + ".example", SigningKey: "key-" + name}
}

// Login makes dir a gh configuration directory where user is logged in, its token in none of its files.
func Login(t testing.TB, dir, user string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hosts.yml"), []byte("github.com:\n    user: "+user+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}
