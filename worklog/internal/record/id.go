package record

import (
	"errors"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// maxID bounds an id, a file name in the vault.
const maxID = 100

// ErrBadID is wrapped by the errors for a string that is not a valid id.
var ErrBadID = errors.New("not a valid record id")

// SlugID validates s as the id of a record with no ref: lowercase letters, digits and single
// `-`, starting and ending with a letter or digit, at most 100 long. It does not normalise.
func SlugID(s string) (string, error) {
	if err := CheckID(s); err != nil {
		return "", err
	}
	return s, nil
}

// Slug is s as an id of a record with no ref: lowercased, each run of characters outside letters
// and digits one `-`, the ends trimmed and at most 100 long (SlugID's rules), so `bosun-x--2`
// is `bosun-x-2`. It is "" when s holds no letter or digit.
func Slug(s string) string {
	s = vocab.Dashed(s)
	if len(s) > maxID {
		s = strings.TrimRight(s[:maxID], "-")
	}
	return s
}

// CheckID reports whether id is a valid id, of any origin.
func CheckID(id string) error {
	ok := id != "" && len(id) <= maxID && id[0] != '-' && id[len(id)-1] != '-' && !strings.Contains(id, "--") &&
		!strings.ContainsFunc(id, func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
		})
	if !ok {
		return fmt.Errorf("%w: %q, want lowercase letters, digits and single -, at most %d", ErrBadID, id, maxID)
	}
	return nil
}
