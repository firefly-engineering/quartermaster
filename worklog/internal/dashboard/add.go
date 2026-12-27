package dashboard

import (
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// embedOf is the page's embed of the view name.
func embedOf(name string) string { return fmt.Sprintf("![[%s#%s]]", BaseFile, name) }

// Section is a view's heading and embed, as the page and a day's note write them.
func Section(name string) string { return fmt.Sprintf("## %s\n\n%s\n", name, embedOf(name)) }

// AddToPage is the page cur with the *Waiting on you* section under the pulse block, or, in a
// page with no pulse, before the *Next* heading. A page that embeds the view, or has neither
// place, is returned as it is, and no other line changes.
func AddToPage(cur []byte) []byte {
	s := string(cur)
	if strings.Contains(s, embedOf(viewmodel.SectionWaiting)) {
		return cur
	}
	if i := strings.Index(s, PulseEnd); i >= 0 {
		if j := strings.IndexByte(s[i:], '\n'); j >= 0 {
			at := i + j + 1
			return []byte(s[:at] + "\n" + Section(viewmodel.SectionWaiting) + s[at:])
		}
		return []byte(s + "\n\n" + Section(viewmodel.SectionWaiting))
	}
	if i := strings.Index(s, "\n## "+viewmodel.SectionNext+"\n"); i >= 0 {
		return []byte(s[:i+1] + Section(viewmodel.SectionWaiting) + "\n" + s[i+1:])
	}
	return cur
}
