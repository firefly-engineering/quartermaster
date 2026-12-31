package vocab

import "strings"

// The choices of what bosun works on that name no profile of the worklog's config.
const (
	ProfileNone = "none" // every project ranks alike
	ProfileOff  = "off"  // bosun starts nothing new
)

// InProfile reports whether repo is one of projects, a profile's list: owner/repo, or <owner>/* for
// every repo of the owner. GitHub's names have no case.
func InProfile(projects []string, repo string) bool {
	owner, _, _ := strings.Cut(repo, "/")
	for _, in := range projects {
		if strings.EqualFold(in, repo) || strings.EqualFold(in, owner+"/*") {
			return true
		}
	}
	return false
}
