// Package claim holds the one text that crosses the worklog's CLI between its dispatch and bosun:
// the reason a dispatch is refused. The worklog's record package wraps it in an error, and bosun,
// which cannot import the worklog's internals, finds it in the CLI's error text, to tell a
// dispatch of a record that someone else claimed from a failure (ADR 0021).
package claim

// Refused is what a refused dispatch says: its record is IN_PROGRESS, DONE or DROPPED.
const Refused = "it is claimed or finished already"
