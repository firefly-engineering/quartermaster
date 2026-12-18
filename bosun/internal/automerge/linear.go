package automerge

import (
	"errors"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// LinearRef is the Linear issue a dispatch branch names, `eng-412`, read through the project's
// `linear.team` (`<workspace>/<TEAM>`): the workspace is the team's, never guessed, and the
// branch's prefix has to be the team's key, compared without regard to case (a dispatch
// lowercases the identifier). The error says why the branch maps to no issue.
func LinearRef(branch string, src *config.LinearSource) (tracker.Ref, error) {
	if src == nil {
		return tracker.Ref{}, errors.New("branch " + branch + " names no GitHub issue, and the project has no Linear team")
	}
	ws, team, err := tracker.ParseTeam(src.Team)
	if err != nil {
		return tracker.Ref{}, err
	}
	prefix, _, ok := strings.Cut(branch, "-")
	if !ok || !strings.EqualFold(prefix, team) {
		return tracker.Ref{}, fmt.Errorf("branch %s names no GitHub issue nor one of the project's Linear team %s", branch, src.Team)
	}
	ref, err := tracker.ParseRef(ws+"/"+team+"-"+branch[len(prefix)+1:], "")
	if err != nil {
		return tracker.Ref{}, fmt.Errorf("branch %s names no GitHub issue nor one of the project's Linear team %s", branch, src.Team)
	}
	return ref, nil
}
