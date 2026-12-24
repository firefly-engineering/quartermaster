// Package claim holds the texts that cross the worklog's CLI between its records and bosun: the
// start of a stalled record's summary ([StalledPrefix]), and the reason a dispatch is refused. The worklog's record package wraps it in an error, and bosun,
// which cannot import the worklog's internals, finds it in the CLI's error text, to tell a
// dispatch of a record that someone else claimed from a failure (ADR 0021).
package claim

// Refused is what a refused dispatch says: its record is IN_PROGRESS, DONE or DROPPED.
const Refused = "it is claimed or finished already"

// StalledPrefix starts the WAITING summary of a record whose agent stopped without moving it.
const StalledPrefix = "stalled:"
