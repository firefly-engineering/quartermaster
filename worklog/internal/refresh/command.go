package refresh

import "github.com/firefly-engineering/quartermaster/worklog/internal/run"

// The commands a refresh runs are the run package's kind.
type (
	Runner    = run.Runner
	ExitError = run.ExitError
)

// Command is run.Command.
var Command = run.Command
