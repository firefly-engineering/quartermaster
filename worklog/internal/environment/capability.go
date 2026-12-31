package environment

import "slices"

// The capabilities a machine may declare and a project may need (ADR 0033), beside the names of the
// configured harnesses (config.Config.Capabilities). This is the one list of them.
const (
	Linux = "linux"
	MacOS = "macos"

	X8664   = "x86_64"
	AArch64 = "aarch64"

	// NeedNix is evaluating and building with nix, where the agent works.
	NeedNix = "nix"

	// The kinds of an environment (ADR 0032): the isolations a machine offers.
	KindPlaypen   = "playpen"   // playpen's sandbox
	KindVM        = "vm"        // a virtual machine for each run
	KindContainer = "container" // a Docker container for each run, whose supervisor is playpen (ADR 0037)
	KindHost      = "host"      // no boundary: the agent runs as the developer
)

// Kinds is every kind of environment.
func Kinds() []string { return []string{KindPlaypen, KindVM, KindContainer, KindHost} }

// Capabilities is every capability but the harnesses.
func Capabilities() []string {
	return append([]string{Linux, MacOS, X8664, AArch64, NeedNix}, Kinds()...)
}

// Lacks is those of needs, in order, that a run does not get on a machine with the capabilities
// machine, in an environment of kind that allows a. It is the one answer to what a project needs,
// from both: the machine has to declare each need, and the environment to let it through. So nix is
// lacked in an environment that does not allow it, and an isolation by any run in another. With kind
// "", which environment is not known yet, and the machine alone is asked.
func Lacks(needs, machine []string, kind string, a Allows) []string {
	return slices.DeleteFunc(slices.Clone(needs), func(need string) bool {
		switch {
		case !slices.Contains(machine, need):
			return false
		case kind == "":
			return true
		case need == NeedNix:
			return a.Nix
		case slices.Contains(Kinds(), need):
			return need == kind
		}
		return true
	})
}
