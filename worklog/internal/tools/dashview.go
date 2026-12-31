package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// pulseFile holds, in the state directory, what bosun last told the pulse, which no record says and
// Dashboard.md has only as drawn for Obsidian.
const pulseFile = "pulse.json"

// keptPulse is pulseFile's content.
type keptPulse struct {
	At time.Time `json:"at"`
	PulseInput
}

// model is what bosun told as the view model has it.
func (k keptPulse) model() viewmodel.Pulse {
	p := viewmodel.Pulse{Cap: k.Cap, At: k.At}
	for _, b := range k.Budgets {
		db := viewmodel.Budget{Account: b.Account, Pool: b.Pool, Unknown: b.Unknown, Over: b.Over, Failed: b.Failed, Taken: b.Taken}
		for _, w := range b.Windows {
			db.Windows = append(db.Windows, viewmodel.Use{Name: w.Name, Used: w.Used, Elapsed: w.Elapsed, Reset: w.Reset})
		}
		p.Budgets = append(p.Budgets, db)
	}
	return p
}

// keepPulse writes k for DashboardView; with no state directory it keeps nothing.
func (d Deps) keepPulse(k keptPulse) error {
	if d.StateDir == "" {
		return nil
	}
	b, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return err
	}
	return refresh.WriteFileAtomic(filepath.Join(d.StateDir, pulseFile), pulseFile+".*", append(b, '\n'))
}

// DashboardView is what the dashboard is made from (viewmodel.Of), read now for today: every record,
// the projects switched off, the profile and the view filter chosen, and what bosun last told the pulse. It takes no lock and writes nothing.
// warnings are what could not be read of it, which hides nothing else, a record's being a
// *record.ReadError; an err is no view at all, as
// when there are records and none can be read.
func (d Deps) DashboardView() (in viewmodel.In, warnings []error, err error) {
	vault, err := d.vault()
	if err != nil {
		return in, nil, err
	}
	// The store reads records that are not there, as in an unmounted vault, as none.
	if _, err := os.Stat(filepath.Join(vault, record.Dir)); err != nil {
		return in, nil, err
	}
	in = viewmodel.In{Day: d.today().Format(time.DateOnly), Config: d.Config}
	in.Records, err = d.records().List(nil)
	if err != nil {
		// Unreadable files are joined, one error each; anything else is the directory's.
		joined, ok := err.(interface{ Unwrap() []error })
		if !ok || len(in.Records) == 0 {
			return in, nil, err
		}
		for _, e := range joined.Unwrap() {
			warnings = append(warnings, fmt.Errorf("record not read: %w", e))
		}
	}
	src, err := os.ReadFile(filepath.Join(vault, dashboard.ProjectsFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		warnings = append(warnings, noProjects(&in, err))
	} else {
		warnings = append(warnings, takeProjects(&in, src)...)
	}
	if d.StateDir != "" {
		var kept keptPulse
		b, err := os.ReadFile(filepath.Join(d.StateDir, pulseFile))
		if err == nil {
			err = json.Unmarshal(b, &kept)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			warnings = append(warnings, fmt.Errorf("the budgets could not be read: %w", err))
		}
		in.Pulse = kept.model()
	}
	return in, warnings, nil
}

// takeProjects gives in what src, Projects.md, holds of the developer's choices; warnings are what of it
// could not be read.
func takeProjects(in *viewmodel.In, src []byte) (warnings []error) {
	var err error
	if in.Inactive, err = dashboard.InactiveProjects(src); err != nil {
		return []error{noProjects(in, err)}
	}
	if in.Profile, err = dashboard.ChosenProfile(src); err != nil {
		in.ProfileUnread = true
		warnings = append(warnings, fmt.Errorf("the profile chosen is not read: %w", err))
	}
	if in.View, err = dashboard.ChosenView(src); err != nil {
		in.ViewUnread = true
		warnings = append(warnings, fmt.Errorf("the view chosen is not read: %w", err))
	}
	return warnings
}

// noProjects has in say that nothing of Projects.md could be read, for err.
func noProjects(in *viewmodel.In, err error) error {
	in.ProfileUnread, in.ViewUnread = true, true
	return fmt.Errorf("no project is taken as switched off, and the profile and the view chosen are not read: %w", err)
}

// DashboardSources are the files and directories DashboardView reads: it can only differ when one of
// them, or a file in one, does, or the day.
func (d Deps) DashboardSources() []string {
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)
	out := []string{filepath.Join(vault, record.Dir), filepath.Join(vault, dashboard.ProjectsFile)}
	if d.StateDir != "" {
		out = append(out, filepath.Join(d.StateDir, pulseFile))
	}
	return out
}
