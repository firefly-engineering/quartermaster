package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/firefly-engineering/quartermaster/internal/identity"
)

// IdentityOf is the GitHub identity the work of repo, an owner/repo, is done under: the one its project
// names, or its owner when it says nothing, else the developer's default, the zero one. For `<owner>/*` it is the owner's.
func (c Config) IdentityOf(repo string) identity.Identity {
	return c.Identity[c.Projects.Project(repo).IdentityName()]
}

// IdentityName is the name of p's identity, "" for the developer's default.
func (p Project) IdentityName() string {
	if p.Identity == nil {
		return ""
	}
	return *p.Identity
}

// CheckIdentities says of each project and owner that names an identity why gh has no login of it, and that its
// signing key is a file that is not there. It reads the host's files, which Load does not: a login that is gone
// fails its own projects alone.
func (c Config) CheckIdentities() (errs []error) {
	_ = eachProject(c.Projects, func(key string, pr Project) error {
		if name := pr.IdentityName(); name != "" {
			for _, err := range []error{c.Identity[name].LoggedIn(), keyIsThere(c.Identity[name])} {
				if err != nil {
					errs = append(errs, fmt.Errorf("projects.%s: %w", strconv.Quote(key), err))
				}
			}
		}
		return nil
	})
	return errs
}

// keyIsThere says why i's signing key cannot be read, when it is an absolute path. Any other form, a key itself or the
// id of one, is for the signing backend to know.
func keyIsThere(i identity.Identity) error {
	if !filepath.IsAbs(i.SigningKey) {
		return nil
	}
	if _, err := os.Stat(i.SigningKey); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("identity %s: its signing_key %s does not exist", i.Name, i.SigningKey)
	} else if err != nil {
		return fmt.Errorf("identity %s: its signing_key: %w", i.Name, err)
	}
	return nil
}

// validateIdentities checks that each [identity.<name>] says all that its commits carry, as what it left
// out would be the default identity's, and that each one a project names is there.
func validateIdentities(cfg Config) error {
	for _, name := range slices.Sorted(maps.Keys(cfg.Identity)) {
		i := cfg.Identity[name]
		if !validHarnessName(name) {
			return fmt.Errorf("identity.%s: want a name of letters, digits, - and _", strconv.Quote(name))
		}
		for _, f := range []struct{ key, value string }{
			{"gh_config_dir", i.GHConfigDir}, {"name", i.UserName}, {"email", i.Email}, {"signing_key", i.SigningKey},
		} {
			if strings.TrimSpace(f.value) == "" {
				return fmt.Errorf("identity.%s.%s is not set", name, f.key)
			}
			if strings.ContainsFunc(f.value, unicode.IsControl) {
				return fmt.Errorf("identity.%s.%s holds a control character", name, f.key)
			}
		}
		if i.GitHubMinter != nil && noProgram(i.GitHubMinter) {
			return fmt.Errorf("identity.%s.github_minter: the first word is the program, not empty", name)
		}
	}
	return eachProject(cfg.Projects, func(key string, pr Project) error {
		name := pr.IdentityName()
		if _, ok := cfg.Identity[name]; name != "" && !ok {
			return fmt.Errorf("projects.%s.identity %q: no [identity.%s]", strconv.Quote(key), name, name)
		}
		return nil
	})
}

// expandIdentities expands `~` in the paths of each identity, which its signing key may be, and gives each
// its name.
func expandIdentities(cfg *Config, home string) error {
	for name, i := range cfg.Identity {
		dir, err := expand(i.GHConfigDir, home)
		if err != nil {
			return fmt.Errorf("identity.%s.gh_config_dir: %w", name, err)
		}
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("identity.%s.gh_config_dir %q is not an absolute path", name, dir)
		}
		if strings.HasPrefix(i.SigningKey, "~/") {
			if i.SigningKey, err = expand(i.SigningKey, home); err != nil {
				return fmt.Errorf("identity.%s.signing_key: %w", name, err)
			}
		}
		i.Name, i.GHConfigDir = name, dir
		cfg.Identity[name] = i
	}
	return nil
}
