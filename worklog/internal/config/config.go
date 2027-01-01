// Package config loads the worklog's configuration (docs/spec.md §3): built-in defaults,
// then the user's worklog.toml, then the --config / --vault flags, later sources winning.
// [Config.Flags] and its Command are the one place the command lines the worklog itself runs or
// opens in a tab get their `--config` and `--vault`.
//
// It defines a project's `stages`, [Config.StagesFor], [Stages.OwingReview] (the review a run keeps when
// its project drops the stage), and a review stage's cap of `rounds` (ADR 0029); harnesses,
// `[[model]]` (weakest first, each with its channels) and `[tier_minimum]` (ADR 0024); that a
// sandboxed harness's account needs a `model_minter` and a `github_minter` of either kind
// (ADR 0025); the `[sandbox_devshell]` library, its `always` entries, and a project's
// `sandbox_devshell` key ([Config.DevshellRefs]); and `[decisions]`, whose backend tables need
// every key, with a threshold per decision, unset for one not asked (ADR 0030).
//
// machine.go holds the `[machine.<name>]` tables, a project's [Config.Pool] and
// [Config.Isolations], and the closed list of [Config.Capabilities] (ADR 0033).
//
// environment.go holds the `[environment.<name>]` tables, the `vm` kind's keys and those it is
// Missing, and the environment a project or its owner names, else the default one (ADR 0032): [Place], where a run
// works (its record's environment else its project's, chosen between here alone) and what follows
// from it (Boxed, whether it is sandboxed; CanBox; CanReview, what a reviewer can run on; Claim,
// what its record keeps), [Config.Boxable] (what playpen can run), [Config.ReviewEnvironment] (the one
// rule of which environment reviews another's runs: itself when a playpen, else the default
// playpen), [Config.PlaypenCommand] (a playpen environment's executable here; [Config.PlaypenOn] on any machine), and the warning for the
// deprecated `sandbox`.
//
// identity.go holds the `[identity.<name>]` tables, the GitHub identities, and [Config.IdentityOf], the one
// a project's work is done under.
//
// surface.go holds `[dashboard] surfaces`: Shows and CheckSurface, asked by whatever writes for
// Obsidian or the terminal (ADR 0031).
//
// profile.go holds the `[profile.<name>]` tables, what bosun may be told to work on first.
//
// watch.go holds [FileWatch] (content digest of a config file, following symlinks) and
// [ProgramWatch] (detecting when the executable at its invocation path has been replaced).
//
// The package reads neither the environment nor the cwd: main resolves the default path and
// the home directory and passes them in Options.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"net/mail"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/firefly-engineering/quartermaster/internal/decision"
	"github.com/firefly-engineering/quartermaster/internal/glob"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/projects"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/skills"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Config is the resolved configuration. Every path in it has had `~` expanded.
type Config struct {
	Vault    Vault    `toml:"vault"`
	Dispatch Dispatch `toml:"dispatch"`
	// Dashboard says which surfaces show the dashboard (ADR 0031); see Shows.
	Dashboard Dashboard          `toml:"dashboard"`
	Harness   map[string]Harness `toml:"harness"` // keyed by the harness's name
	// Models are the models a harness serves, weakest first: the order is each one's rank
	// (ADR 0024). TierMinimum maps a tier, or default, to the weakest model that may run it.
	Models      []Model            `toml:"model"`
	TierMinimum map[string]string  `toml:"tier_minimum"`
	Account     map[string]Account `toml:"account"` // keyed by account name (ADR 0024)
	Quota       Quota              `toml:"quota"`   // how the accounts' quotas are paced
	Projects    Projects           `toml:"-"`       // decodeFile reads the projects table key by key: see Projects
	Linear      map[string]Linear  `toml:"linear"`  // keyed by the Linear workspace's URL key
	Jira        map[string]Jira    `toml:"jira"`    // keyed by the Jira Cloud site's name (ADR 0034)
	Rituals     []Ritual           `toml:"rituals"` // in file order; none by default (ADR 0019)
	Review      Review             `toml:"review"`  // how `worklog review` runs the review of a PR (spec §9.1)
	Playpen     Playpen            `toml:"playpen"` // the sandbox a harness with sandbox = "playpen" runs in (ADR 0025)
	Publish     Publish            `toml:"publish"` // the publisher's gates for every project (spec §9.2); a project's own add to them
	Refresh     Refresh            `toml:"refresh"` // `refresh` settings (spec §3, §9.2)
	Bosun       Bosun              `toml:"bosun"`   // the bosun a verb run by hand wakes; none by default
	// Stages is what every project's stages share (ADR 0029); which stages run is a project's
	// `stages` table.
	Stages StageSettings `toml:"stages"`
	// Decisions is the model decisions are put to, and its cap (ADR 0030, spec §9.4); off by default.
	Decisions Decisions `toml:"decisions"`
	// File is the file it was loaded from, which need not exist when it is the default one.
	File       string     `toml:"-"`
	fileDigest fileDigest // digest of the bytes Load read from File, for Watch
	// Flags are the --config and --vault overrides Load was given, resolved to absolute paths.
	Flags Flags `toml:"-"`
	// Warnings are one line each, naming a deprecated key the file sets and the key to use.
	Warnings []string `toml:"-"`
	// SandboxDevshell is the developer's library of devshells, keyed by name, that a sandboxed
	// run of a project with no flake of its own picks from (spec §3). None by default.
	SandboxDevshell map[string]Devshell `toml:"sandbox_devshell"`
	// Environment is the places a project's runs may work in (ADR 0032), keyed by name. None by
	// default.
	Environment map[string]Environment `toml:"environment"`
	// Prepare is how what those runs start from is prepared and removed with nobody asking (ADR 0036).
	Prepare Prepare `toml:"prepare"`
	// Machine is the machines runs may go to (ADR 0033), keyed by name. None by default: every run
	// then works on this one.
	Machine map[string]Machine `toml:"machine"`
	// Profile is the sets of projects the developer may have bosun work on first, or the dashboard
	// show alone, keyed by name. None by default.
	Profile map[string]Profile `toml:"profile"`
	// Identity is the GitHub identities a project's work may be done under besides the developer's
	// default one, keyed by name (identity.go). None by default.
	Identity map[string]identity.Identity `toml:"identity"`
}

// Decisions is the [decisions] table (ADR 0030, spec §9.4): which backend answers a decision.
// There is no default backend, model, price, cap or threshold.
type Decisions struct {
	// Backend is decision.GeminiName or decision.ClaudeName, whose table is then required; "" is
	// off.
	Backend string           `toml:"backend"`
	Timeout Duration         `toml:"timeout"` // of one decision; decision.DefaultTimeout when unset
	Gemini  *GeminiDecisions `toml:"gemini"`
	Claude  *ClaudeDecisions `toml:"claude"`
	// The decisions about a run, each by its threshold: the least probability, above 0 and at most
	// 1, that an answer needs. Nil does not ask it (spec §9.2).
	WorthReworking *float64 `toml:"worth_reworking"`
	NothingNew     *float64 `toml:"nothing_new"`
}

// GeminiDecisions is the [decisions.gemini] table: a Gemini Decision model, billed by the token.
// Every key is required.
type GeminiDecisions struct {
	Model string `toml:"model"`
	// APIKeyCommand is the argv of a command that prints the API key. main hands it on, and it
	// runs once per call; the key is never written in config.
	APIKeyCommand       []string `toml:"api_key_command"`
	USDPerMillionTokens float64  `toml:"usd_per_million_tokens"` // the model's price for input tokens
	MaxUSDPerMonth      float64  `toml:"max_usd_per_month"`      // the cap
}

// ClaudeDecisions is the [decisions.claude] table: a one-shot of a Claude model on the
// subscription. Every key is required.
type ClaudeDecisions struct {
	Command        []string `toml:"command"` // the claude command, an argv; the one-shot's flags follow
	Model          string   `toml:"model"`
	MaxCallsPerDay int      `toml:"max_calls_per_day"` // the cap
}

// Devshell is a [sandbox_devshell.<name>] entry: a devshell by flake reference, and the files
// at the root of a project's trunk that pick it (spec §3). No markers matches every project
// that no entry with markers matches. Always adds it to every worker's run, behind the picked ones.
type Devshell struct {
	Flake   string   `toml:"flake"`   // any flake reference; its fragment names the devshell, none is default
	Markers []string `toml:"markers"` // file names at the root of the project's trunk
	Always  bool     `toml:"always"`  // every sandboxed run but a reviewer's gets it, behind the devshells it was picked
}

// IsDevshellName reports whether s, an item of a project's sandbox_devshell, names a library
// entry (lowercase letters, digits and -) rather than being a flake reference.
func IsDevshellName(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
	})
}

// DevshellRefs is repo's sandbox_devshell as flake references, each name replaced by its
// library entry's flake, in the key's order; nil when the project has no key.
func (c Config) DevshellRefs(repo string) []string {
	key := c.Projects.Project(repo).SandboxDevshell
	if key == nil {
		return nil
	}
	refs := make([]string, len(key))
	for i, item := range key {
		refs[i] = item
		if IsDevshellName(item) {
			refs[i] = c.SandboxDevshell[item].Flake
		}
	}
	return refs
}

// PublishDenyFloor is the deny list every project's publisher holds, which config extends and
// cannot remove: a workflow runs with the repository's secrets.
var PublishDenyFloor = []string{".github/workflows/**"}

// Publish is the publisher's gates (spec §9.2): `[publish]` for every project, and a project's
// own `publish` table, which adds its deny globs and overrides its limits.
type Publish struct {
	Deny     []string `toml:"deny"`      // path globs (package glob) no published change may touch
	MaxFiles int      `toml:"max_files"` // the most files a run's changes may touch; 0 is no limit
	MaxLines int      `toml:"max_lines"` // the most lines they may add and remove; 0 is no limit
	// ConflictRounds is how many times a run whose first publish would conflict with trunk goes back
	// to its worker to be rebased; past them it is published on its fork point, conflicted. 0 sends
	// none back. `[publish]`'s is DefaultConflictRounds unless set, and a project's nil is `[publish]`'s.
	ConflictRounds *int `toml:"conflict_rounds"`
	// Format is a project's formatter, an argv run in a scratch checkout of each change before
	// it is signed; `{trunk}` in a word is a scratch checkout of the project's trunk, so what
	// runs is configured from there, never from the change. Project only; nil runs none.
	Format []string `toml:"format"`
	// Coauthors are the addresses a published commit's `Co-authored-by:` trailer may name; the
	// publisher drops any other (spec §9.2). A project's are added to `[publish]`'s; none by default.
	Coauthors []string `toml:"coauthors"`
	// Mentions are the GitHub logins a published commit's message may mention, `me` the
	// developer's own (tracker.Me); the publisher removes any other `@name` (spec §9.2). A
	// project's are added to `[publish]`'s; `["me"]` by default.
	Mentions []string `toml:"mentions"`
	// Review is the deprecated form of a project's `stages.review`, which StagesFor reads it as.
	Review bool `toml:"review"`
	// FollowupLabel marks the issues filed from a worker's follow-ups (spec §9.2),
	// tracker.LabelFromAgent when "". `[publish]` only.
	FollowupLabel string `toml:"followup_label"`
}

// DefaultConflictRounds is the built-in `[publish] conflict_rounds`.
const DefaultConflictRounds = 2

// MaxConflictRounds is the cap of p, a project's gates as PublishFor gives them.
func (p Publish) MaxConflictRounds() int {
	if p.ConflictRounds == nil {
		return 0
	}
	return *p.ConflictRounds
}

// Stages is a project's `stages` table: which stages of a run happen beside implementing and
// publishing, which every run has (ADR 0029). A stage runs when its table is there.
type Stages struct {
	// Rework has a second agent implement the ticket again from the first implementation and
	// its lessons, once (spec §9.2). Nil is no rework.
	Rework *ReworkStage `toml:"rework"`
	// Review has a reviewer agent read the changes and write recommendations before they are
	// published (spec §9.2). Nil is no review.
	Review *ReviewStage `toml:"review"`
}

// ReworkStage is a project's `stages.rework` table.
type ReworkStage struct {
	// Tier is the second implementer's, the record's own when "".
	Tier string `toml:"tier"`
}

// ReviewStage is a project's `stages.review` table.
type ReviewStage struct {
	// Tier is the reviewer's, ReviewTier when "". A model that may run it needs a channel on a
	// harness a reviewer can be on (Place.CanReview).
	Tier string `toml:"tier"`
	// Docs are the project's design documents the reviewer is given, as trunk has them: files or
	// directories, relative to the repository's root. DefaultReviewDocs when nil; those that do
	// not exist are left out.
	Docs []string `toml:"docs"`
	// Rounds is how many reviews a run gets, at least 1: the last is never followed by a
	// response. DefaultReviewRounds when nil.
	Rounds *int `toml:"rounds"`
}

// DefaultReviewRounds is a review stage's cap of rounds unless `stages.review.rounds` says
// otherwise.
const DefaultReviewRounds = 2

// MaxRounds is the stage's cap of review rounds.
func (r ReviewStage) MaxRounds() int {
	if r.Rounds == nil {
		return DefaultReviewRounds
	}
	return *r.Rounds
}

// ReviewTier is the tier a reviewer runs at unless `stages.review.tier` says otherwise.
const ReviewTier = "quality-review"

// DefaultReviewDocs is the design documents a reviewer is given unless `stages.review.docs`
// says otherwise.
var DefaultReviewDocs = []string{"DESIGN.md", "AGENTS.md", "GLOSSARY.md", "docs/adr"}

// StageSettings is the [stages] table, every project's.
type StageSettings struct {
	// OptOutLabel is the label that keeps an issue's run to implementing and publishing,
	// DefaultOptOutLabel unless set; "" is none.
	OptOutLabel string `toml:"opt_out_label"`
}

// DefaultOptOutLabel is the built-in `[stages] opt_out_label`.
const DefaultOptOutLabel = "no-stages"

// StagesFor is the stages of repo's runs: its `stages` table, and a review stage for the
// deprecated `publish.review`. A review stage comes with its tier and documents filled in.
func (c Config) StagesFor(repo string) Stages {
	p := c.Projects.Project(repo)
	var out Stages
	if p.Stages != nil {
		out = *p.Stages
	}
	if out.Review, _ = reviewOf(p); out.Review != nil {
		out.Review = out.Review.filled()
	}
	return out
}

// OwingReview is s with a review stage: its own, else the built-in one, for a run claimed with a stage
// its project has no more.
func (s Stages) OwingReview() Stages {
	if s.Review == nil {
		s.Review = ReviewStage{}.filled()
	}
	return s
}

// filled is r with its tier and documents filled in.
func (r ReviewStage) filled() *ReviewStage {
	r.Tier = cmp.Or(r.Tier, ReviewTier)
	if r.Docs == nil {
		r.Docs = DefaultReviewDocs
	}
	return &r
}

// PublishFor is the gates of repo's publisher: the floor, `[publish] deny` and the project's
// deny globs; the project's limits where set, else `[publish]`'s; the project's formatter; and
// `[publish]`'s co-authors and mentions with the project's.
func (c Config) PublishFor(repo string) Publish {
	out := Publish{MaxFiles: c.Publish.MaxFiles, MaxLines: c.Publish.MaxLines, Coauthors: slices.Clone(c.Publish.Coauthors),
		Mentions: slices.Clone(c.Publish.Mentions), FollowupLabel: c.Publish.FollowupLabel, ConflictRounds: c.Publish.ConflictRounds}
	out.Deny = append(slices.Clone(PublishDenyFloor), c.Publish.Deny...)
	if p := c.Projects.Project(repo).Publish; p != nil {
		out.Deny = append(out.Deny, p.Deny...)
		out.Coauthors = append(out.Coauthors, p.Coauthors...)
		out.Mentions = append(out.Mentions, p.Mentions...)
		if p.MaxFiles > 0 {
			out.MaxFiles = p.MaxFiles
		}
		if p.MaxLines > 0 {
			out.MaxLines = p.MaxLines
		}
		if p.ConflictRounds != nil {
			out.ConflictRounds = p.ConflictRounds
		}
		out.Format = p.Format
	}
	return out
}

// SandboxPlaypen is the one value of a harness's sandbox (ADR 0025).
const SandboxPlaypen = KindPlaypen

// Playpen is the [playpen] table: how a sandboxed fresh dispatch reaches playpen (ADR 0025).
type Playpen struct {
	// Command is the playpen executable, a path or a name looked up on PATH; "playpen" by default.
	Command string `toml:"command"`
}

// Account is an [account.<name>] table (ADR 0024): properties of a login a harness draws on.
type Account struct {
	// Reserved means the account is used only by projects whose perimeter (`accounts`) names it.
	Reserved bool `toml:"reserved"`
	// UsageCommand is an optional argv, for a claude account only, that prints status-line JSON
	// (rate_limits) on stdout so quota readings need no live session (ADR 0020, ADR 0025). Never
	// a shell line; its first word is looked up on PATH.
	UsageCommand []string `toml:"usage_command"`
	// TokenCommand, in place of UsageCommand, is an optional argv, for a claude account only,
	// that prints the subscription's OAuth token, with which the usage endpoint is read
	// (quota.TokenRunner). Never a shell line; its first word is looked up on PATH.
	TokenCommand []string `toml:"token_command"`
	// ModelMinter and GitHubMinter are argvs playpen runs outside the sandbox (ADR 0025): the
	// first prints the account's model-API token (claude's, or agy's Google access token, which
	// playpen delivers as the session phantom), the second a read-only GitHub token, each as
	// playpen's minter contract has it. A sandboxed harness's account needs both, of either kind.
	ModelMinter  []string `toml:"model_minter"`
	GitHubMinter []string `toml:"github_minter"`
}

// Quota is the [quota] table, as bosun's: how a send paces each account's agent quota (ADR 0020).
type Quota struct {
	// PaceMargin is the fraction of a window's allowance a quota may be ahead of the pro-rated
	// line and still be available: 0.05 lets it spend 5% of the window more than has elapsed. 0,
	// the default, is the line itself. Set it as bosun's, so both judge a quota alike.
	PaceMargin float64 `toml:"pace_margin"`
	// Grace is the fraction of a window's allowance a quota may spend and still be available,
	// however little of the window has elapsed. quota.DefaultGrace by default. Set it as bosun's.
	Grace float64 `toml:"grace"`
}

// Model is a model at an effort, by a name the developer chooses (ADR 0024), and the channels
// that run it.
type Model struct {
	Name     string    `toml:"name"`     // a harness-name-like slug, unique
	Channels []Channel `toml:"channels"` // in preference order: a tie in slack goes to the first
}

// Channel is one way to run a model: a harness, the arguments that select the model on it, which
// follow the harness's own, and for antigravity the pool of the quota it draws on.
type Channel struct {
	Harness string   `toml:"harness"` // a key of [harness]
	Args    []string `toml:"args"`
	// Pool narrows an antigravity account to one of its pools, an `agy usage` group's name such
	// as "Gemini Models"; empty counts every pool. Only an antigravity harness has pools.
	Pool string `toml:"pool"`
}

// Review configures `worklog review`. There is no default command: a developer's reviewer is a
// personal choice, so a worklog.toml names it.
type Review struct {
	// Command is the argv of tuicr, never a shell line: its first word is looked up on PATH,
	// and the rest are arguments put before tuicr's own (`pr <url>`, `review comments ...`).
	// Empty until set, which `worklog review` reports.
	Command []string `toml:"command"`
}

// DefaultKeptTabAfter is how long a finished record's tab may stay open for a working or
// blocked agent before refresh reports it (spec §9.2).
const DefaultKeptTabAfter = 15 * time.Minute

// DefaultBlockedAfter is how long a sandboxed, unattended record's pane must stay blocked before
// refresh marks it blocked and attention lists it in in_session (spec §6, §9.2).
const DefaultBlockedAfter = 2 * time.Minute

// DefaultHeldAfter is how long a publish may stay held for the signing agent before it is the
// developer's to resolve (spec §9.2): longer than a screen is locked for a short break.
const DefaultHeldAfter = 30 * time.Minute

// Refresh configures `refresh` (spec §3, §9.2).
type Refresh struct {
	// KeptTabAfter is how long a DONE or DROPPED record's tab may stay open because its agent is
	// working or blocked before refresh names it in its result. DefaultKeptTabAfter when unset.
	KeptTabAfter Duration `toml:"kept_tab_after"`
	// BlockedAfter is how long a sandboxed, unattended record's pane must report blocked before
	// it counts as waiting on the developer. DefaultBlockedAfter when unset.
	BlockedAfter Duration `toml:"blocked_after"`
	// HeldAfter is how long a run's publish must be held for the signing agent before it counts as
	// waiting on the developer. DefaultHeldAfter when unset.
	HeldAfter Duration `toml:"held_after"`
}

// Bosun is what the worklog knows of the bosun that runs beside it (docs/bosun.md, "Pace").
type Bosun struct {
	// Wake is the file a verb the developer runs by hand writes, so bosun ticks at once: the
	// `wake` file of bosun's state directory. Empty wakes none.
	Wake string `toml:"wake"`
}

// Vault locates the worklog vault.
type Vault struct {
	Repo string `toml:"repo"` // jj repo holding the vault
	Dir  string `toml:"dir"`  // Obsidian vault, relative to Repo
	Name string `toml:"name"` // Obsidian vault name, for obsidian:// URIs
}

// Role is what an unattended agent is started to do: one of a run's agent stages (ADR 0029), or
// triage (ADR 0027). Its names are the stage names of the shared vocabulary, plus triage; it
// picks the tab label prefix (spec §3, §9.1, §9.2).
type Role string

// The roles an unattended agent takes.
const (
	RoleImplement Role = Role(vocab.StageImplement)
	RoleRework    Role = Role(vocab.StageRework)
	RoleReview    Role = Role(vocab.StageReview)
	RoleRespond   Role = Role(vocab.StageRespond)
	RoleTriage    Role = Role(vocab.KindTriage)
)

var roles = []Role{RoleImplement, RoleRework, RoleReview, RoleRespond, RoleTriage}

// Roles lists every unattended agent role, in stage order followed by triage.
func Roles() []Role { return slices.Clone(roles) }

// Valid reports whether r is one of Roles.
func (r Role) Valid() bool { return slices.Contains(roles, r) }

// DefaultUnattendedLabelPrefix is the built-in prefix on the label of a tab an unattended
// implementer spawns (spec §3, §9.1, §9.2); setting unattended_label_prefix = "" turns it off.
const DefaultUnattendedLabelPrefix = "🤖"

// DefaultUnattendedLabelPrefixes returns the built-in tab label prefix for each unattended
// agent role (spec §3, §9.1, §9.2): implement, rework, review, respond and triage. It is the one
// table of defaults; Defaults puts implement's in Dispatch.UnattendedLabelPrefix and the
// others in Dispatch.UnattendedLabelPrefixes, so each is held once.
func DefaultUnattendedLabelPrefixes() map[Role]string {
	return map[Role]string{
		RoleImplement: DefaultUnattendedLabelPrefix,
		RoleRework:    "♻️",
		RoleReview:    "🔍",
		RoleRespond:   "💬",
		RoleTriage:    "🏷️",
	}
}

// defaultRolePrefixes is DefaultUnattendedLabelPrefixes without implement's, which
// Dispatch.UnattendedLabelPrefix holds.
func defaultRolePrefixes() map[Role]string {
	m := DefaultUnattendedLabelPrefixes()
	delete(m, RoleImplement)
	return m
}

// Dispatch configures task dispatch.
type Dispatch struct {
	WorkspaceRoot string `toml:"workspace_root"` // <root>/<owner>/<repo>/issue-<n>, or <item-id> for a batch
	// UnattendedLabelPrefix, when non-empty, leads the label of a tab an unattended implementer
	// spawns, followed by a space (spec §3, §9.1, §9.2). DefaultUnattendedLabelPrefix when
	// absent; "" turns it off. UnattendedLabelPrefixes[RoleImplement] wins when set.
	UnattendedLabelPrefix string `toml:"unattended_label_prefix"`
	// UnattendedLabelPrefixes maps an unattended agent role (Roles) to the prefix that leads
	// its tab's label, followed by a space (spec §3, §9.1, §9.2); "" turns that role's off.
	// Defaults fills every role but implement, which is in the map only when the file sets it.
	UnattendedLabelPrefixes map[Role]string `toml:"unattended_label_prefixes"`
	// NeedsLabelPrefix starts an issue's label that adds a need to its project's, by the capability
	// after it (ADR 0033): DefaultNeedsLabelPrefix unless set; "" reads none.
	NeedsLabelPrefix string `toml:"needs_label_prefix"`
	// FetchTrunk has a fresh dispatch, and `worklog environment prepare`, first fetch the default branch of the
	// project's main checkout from origin, and a new checkout start at trunk, whether that failed or not (ADR
	// 0035); off, trunk is as last fetched, and an unsandboxed checkout starts where the main one stands.
	FetchTrunk bool `toml:"fetch_trunk"`
}

// Prefix returns the unattended tab label prefix for role (spec §3, §9.1, §9.2).
// UnattendedLabelPrefixes wins for any role present in it (including ""); otherwise
// UnattendedLabelPrefix applies for RoleImplement.
func (d Dispatch) Prefix(role Role) string {
	if p, ok := d.UnattendedLabelPrefixes[role]; ok {
		return p
	}
	if role == RoleImplement {
		return d.UnattendedLabelPrefix
	}
	return ""
}

// Linear is one Linear workspace: the command that prints its personal API key, as an argv
// (ADR 0013). main runs it at most once, when a Linear call first needs the key; the key is
// never written in config.
type Linear struct {
	APIKeyCommand []string `toml:"api_key_command"`
}

// Jira is one Jira Cloud site (ADR 0034): the account's email, and the command that prints its API
// token, as an argv. main runs it at most once, when a Jira call first needs the token; the token is
// never written in config.
type Jira struct {
	Email           string   `toml:"email"`
	APITokenCommand []string `toml:"api_token_command"`
	// TrustedAuthors are the accounts whose comments are the developer's word besides Email's own, so
	// that one of them may hold a ticket's agent brief: `jira:<accountId>`. bosun judges whose a ticket
	// and an answer are by them too, and reads them through `worklog note projects`.
	TrustedAuthors []string `toml:"trusted_authors"`
}

// Trusted is the account ids of TrustedAuthors.
func (j Jira) Trusted() []string {
	ids := make([]string, len(j.TrustedAuthors))
	for i, a := range j.TrustedAuthors {
		ids[i] = strings.TrimPrefix(a, tracker.JiraAuthor)
	}
	return ids
}

// DefaultRitualTimeout is how long a ritual's check may run when it names no timeout.
const DefaultRitualTimeout = 30 * time.Second

// Ritual is something only the developer can renew, and agents stall when it lapses: a login, a
// credential (ADR 0019). Its check is an argv main runs directly, stdout discarded: exit 0 is
// fine, a non-zero exit, a timeout or a failed start is due.
type Ritual struct {
	Name    string       `toml:"name"`    // an item-id-safe slug, unique: its item is ritual-<name>
	Scope   string       `toml:"scope"`   // global, harness:<name> or project:<owner/repo>
	Check   []string     `toml:"check"`   // argv, never a shell line
	Action  RitualAction `toml:"action"`  // what the developer does when it is due
	Timeout Duration     `toml:"timeout"` // DefaultRitualTimeout when unset
}

// The kinds of a ritual's scope, the word before its `:`, except Global, which has none.
const (
	ScopeGlobal  = "global"
	ScopeHarness = "harness"
	ScopeProject = "project"
)

// ScopeParts splits the ritual's scope into its kind, one of the Scope constants, and its
// target: a harness's name or a project's owner/repo, "" for global.
func (r Ritual) ScopeParts() (kind, target string) {
	kind, target, _ = strings.Cut(r.Scope, ":")
	return kind, target
}

// RitualAction is what the developer does for a due ritual: an argv, which a rex tab can run,
// or a sentence for a step only a browser can take.
type RitualAction struct {
	Argv []string // the command, or nil
	Text string   // the sentence, or "" for an argv
}

// UnmarshalTOML reads an array of strings as Argv and a string as Text.
func (a *RitualAction) UnmarshalTOML(v any) error {
	switch v := v.(type) {
	case string:
		a.Text = v
	case []any:
		for _, x := range v {
			w, ok := x.(string)
			if !ok {
				return fmt.Errorf("want an array of strings or a string, not an element of type %T", x)
			}
			a.Argv = append(a.Argv, w)
		}
	default:
		return fmt.Errorf("want an array of strings or a string, not %T", v)
	}
	return nil
}

// Duration is a time.Duration written in a file as a string, as "30s".
type Duration time.Duration

// UnmarshalText parses a duration as time.ParseDuration does.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	if v <= 0 {
		return fmt.Errorf("duration %q must be positive", b)
	}
	*d = Duration(v)
	return nil
}

// Harness is an agent program and how rex starts it: its kind, the process name rex reports
// for it, the command that starts it, and its arguments (ADR 0011). Several harnesses may
// share a kind, told apart by their names and arguments (ADR 0020).
type Harness struct {
	Kind    string   `toml:"kind"`
	Command string   `toml:"command"` // the one word typed to start it; empty means Kind
	Args    []string `toml:"args"`    // the arguments every model of the harness shares; a channel's follow
	// SandboxCommand is the program of a sandboxed launch (a worker's or a reviewer's), one word
	// as Command is; empty means Program. Only with Sandbox or a playpen, vm or container environment. It and
	// SandboxToolchain are of this machine: Config.Sandboxed has those of a launch on any.
	SandboxCommand string `toml:"sandbox_command"`
	// Account is the login the harness draws on, which bosun paces the quota of (ADR 0020);
	// empty means Kind, so every harness of a kind shares one quota. Harnesses of one account
	// share a kind.
	Account string `toml:"account"`
	// TrustFile is the settings file an antigravity harness keeps its trusted folders in: a fresh
	// dispatch adds its checkout there, so agy does not ask about it (package trust). Empty leaves
	// agy to ask.
	TrustFile string `toml:"trust_file"`
	// Sandbox is the deprecated form of a playpen environment: "playpen" runs inside playpen every
	// fresh dispatch on the harness whose project has no environment, named or by default (ADR 0025, ADR 0032); empty
	// runs it unconfined. Whether a run is sandboxed is Config.Boxed's to say, never this key's. Only kinds
	// claude and antigravity may set it. Session agents are never wrapped.
	Sandbox string `toml:"sandbox"`
	// SandboxToolchain is absolute paths every policy generated for the harness grants read-only
	// as toolchain roots, beside its program: for a launcher, as Homebrew's agy, whose real binary
	// lives elsewhere. Only with Sandbox or a playpen, vm or container environment.
	SandboxToolchain []string `toml:"sandbox_toolchain"`
	// SandboxArgs is arguments added only to a sandboxed launch of the harness (a worker's or a
	// reviewer's), after Args and before the channel's Args (spec §3, §9.2). Only with Sandbox or a playpen, vm or container environment.
	SandboxArgs []string `toml:"sandbox_args"`
}

// TrustFiles is every harness's TrustFile, sorted, each once.
func (c Config) TrustFiles() []string {
	var files []string
	for _, h := range c.Harness {
		if h.TrustFile != "" {
			files = append(files, h.TrustFile)
		}
	}
	slices.Sort(files)
	return slices.Compact(files)
}

// AccountName is the account h draws on: Account, or Kind when it names none.
func (h Harness) AccountName() string {
	if h.Account != "" {
		return h.Account
	}
	return h.Kind
}

// Program is the word typed to start h's agent: Command, or Kind when Command is empty. Neither
// matches an agent: Kind is the process rex reports, and the harness's name, which send gives
// the agent's, says which harness it is (send.HarnessOf).
func (h Harness) Program() string {
	if h.Command != "" {
		return h.Command
	}
	return h.Kind
}

// SandboxProgram is the program a sandboxed launch of h on this machine runs (Config.Sandboxed): SandboxCommand, or Program when
// SandboxCommand is empty.
func (h Harness) SandboxProgram() string {
	if h.SandboxCommand != "" {
		return h.SandboxCommand
	}
	return h.Program()
}

// SandboxName is the name a sandboxed launch of h off this machine, on another one or in a vm's guest, looks
// its program up by: the last element of SandboxProgram, whose path is this machine's.
func (h Harness) SandboxName() string { return path.Base(h.SandboxProgram()) }

// Prompt is text as h's harness runs it. The note writes a route's command as `/<name>`,
// which claude runs as a skill; omp runs a skill only as `/skill:<name>`, so for kind omp a
// leading `/<name>` becomes that. Text led by a path or an already-qualified command is kept.
func (h Harness) Prompt(text string) string {
	rest, ok := strings.CutPrefix(text, "/")
	if h.Kind != quota.KindOmp || !ok {
		return text
	}
	name := rest
	if end := strings.IndexFunc(rest, unicode.IsSpace); end >= 0 {
		name = rest[:end]
	}
	if name == "" || strings.ContainsAny(name, "/:") {
		return text
	}
	return "/skill:" + rest
}

// UnattendedPrompt is Prompt for a send nobody chose. A pasted prompt is not relied on to run a
// command: claude reads one of several lines as pasted text, and cannot then load a skill that
// only a user may invoke. A leading `/<name>` becomes a sentence naming the skill and saying to
// read its file. Kind antigravity, where the fault is not shown, is left as Prompt has it.
func (h Harness) UnattendedPrompt(text string) string {
	rest, ok := strings.CutPrefix(text, "/")
	name, args := rest, ""
	if end := strings.IndexFunc(rest, unicode.IsSpace); end >= 0 {
		name, args = rest[:end], strings.TrimSpace(rest[end:])
	}
	if h.Kind == quota.KindAntigravity || !ok || name == "" || strings.Contains(name, "/") {
		return h.Prompt(text)
	}
	s := "Follow the `" + name + "` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written."
	if args != "" {
		s += " What it is given follows.\n\n" + args
	}
	return s
}

// DefaultTier is the [tier_minimum] key every tier it does not list, and every item with no
// tier, uses.
const DefaultTier = "default"

// DefaultModel is the name of the one model the built-in configuration has.
const DefaultModel = "default"

// MinimumFor is the name of the weakest model that may run tier, "" for an item with none: its
// [tier_minimum] entry, else the default one. It is "" when TierMinimum names none, as in a
// Config not built by Load.
func (c Config) MinimumFor(tier string) string {
	if m, ok := c.TierMinimum[tier]; ok {
		return m
	}
	return c.TierMinimum[DefaultTier]
}

// Model is the model called name.
func (c Config) Model(name string) (Model, bool) {
	i := slices.IndexFunc(c.Models, func(m Model) bool { return m.Name == name })
	if i < 0 {
		return Model{}, false
	}
	return c.Models[i], true
}

// AgentSuffix is the suffix of the name of an agent started for harness and model, as `<repo>-<suffix>`:
// both, so an agent is reused only for the pair it started with (ADR 0024).
func AgentSuffix(harness, model string) string { return harness + "-" + model }

// Argv is the arguments an agent of channel ch starts with: its harness's own, then the
// channel's.
func (ch Channel) Argv(h Harness) []string {
	return append(slices.Clone(h.Args), ch.Args...)
}

// SandboxArgv is the arguments a sandboxed agent of channel ch starts with: its harness's own,
// then its harness's sandbox_args, then the channel's.
func (ch Channel) SandboxArgv(h Harness) []string {
	if len(h.SandboxArgs) == 0 {
		return ch.Argv(h)
	}
	out := make([]string, 0, len(h.Args)+len(h.SandboxArgs)+len(ch.Args))
	out = append(out, h.Args...)
	out = append(out, h.SandboxArgs...)
	return append(out, ch.Args...)
}

// Account is the account and pool channel ch draws on, with the kind of its harness, which is
// what reads its usage (quota.Meter). h is the channel's harness.
func (ch Channel) Account(h Harness) quota.Account {
	return quota.Account{Name: h.AccountName(), Kind: h.Kind, Pool: ch.Pool}
}

// Quota is the quota channel ch draws on. h is the channel's harness.
func (ch Channel) Quota(h Harness) quota.Quota {
	return quota.Quota{Account: h.AccountName(), Pool: ch.Pool}
}

// Projects locates every GitHub repo's checkout by convention, at <Root>/<owner>/<repo>; an
// entry in Wildcards (`<owner>/*`) applies to every repo of that owner, and an entry in Repos
// overrides it key by key. In TOML they all live in the projects table: `root` and `environment` are
// strings, every other key an owner/repo or `<owner>/*` table, and no owner/repo is named as either.
type Projects struct {
	Root string // projects.root
	// Environment is projects.environment, the default environments: the [environment.<name>]s of every
	// project that neither names one nor has an owner that does, one no table covers included. Nil is none.
	Environment EnvironmentNames
	Repos       map[string]Project // projects."owner/repo", keyed by owner/repo (ADR 0007)
	Wildcards   map[string]Project // projects."<owner>/*", keyed by owner (ADR 0024)
	// PrivateOff is the projects whose private tracker main turned off at startup, by owner/repo,
	// each with why: its remote is not one of the checkout's (ADR 0017). Not a file key.
	PrivateOff map[string]string
}

// Project is one GitHub repo's checkout, session, trackers and perimeter. In an override, an
// empty or nil field keeps the owner wildcard's value or the convention.
type Project struct {
	Path      string `toml:"path"`      // checkout
	Workspace string `toml:"workspace"` // workspace label of the project's session
	// Private is the project's private tracker (ADR 0017): its beadwork branch's remote. Nil
	// when the project has none. Load checks the name; main checks the URL (private.Verify).
	Private *private.Config `toml:"private"`
	// Linear is the project's shared tracker when it is a Linear team (ADR 0013), declared once
	// here: bosun reads it through `worklog note projects`. refresh lists the team's issues awaiting triage (ADR 0018), not the
	// repo's. Nil when the project's issues are its repo's.
	Linear *LinearTeam `toml:"linear"`
	// Jira is the project's shared tracker when it is a Jira project (ADR 0034), which is no other
	// project's: declared here once, as Linear is. An owner's `<owner>/*` table has none. Nil when it
	// is not Jira's.
	Jira *JiraProject `toml:"jira"`
	// Accounts is the project's perimeter (ADR 0024): the account names its work may use. Nil
	// inherits the owner's `<owner>/*` table, else every non-reserved account. An explicit empty
	// slice (`accounts = []`) overrides the owner table to admit no account.
	Accounts []string `toml:"accounts"`
	// Publish is the project's publisher gates (spec §9.2), added to `[publish]`'s. Nil has
	// none of its own.
	Publish *Publish `toml:"publish"`
	// Stages is which stages the project's runs go through (ADR 0029). Nil inherits the owner's
	// `<owner>/*` table's, else has none but implementing and publishing.
	Stages *Stages `toml:"stages"`
	// SandboxCheckout is how a sandboxed run's checkout is made (ADR 0025): CheckoutClone, the
	// default when "", or CheckoutWorkspace. It has no effect on an unsandboxed run.
	SandboxCheckout string `toml:"sandbox_checkout"`
	// SandboxDevshell is the devshells a run in a playpen gets, in order, ahead of the project's own
	// flake (spec §3): each the name of a [sandbox_devshell] entry, or a flake reference. Nil has
	// none.
	SandboxDevshell []string `toml:"sandbox_devshell"`
	// Devenv says the project's own flake makes its devshell with devenv, which must be evaluated
	// impurely: a vm's guest and a container then do. Nil inherits the owner's, else is false (IsDevenv).
	Devenv *bool `toml:"devenv"`
	// Environment names the [environment.<name>] the project's runs work in (ADR 0032), one of each kind at
	// most. Nil inherits the owner's `<owner>/*` table's, else the default ones (Projects.Environment), else
	// leaves it to each harness's sandbox. A level replaces the one it overrides whole.
	Environment EnvironmentNames `toml:"environment"`
	// Needs is what a run of the project needs of its machine and its environment, each one of
	// Config.Capabilities. Nil inherits the owner's; an explicit empty list needs nothing.
	Needs []string `toml:"needs"`
	// Pool is the machines its runs may go to (ADR 0033), each a [machine.<name>]. Nil inherits the
	// owner's; an explicit empty list is this machine alone, as is none (Config.Pool).
	Pool []string `toml:"pool"`
	// Isolation is the kinds of environment the project accepts, in order of preference. Nil inherits
	// the owner's, unless the project names an environment of its own, else is the kinds of Environment
	// (Config.Isolations).
	Isolation []string `toml:"isolation"`
	// Identity names the [identity.<name>] the project's work is done under on GitHub. Absent, it inherits the
	// owner's, else is the developer's default, which "" is too, whatever the owner's (Config.IdentityOf).
	Identity *string `toml:"identity"`
}

// IsDevenv is p's devenv, false when unset.
func (p Project) IsDevenv() bool { return p.Devenv != nil && *p.Devenv }

// The values of a project's sandbox_checkout (ADR 0025).
const (
	CheckoutClone     = "clone"     // a local clone of the main checkout, hardlinked; the default
	CheckoutWorkspace = "workspace" // a jj workspace of the main checkout, sharing its store
)

// Checkout is p's sandbox_checkout, CheckoutClone when unset.
func (p Project) Checkout() string { return cmp.Or(p.SandboxCheckout, CheckoutClone) }

// CheckCheckout refuses CheckoutWorkspace for a project whose checkout at path is not jj's: the
// mode is a jj workspace. key names the project in the error. A path with nothing there yet is
// not refused here.
func CheckCheckout(key, mode, path string) error {
	if mode != CheckoutWorkspace {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	if fi, err := os.Stat(filepath.Join(path, ".jj")); err == nil && fi.IsDir() {
		return nil
	}
	return fmt.Errorf("projects.%s.sandbox_checkout %q: %s is a git checkout, and the mode is a jj workspace: use %q",
		strconv.Quote(key), CheckoutWorkspace, path, CheckoutClone)
}

// LinearTeam names the Linear team a project's issues live in.
type LinearTeam struct {
	Team string `toml:"team"` // <workspace>/<TEAM>, such as acme/ENG
	// Project narrows the team to the Linear project of this name, when set. Only bosun uses
	// it, to pick the issues of that project: it reads the mapping through `worklog note
	// projects`. refresh lists the whole team.
	Project *string `toml:"project"`
}

// JiraProject names the Jira project a project's tickets live in, and the status a ticket moves to
// at each point of its work. A point with no status moves nothing.
type JiraProject struct {
	Project    string `toml:"project"`     // <site>/<KEY>, such as acme/ENG
	InProgress string `toml:"in_progress"` // when work on it starts
	InReview   string `toml:"in_review"`   // when its pull request is open
	Done       string `toml:"done"`        // when its pull request has merged
}

// JiraRepo is the owner/repo whose Jira project ref's ticket is in, "" when no project names it.
func (p Projects) JiraRepo(ref tracker.Ref) string {
	for repo, pr := range p.Repos {
		if ref.Jira() && pr.Jira != nil && pr.Jira.Project == ref.Site+"/"+ref.Team {
			return repo
		}
	}
	return ""
}

// CheckRepo refuses to have a Jira ref in repo's records unless repo's project tracks its Jira
// project: a ticket's text goes into its own project's work alone (ADR 0034). Any other ref passes.
func (p Projects) CheckRepo(ref tracker.Ref, repo string) error {
	if !ref.Jira() {
		return nil
	}
	switch own := p.JiraRepo(ref); {
	case own == "":
		return fmt.Errorf("%s: no project tracks the Jira project %s/%s: set projects.\"<owner>/<repo>\".jira = { project = %q }",
			ref, ref.Site, ref.Team, ref.Site+"/"+ref.Team)
	case !strings.EqualFold(own, repo):
		return fmt.Errorf("%s is a ticket of the project %s, not of %q", ref, own, repo)
	}
	return nil
}

// lookupFold returns m[key] when present, else the first entry whose key matches key
// case-insensitively (in sorted key order, so lookups are deterministic).
func lookupFold[V any](m map[string]V, key string) (V, bool) {
	if v, ok := m[key]; ok {
		return v, true
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if strings.EqualFold(k, key) {
			return m[k], true
		}
	}
	var zero V
	return zero, false
}

// owner returns the `<owner>/*` wildcard entry for repo, matching the owner exact first and then
// case-insensitively (as GitHub owner names match).
func (p Projects) owner(repo string) (Project, bool) {
	owner, _, ok := strings.Cut(repo, "/")
	if !ok || len(p.Wildcards) == 0 {
		return Project{}, false
	}
	return lookupFold(p.Wildcards, owner)
}

// AnyRepo stands for every repo that no projects table covers. It is no key of the table, and Project
// resolves it as it does such a repo.
const AnyRepo = "*/*"

// HasPrivate reports whether the config gives repo a private tracker (ADR 0017), one main turned
// off (PrivateOff) included: its text may still be in the project's records and reports.
func (p Projects) HasPrivate(repo string) bool {
	_, off := lookupFold(p.PrivateOff, repo)
	return off || p.Project(repo).Private != nil
}

// Project resolves repo, an owner/repo: starting from its owner's `<owner>/*` table when one
// exists, its own entry in Repos overrides each field key by key (both matched exact first, then
// case-insensitively). With neither naming an environment, it is the default one, which leaves the
// isolation of either in force. Its checkout is its entry's path, else <Root>/<owner>/<repo> ("" when
// Root is unset); its workspace label is its entry's, or "" for the caller to find in rex's live
// state (spec §9.2). A project whose private tracker main turned off (PrivateOff) has Private
// cleared.
func (p Projects) Project(repo string) Project {
	pr, _ := p.owner(repo)
	if r, ok := lookupFold(p.Repos, repo); ok {
		if r.Path != "" {
			pr.Path = r.Path
		}
		if r.Workspace != "" {
			pr.Workspace = r.Workspace
		}
		if r.Private != nil {
			pr.Private = r.Private
		}
		if r.Linear != nil {
			pr.Linear = r.Linear
		}
		if r.Jira != nil {
			pr.Jira, pr.Linear = r.Jira, nil // a project has one shared tracker
		}
		if r.Accounts != nil {
			pr.Accounts = r.Accounts
		}
		if r.SandboxCheckout != "" {
			pr.SandboxCheckout = r.SandboxCheckout
		}
		if r.Publish != nil {
			pr.Publish = r.Publish
		}
		if r.Stages != nil {
			pr.Stages = r.Stages
		}
		if r.SandboxDevshell != nil {
			pr.SandboxDevshell = r.SandboxDevshell
		}
		if r.Devenv != nil {
			pr.Devenv = r.Devenv
		}
		if r.Environment != nil {
			pr.Environment = r.Environment
		}
		if r.Needs != nil {
			pr.Needs = r.Needs
		}
		if r.Identity != nil {
			pr.Identity = r.Identity
		}
		if r.Pool != nil {
			pr.Pool = r.Pool
		}
		if r.Isolation != nil || r.Environment != nil {
			pr.Isolation = r.Isolation // an environment of its own says how it is isolated too
		}
	}
	if pr.Environment == nil {
		pr.Environment = p.Environment
	}
	if _, off := lookupFold(p.PrivateOff, repo); off {
		pr.Private = nil
	}
	if pr.Path == "" {
		pr.Path = projects.Checkout(p.Root, repo)
	}
	return pr
}

// Reaches reports whether the config reaches repo, an owner/repo: by its own entry, or by its
// owner's `<owner>/*` table with a checkout.
func (p Projects) Reaches(repo string) bool {
	if _, ok := lookupFold(p.Repos, repo); ok {
		return true
	}
	if _, ok := p.owner(repo); !ok {
		return false
	}
	path := p.Project(repo).Path
	fi, err := os.Stat(path)
	return path != "" && err == nil && fi.IsDir()
}

// AccountKinds maps each account name at least one configured harness draws on to its harness
// kind. Harnesses of one account share a kind (validateHarnesses).
func (c Config) AccountKinds() map[string]string {
	kinds := make(map[string]string, len(c.Harness))
	for _, h := range c.Harness {
		if a := h.AccountName(); a != "" {
			kinds[a] = h.Kind
		}
	}
	return kinds
}

// DefaultAccounts is the sorted list of configured account names that are not marked reserved:
// the perimeter of any project without an `accounts` entry.
func (c Config) DefaultAccounts() []string {
	var out []string
	for a := range c.AccountKinds() {
		if !c.Account[a].Reserved {
			out = append(out, a)
		}
	}
	slices.Sort(out)
	return out
}

// AccountsFor is the effective perimeter of project repo (owner/repo): the sorted, deduplicated
// list of account names its work may use (ADR 0024). It takes repo's own `accounts` when set,
// else its owner wildcard's (`projects."<owner>/*"`), else every non-reserved account.
func (c Config) AccountsFor(repo string) []string {
	return c.effectiveAccounts(c.Projects.Project(repo).Accounts)
}

func (c Config) effectiveAccounts(explicit []string) []string {
	if explicit == nil {
		return c.DefaultAccounts()
	}
	out := slices.Clone(explicit)
	slices.Sort(out)
	return slices.Compact(out)
}

// AllowedAccounts is AccountsFor(repo) as a set, for quota.Resolve.
func (c Config) AllowedAccounts(repo string) map[string]bool {
	return accountSet(c.AccountsFor(repo))
}

func accountSet(accounts []string) map[string]bool {
	set := make(map[string]bool, len(accounts))
	for _, a := range accounts {
		set[a] = true
	}
	return set
}

// Options are Load's inputs, all resolved by main. Every path, here and in the user file, must
// be absolute once `~` is expanded: the package never resolves against the cwd.
type Options struct {
	Home        string // home directory `~` expands to; empty makes any `~` an error
	DefaultPath string // the user file's default path; a missing file there is not an error unless RequireFile is set
	RequireFile bool   // treat a missing DefaultPath as an error (used on reload once a file has been loaded)
	Config      string // --config: replaces DefaultPath, and must exist
	Vault       string // --vault: overrides vault.repo
	NoCheckouts bool   // skip inspecting checkouts on disk (for `config check`)
}

// Flags are the --config and --vault overrides handed to a worklog subcommand, each an absolute
// path when set. An empty field means that flag is omitted.
type Flags struct {
	Config string // --config <file>
	Vault  string // --vault <repo>
}

// Command returns the arguments for running worklog subcommand cmd with f's flags before rest.
func (f Flags) Command(cmd string, rest ...string) []string {
	out := make([]string, 0, 1+4+len(rest))
	out = append(out, cmd)
	if f.Config != "" {
		out = append(out, "--config", f.Config)
	}
	if f.Vault != "" {
		out = append(out, "--vault", f.Vault)
	}
	return append(out, rest...)
}

// Defaults returns the built-in configuration, before `~` expansion.
func Defaults() Config {
	return Config{
		Quota: Quota{Grace: quota.DefaultGrace},
		Vault: Vault{Dir: "worklog", Name: "worklog"},
		Dispatch: Dispatch{
			WorkspaceRoot:           "~/.local/share/quartermaster/worklog/workspaces",
			UnattendedLabelPrefix:   DefaultUnattendedLabelPrefix,
			UnattendedLabelPrefixes: defaultRolePrefixes(),
			NeedsLabelPrefix:        DefaultNeedsLabelPrefix,
		},
		Harness: map[string]Harness{
			"claude": {Kind: "claude"},
		},
		Models:      []Model{{Name: DefaultModel, Channels: []Channel{{Harness: "claude"}}}},
		TierMinimum: map[string]string{DefaultTier: DefaultModel},
		Projects:    Projects{Root: projects.DefaultRoot, Repos: map[string]Project{}},
		Playpen:     Playpen{Command: "playpen"},
		Publish:     Publish{Mentions: []string{tracker.Me}, ConflictRounds: new(DefaultConflictRounds)},
		Refresh:     Refresh{KeptTabAfter: Duration(DefaultKeptTabAfter), BlockedAfter: Duration(DefaultBlockedAfter), HeldAfter: Duration(DefaultHeldAfter)},
		Stages:      StageSettings{OptOutLabel: DefaultOptOutLabel},
		Prepare:     Prepare{Auto: true, KeepUnused: Duration(DefaultKeepUnused)},
	}
}

// Load layers the defaults, the user file and the flags, then expands `~` in every path.
func Load(opts Options) (Config, error) {
	cfg := Defaults()

	path, required := opts.DefaultPath, opts.RequireFile
	if opts.Config != "" {
		path, required = opts.Config, true
	}
	if path != "" && !filepath.IsAbs(path) {
		return Config{}, fmt.Errorf("config file %q is not an absolute path", path)
	}
	cfg.File = path
	if opts.Config != "" {
		cfg.Flags.Config = path
	}
	if path != "" {
		if err := decodeFile(path, required, &cfg); err != nil {
			return Config{}, err
		}
	}

	if opts.Vault != "" {
		repo, err := expand(opts.Vault, opts.Home)
		if err != nil {
			return Config{}, fmt.Errorf("--vault: %w", err)
		}
		cfg.Vault.Repo = repo
		cfg.Flags.Vault = repo
	}

	if err := validateSurfaces(cfg.Dashboard); err != nil {
		return Config{}, err
	}
	if err := validateHarnesses(cfg); err != nil {
		return Config{}, err
	}
	if err := validateModels(cfg); err != nil {
		return Config{}, err
	}
	if err := validateEnvironments(cfg); err != nil {
		return Config{}, err
	}
	if err := validateMachines(cfg); err != nil {
		return Config{}, err
	}
	if err := validateProfiles(cfg); err != nil {
		return Config{}, err
	}
	if err := validateAccounts(cfg); err != nil {
		return Config{}, err
	}
	if err := validateLinear(cfg); err != nil {
		return Config{}, err
	}
	if err := validateProjectLinear(cfg); err != nil {
		return Config{}, err
	}
	if err := validateJira(cfg); err != nil {
		return Config{}, err
	}
	if err := validatePrivate(cfg); err != nil {
		return Config{}, err
	}
	if err := validatePublish(cfg); err != nil {
		return Config{}, err
	}
	if err := validateStages(cfg); err != nil {
		return Config{}, err
	}
	cfg.Warnings = deprecations(cfg)
	if err := validateIdentities(cfg); err != nil {
		return Config{}, err
	}
	if err := validateDevshells(cfg); err != nil {
		return Config{}, err
	}
	if err := validateDecisions(cfg.Decisions); err != nil {
		return Config{}, err
	}
	if err := validateRituals(&cfg); err != nil {
		return Config{}, err
	}
	if err := validateDispatch(cfg.Dispatch); err != nil {
		return Config{}, err
	}
	if c := cfg.Review.Command; c != nil && (len(c) == 0 || c[0] == "") {
		return Config{}, errors.New("review.command: the first word is the program, not empty: leave the key out to run no review")
	}
	if err := expandPaths(&cfg, opts.Home); err != nil {
		return Config{}, err
	}
	if err := validateCheckout(cfg, !opts.NoCheckouts); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func decodeFile(path string, required bool, cfg *Config) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && !required {
		cfg.fileDigest = fileDigest{set: true, missing: true}
		return nil
	}
	if err != nil {
		return err
	}
	cfg.fileDigest = digestBytes(b)
	// The projects table holds two strings, root and environment, beside owner/repo tables, so it is decoded key
	// by key. vault and dispatch decode into cfg in place, keeping the defaults the file omits;
	// harness, model and tier_minimum, when the file has them, replace the built-in tables whole.
	file := struct {
		Vault     *Vault                    `toml:"vault"`
		Dispatch  *Dispatch                 `toml:"dispatch"`
		Dashboard *Dashboard                `toml:"dashboard"`
		Harness   map[string]Harness        `toml:"harness"`
		Models    []Model                   `toml:"model"`
		Minimum   map[string]string         `toml:"tier_minimum"`
		Account   map[string]Account        `toml:"account"`
		Quota     *Quota                    `toml:"quota"`
		Projects  map[string]toml.Primitive `toml:"projects"`
		Linear    map[string]Linear         `toml:"linear"`
		Jira      map[string]Jira           `toml:"jira"`
		Rituals   []Ritual                  `toml:"rituals"`
		Review    *Review                   `toml:"review"`
		Playpen   *Playpen                  `toml:"playpen"`
		Publish   *Publish                  `toml:"publish"`
		Refresh   *Refresh                  `toml:"refresh"`
		Devshell  map[string]Devshell       `toml:"sandbox_devshell"`
		Bosun     *Bosun                    `toml:"bosun"`
		Stages    *StageSettings            `toml:"stages"`
		Decisions *Decisions                `toml:"decisions"`

		Environment map[string]Environment `toml:"environment"`
		Prepare     *Prepare               `toml:"prepare"`
		Machine     map[string]Machine     `toml:"machine"`
		Profile     map[string]Profile     `toml:"profile"`

		Identity map[string]identity.Identity `toml:"identity"`
	}{Prepare: &cfg.Prepare, Decisions: &cfg.Decisions, Stages: &cfg.Stages, Bosun: &cfg.Bosun, Refresh: &cfg.Refresh, Publish: &cfg.Publish, Playpen: &cfg.Playpen, Review: &cfg.Review, Vault: &cfg.Vault, Dispatch: &cfg.Dispatch, Dashboard: &cfg.Dashboard, Quota: &cfg.Quota}
	md, err := toml.Decode(string(b), &file)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if md.IsDefined("harness") {
		cfg.Harness = file.Harness
	}
	// The tables ADR 0024 removed are refused by name, before the generic unknown key.
	if md.IsDefined("tiers") {
		return fmt.Errorf("%s: [tiers] is gone: list your models in [[model]], weakest first, and name each tier's weakest model in [tier_minimum] (ADR 0024)", path)
	}
	for _, name := range slices.Sorted(maps.Keys(file.Harness)) {
		if md.IsDefined("harness", name, "pool") {
			return fmt.Errorf("%s: harness.%s.pool is gone: a quota's pool is named by the channel that draws on it, in [[model]] channels = [{ harness = %q, pool = ... }] (ADR 0024)", path, name, name)
		}
	}
	if md.IsDefined("model") {
		cfg.Models = file.Models
	}
	if md.IsDefined("tier_minimum") {
		cfg.TierMinimum = file.Minimum
	}
	cfg.Account = file.Account
	cfg.Linear = file.Linear
	cfg.Jira = file.Jira
	cfg.Rituals = file.Rituals
	cfg.SandboxDevshell = file.Devshell
	cfg.Environment = file.Environment
	cfg.Machine = file.Machine
	cfg.Profile = file.Profile
	cfg.Identity = file.Identity
	for _, key := range slices.Sorted(maps.Keys(file.Projects)) {
		v := file.Projects[key]
		switch key {
		case "root":
			if err := md.PrimitiveDecode(v, &cfg.Projects.Root); err != nil {
				return fmt.Errorf("%s: projects.root: %w", path, err)
			}
			continue
		case "environment":
			if err := md.PrimitiveDecode(v, &cfg.Projects.Environment); err != nil {
				return fmt.Errorf("%s: projects.environment: %w", path, err)
			}
			continue
		}
		if owner, ok := wildcardOwner(key); ok {
			var p Project
			if err := md.PrimitiveDecode(v, &p); err != nil {
				return fmt.Errorf("%s: projects.%s: %w", path, strconv.Quote(key), err)
			}
			if cfg.Projects.Wildcards == nil {
				cfg.Projects.Wildcards = map[string]Project{}
			}
			cfg.Projects.Wildcards[owner] = p
			continue
		}
		if !validRef(key) {
			return fmt.Errorf("%s: projects.%s: want environment, root, owner/repo or <owner>/*", path, strconv.Quote(key))
		}
		var p Project
		if err := md.PrimitiveDecode(v, &p); err != nil {
			return fmt.Errorf("%s: projects.%s: %w", path, strconv.Quote(key), err)
		}
		cfg.Projects.Repos[key] = p
	}
	if keys := md.Undecoded(); len(keys) > 0 {
		names := make([]string, len(keys))
		for i, k := range keys {
			names[i] = k.String()
		}
		return fmt.Errorf("%s: unknown key %s", path, strings.Join(names, ", "))
	}
	return nil
}

// validateDispatch checks the dispatch label prefixes: every role key is a known Role,
// and no prefix, that of the needs' labels included, holds a control character or newline.
func validateDispatch(d Dispatch) error {
	checkPrefix := func(field, p string) error {
		if strings.ContainsFunc(p, unicode.IsControl) {
			return fmt.Errorf("%s: %q must not hold a control character or a newline", field, p)
		}
		return nil
	}
	if err := checkPrefix("dispatch.unattended_label_prefix", d.UnattendedLabelPrefix); err != nil {
		return err
	}
	if err := checkPrefix("dispatch.needs_label_prefix", d.NeedsLabelPrefix); err != nil {
		return err
	}
	for _, role := range slices.Sorted(maps.Keys(d.UnattendedLabelPrefixes)) {
		if !role.Valid() {
			return fmt.Errorf("dispatch.unattended_label_prefixes.%s: unknown role; valid roles are %v", role, Roles())
		}
		if err := checkPrefix("dispatch.unattended_label_prefixes."+string(role), d.UnattendedLabelPrefixes[role]); err != nil {
			return err
		}
	}
	return nil
}

// reservedHarness is the name of the one harness config had before tiers.
const reservedHarness = "worker"

// validateHarnesses checks the merged harness table (ADR 0011): every harness well named and of
// its own kind, and no account shared by two kinds.
func validateHarnesses(cfg Config) error {
	if _, ok := cfg.Harness[reservedHarness]; ok {
		return errors.New("[harness.worker] is gone: name your harnesses, list your models in [[model]] and name each tier's weakest model in [tier_minimum]")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Harness)) {
		if !validHarnessName(name) {
			return fmt.Errorf("harness.%s: a harness name must match [a-z][a-z0-9_-]*", strconv.Quote(name))
		}
		kind := cfg.Harness[name].Kind
		if kind == "" {
			return fmt.Errorf("harness.%s.kind is not set: name the program it starts", name)
		}
		if cmd := cfg.Harness[name].Command; strings.ContainsFunc(cmd, unicode.IsSpace) {
			return fmt.Errorf("harness.%s.command %q has whitespace: it is one word, and its arguments go in args", name, cmd)
		}
		// A playpen environment may run the harness for one project or another, and a vm's runs are
		// reviewed in the default playpen.
		boxed := cfg.Harness[name].Sandbox != "" || cfg.boundaryConfigured()
		sc := cfg.Harness[name].SandboxCommand
		if strings.ContainsFunc(sc, unicode.IsSpace) {
			return fmt.Errorf("harness.%s.sandbox_command %q has whitespace: it is one word, and its arguments go in sandbox_args", name, sc)
		}
		if sc != "" && !boxed {
			return fmt.Errorf("harness.%s.sandbox_command %w", name, errNotBoxed)
		}
		if f := cfg.Harness[name].TrustFile; f != "" && kind != quota.KindAntigravity {
			return fmt.Errorf("harness.%s.trust_file is for an antigravity harness: kind %q has none", name, kind)
		}
		switch sb := cfg.Harness[name].Sandbox; {
		case sb == "":
		case sb != SandboxPlaypen:
			return fmt.Errorf("harness.%s.sandbox %q: the one sandbox is %q", name, sb, SandboxPlaypen)
		case !boxedKind(kind):
			return fmt.Errorf("harness.%s.sandbox is for a claude or antigravity harness: playpen cannot run kind %q (ADR 0025)", name, kind)
		}
		if tc := cfg.Harness[name].SandboxToolchain; len(tc) != 0 && !boxed {
			return fmt.Errorf("harness.%s.sandbox_toolchain %w", name, errNotBoxed)
		}
		if sa := cfg.Harness[name].SandboxArgs; len(sa) != 0 && !boxed {
			return fmt.Errorf("harness.%s.sandbox_args %w", name, errNotBoxed)
		}
		if base, k, ok := counterOf(name); ok && k > 1 {
			if _, other := cfg.Harness[base]; other {
				return fmt.Errorf("harness %q reads as agent %q's %d-th: rename one, as an agent's name carries its harness's", name, base, k)
			}
		}
	}
	kinds := map[string]string{} // the kind of each account
	for _, name := range slices.Sorted(maps.Keys(cfg.Harness)) {
		h := cfg.Harness[name]
		if k, ok := kinds[h.AccountName()]; ok && k != h.Kind {
			return fmt.Errorf("harness.%s: account %q is of kind %q, not %q: one login is one program's", name, h.AccountName(), k, h.Kind)
		}
		kinds[h.AccountName()] = h.Kind
	}
	return nil
}

// validateModels checks the models and tier minimums (ADR 0024): every model well named, once,
// with channels on harnesses that exist, a pool only on an antigravity channel, and every tier
// minimum, default included, naming a model. A model no tier names is allowed.
func validateModels(cfg Config) error {
	seen := map[string]bool{}
	agents := map[string]string{} // the agent name suffix of each channel, to the channel that has it
	for i, m := range cfg.Models {
		at := fmt.Sprintf("model[%d]", i)
		if m.Name != "" {
			at = "model " + strconv.Quote(m.Name)
		}
		if !validHarnessName(m.Name) {
			return fmt.Errorf("%s: a model name must match [a-z][a-z0-9_-]*", at)
		}
		if _, k, ok := counterOf(m.Name); ok && k > 1 {
			return fmt.Errorf("%s: a name ending in -%d reads as an agent's counter: rename it", at, k)
		}
		if seen[m.Name] {
			return fmt.Errorf("%s: the name is used twice", at)
		}
		seen[m.Name] = true
		if len(m.Channels) == 0 {
			return fmt.Errorf("%s: has no channels: give it channels = [{ harness = ..., args = [...] }]", at)
		}
		for j, ch := range m.Channels {
			cat := fmt.Sprintf("%s: channels[%d]", at, j)
			h, ok := cfg.Harness[ch.Harness]
			if !ok {
				return fmt.Errorf("%s: harness %q is not defined", cat, ch.Harness)
			}
			if ch.Pool != "" && h.Kind != quota.KindAntigravity {
				return fmt.Errorf("%s: pool is for an antigravity harness: harness %q is of kind %q, which has no pools", cat, ch.Harness, h.Kind)
			}
			// Two channels of one agent name would share agents that started with other models.
			name := AgentSuffix(ch.Harness, m.Name)
			if other, dup := agents[name]; dup && other != ch.Harness+"/"+m.Name {
				return fmt.Errorf("%s: harness %q and model %q name an agent %q, as %s does: rename one", cat, ch.Harness, m.Name, name, other)
			}
			agents[name] = ch.Harness + "/" + m.Name
		}
	}
	if _, ok := cfg.TierMinimum[DefaultTier]; !ok {
		return errors.New("[tier_minimum] has no default: every tier it does not list uses it")
	}
	tiers, err := skills.Tiers()
	if err != nil {
		return err
	}
	for _, tier := range slices.Sorted(maps.Keys(cfg.TierMinimum)) {
		if tier != DefaultTier && !slices.Contains(tiers, tier) {
			return fmt.Errorf("tier_minimum.%s: not a tier; want one of %s", strconv.Quote(tier),
				strings.Join(append([]string{DefaultTier}, tiers...), ", "))
		}
		if _, ok := cfg.Model(cfg.TierMinimum[tier]); !ok {
			return fmt.Errorf("tier_minimum.%s: model %q is not defined", tier, cfg.TierMinimum[tier])
		}
	}
	if m := cfg.Quota.PaceMargin; math.IsNaN(m) || m < 0 || m > 1 {
		return fmt.Errorf("quota.pace_margin: %v is not a fraction, want 0 to 1", m)
	}
	if g := cfg.Quota.Grace; math.IsNaN(g) || g < 0 || g > 1 {
		return fmt.Errorf("quota.grace: %v is not a fraction, want 0 to 1", g)
	}
	return nil
}

// validateCheckout checks every project's sandbox_checkout: a known value, and (when onDisk)
// CheckoutWorkspace only on a jj checkout, for each owner/repo entry whose checkout is there to
// look at. A repo that only an `<owner>/*` table covers is checked by its dispatch.
func validateCheckout(cfg Config, onDisk bool) error {
	if err := eachProject(cfg.Projects, func(key string, p Project) error {
		switch p.SandboxCheckout {
		case "", CheckoutClone, CheckoutWorkspace:
			return nil
		}
		return fmt.Errorf("projects.%s.sandbox_checkout %q: want %q or %q", strconv.Quote(key), p.SandboxCheckout, CheckoutClone, CheckoutWorkspace)
	}); err != nil {
		return err
	}
	if !onDisk {
		return nil
	}
	for _, repo := range slices.Sorted(maps.Keys(cfg.Projects.Repos)) {
		p := cfg.Projects.Project(repo)
		if err := CheckCheckout(repo, p.Checkout(), p.Path); err != nil {
			return err
		}
	}
	return nil
}

// validateDevshells checks [sandbox_devshell] and every project's sandbox_devshell: each entry has
// a flake and no empty marker, and each name a project gives is an entry.
func validateDevshells(cfg Config) error {
	for _, name := range slices.Sorted(maps.Keys(cfg.SandboxDevshell)) {
		d := cfg.SandboxDevshell[name]
		if d.Flake == "" {
			return fmt.Errorf("sandbox_devshell.%s.flake is not set: name the devshell's flake reference", strconv.Quote(name))
		}
		if slices.Contains(d.Markers, "") {
			return fmt.Errorf("sandbox_devshell.%s.markers: a marker is a file name, not empty", strconv.Quote(name))
		}
	}
	return eachProject(cfg.Projects, func(key string, p Project) error {
		for _, item := range p.SandboxDevshell {
			if item == "" {
				return fmt.Errorf("projects.%s.sandbox_devshell: an item is a name or a flake reference, not empty", strconv.Quote(key))
			}
			if _, ok := cfg.SandboxDevshell[item]; IsDevshellName(item) && !ok {
				return fmt.Errorf("projects.%s.sandbox_devshell: %q names no [sandbox_devshell.%s] entry", strconv.Quote(key), item, item)
			}
		}
		return nil
	})
}

// validateDecisions checks [decisions]: a known backend with its table, in each table every key, as
// what a call costs and how many are made is the developer's to say, and each threshold there is.
func validateDecisions(d Decisions) error {
	switch {
	case d.Backend != "" && d.Backend != decision.GeminiName && d.Backend != decision.ClaudeName:
		return fmt.Errorf("decisions.backend %q: want %q or %q", d.Backend, decision.GeminiName, decision.ClaudeName)
	case d.Backend == decision.GeminiName && d.Gemini == nil, d.Backend == decision.ClaudeName && d.Claude == nil:
		return fmt.Errorf("decisions.backend is %q: configure it in [decisions.%s]", d.Backend, d.Backend)
	}
	for _, t := range []struct {
		key string
		is  *float64
	}{{"worth_reworking", d.WorthReworking}, {"nothing_new", d.NothingNew}} {
		if t.is != nil && !(*t.is > 0 && *t.is <= 1) { // a NaN too
			return fmt.Errorf("decisions.%s is %v: want the least probability an answer needs, above 0 and at most 1", t.key, *t.is)
		}
	}
	notAmount := func(f float64) bool { return !(f > 0) || math.IsInf(f, 0) } // a NaN too
	if g := d.Gemini; g != nil {
		switch {
		case g.Model == "":
			return errors.New("decisions.gemini.model is not set: name the decision model")
		case noProgram(g.APIKeyCommand):
			return errors.New("decisions.gemini.api_key_command is not set: name a command that prints the API key")
		case notAmount(g.USDPerMillionTokens):
			return errors.New("decisions.gemini.usd_per_million_tokens is not set above 0: the spend is counted at the model's price")
		case notAmount(g.MaxUSDPerMonth):
			return errors.New("decisions.gemini.max_usd_per_month is not set above 0: the API is billed by the token, so say the most it may cost")
		}
	}
	if c := d.Claude; c != nil {
		switch {
		case noProgram(c.Command):
			return errors.New("decisions.claude.command is not set: name the claude command")
		case c.Model == "":
			return errors.New("decisions.claude.model is not set: name the model")
		case c.MaxCallsPerDay <= 0:
			return errors.New("decisions.claude.max_calls_per_day is not set above 0: say the most calls a day may make")
		}
	}
	return nil
}

// eachProject calls fn for every declared `<owner>/*` wildcard and `owner/repo` entry in sorted
// order, stopping at the first error.
func eachProject(p Projects, fn func(key string, pr Project) error) error {
	for _, owner := range slices.Sorted(maps.Keys(p.Wildcards)) {
		if err := fn(owner+"/*", p.Wildcards[owner]); err != nil {
			return err
		}
	}
	for _, repo := range slices.Sorted(maps.Keys(p.Repos)) {
		if err := fn(repo, p.Repos[repo]); err != nil {
			return err
		}
	}
	return nil
}

// validateAccounts checks [account.*] and every project's perimeter (ADR 0024): every account
// named in [account.*] or a project's `accounts` must be drawn on by a configured harness,
// usage_command and token_command are valid only for a claude account with a non-empty program,
// one of the two at most, and every perimeter
// (the default non-reserved set, every `<owner>/*` table and every configured project) must leave
// no tier without a qualifying model's channel inside it.
func validateAccounts(cfg Config) error {
	kinds := cfg.AccountKinds()
	for _, name := range slices.Sorted(maps.Keys(cfg.Harness)) {
		h := cfg.Harness[name]
		if h.Sandbox == "" {
			continue
		}
		a := cfg.Account[h.AccountName()]
		for _, m := range []struct {
			key  string
			argv []string
		}{{"model_minter", a.ModelMinter}, {"github_minter", a.GitHubMinter}} {
			if key, argv := m.key, m.argv; noProgram(argv) {
				return fmt.Errorf("harness.%s.sandbox: account.%s.%s is not set: a sandboxed run mints its tokens through it (ADR 0025)",
					name, strconv.Quote(h.AccountName()), key)
			}
		}
	}
	if cfg.Playpen.Command == "" {
		return errors.New("playpen.command is empty: leave it out for playpen on PATH")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Account)) {
		kind, ok := kinds[name]
		if !ok {
			return fmt.Errorf("account.%s: no harness draws on account %q", strconv.Quote(name), name)
		}
		a := cfg.Account[name]
		if a.UsageCommand != nil && a.TokenCommand != nil {
			return fmt.Errorf("account.%s: usage_command and token_command are two ways to read the same usage: keep one", strconv.Quote(name))
		}
		for _, c := range []struct {
			key  string
			argv []string
		}{{"usage_command", a.UsageCommand}, {"token_command", a.TokenCommand}} {
			if c.argv == nil {
				continue
			}
			if kind != quota.KindClaude {
				return fmt.Errorf("account.%s.%s is for a claude account: account %q is of kind %q", strconv.Quote(name), c.key, name, kind)
			}
			if len(c.argv) == 0 || c.argv[0] == "" {
				return fmt.Errorf("account.%s.%s: the first word is the program, not empty: leave the key out to use none", strconv.Quote(name), c.key)
			}
		}
	}
	if err := eachProject(cfg.Projects, func(key string, p Project) error {
		for _, a := range p.Accounts {
			if _, ok := kinds[a]; !ok {
				return fmt.Errorf("projects.%s.accounts: no harness draws on account %q", strconv.Quote(key), a)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	tiers, err := skills.Tiers()
	if err != nil {
		return err
	}
	allTiers := append([]string{DefaultTier}, tiers...)
	const byDefault = "default perimeter (non-reserved accounts)"
	if err := checkPerimeter(cfg, byDefault, accountSet(cfg.DefaultAccounts()), allTiers, nil); err != nil {
		return err
	}
	playpenCan := func(at, key, in string) error {
		if err := checkPerimeter(cfg, at, cfg.AllowedAccounts(key), allTiers, cfg.Boxable); err != nil {
			return fmt.Errorf("%w that %s can run: that takes a claude or antigravity harness whose account sets model_minter and github_minter", err, in)
		}
		return nil
	}
	if name := cfg.EnvironmentFor(AnyRepo, KindPlaypen); name != "" {
		if err := playpenCan(byDefault, AnyRepo, fmt.Sprintf("the default environment %q", name)); err != nil {
			return err
		}
	}
	for _, key := range cfg.Projects.Keys() {
		at := "projects." + strconv.Quote(key)
		if err := checkPerimeter(cfg, at, cfg.AllowedAccounts(key), allTiers, nil); err != nil {
			return err
		}
		if slices.Contains(cfg.Isolations(key), KindPlaypen) {
			in := "a playpen, which its isolation accepts,"
			if name := cfg.EnvironmentFor(key, KindPlaypen); name != "" {
				in = fmt.Sprintf("its environment %q", name)
			}
			if err := playpenCan(at, key, in); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkPerimeter reports an error naming where and tier if any tier in tiers has no model at or
// above its minimum with a channel whose account is in allowed and whose harness, by name, may run;
// a nil may is any.
func checkPerimeter(cfg Config, where string, allowed map[string]bool, tiers []string, may func(harness string) bool) error {
	for _, tier := range tiers {
		min := cfg.MinimumFor(tier)
		from := slices.IndexFunc(cfg.Models, func(m Model) bool { return m.Name == min })
		covered := false
		for i := from; i >= 0 && i < len(cfg.Models) && !covered; i++ {
			for _, ch := range cfg.Models[i].Channels {
				if allowed[cfg.Harness[ch.Harness].AccountName()] && (may == nil || may(ch.Harness)) {
					covered = true
					break
				}
			}
		}
		if !covered {
			return fmt.Errorf("%s: tier %q (minimum model %q) has no channel inside its perimeter", where, tier, min)
		}
	}
	return nil
}

// validateLinear checks every Linear workspace names a command for its key.
func validateLinear(cfg Config) error {
	for _, ws := range slices.Sorted(maps.Keys(cfg.Linear)) {
		if argv := cfg.Linear[ws].APIKeyCommand; len(argv) == 0 || argv[0] == "" {
			return fmt.Errorf("linear.%s.api_key_command is not set: name the command that prints the workspace's API key",
				strconv.Quote(ws))
		}
	}
	return nil
}

// validateProjectLinear checks every project's Linear team is a `<workspace>/<TEAM>` whose
// workspace has a [linear.<workspace>] to hold its key.
func validateProjectLinear(cfg Config) error {
	return eachProject(cfg.Projects, func(key string, pr Project) error {
		l := pr.Linear
		if l == nil {
			return nil
		}
		ws, _, err := tracker.ParseTeam(l.Team)
		if err != nil {
			return fmt.Errorf("projects.%s.linear.team: %w", strconv.Quote(key), err)
		}
		if l.Project != nil && *l.Project == "" {
			return fmt.Errorf("projects.%s.linear.project is empty: omit it to take every project of the team", strconv.Quote(key))
		}
		if _, ok := cfg.Linear[ws]; !ok {
			return fmt.Errorf("projects.%s.linear.team: workspace %q needs a [linear.%s] with api_key_command", strconv.Quote(key), ws, ws)
		}
		return nil
	})
}

// validateJira checks that every site has an account, and that every project's Jira project is a
// `<site>/<KEY>` of one of them which no other project tracks, and that such a project names its
// accounts: by default it would get every one that is not reserved, a personal one with them (ADR 0034).
func validateJira(cfg Config) error {
	for _, site := range slices.Sorted(maps.Keys(cfg.Jira)) {
		j := cfg.Jira[site]
		if strings.TrimSpace(j.Email) == "" {
			return fmt.Errorf("jira.%s.email is not set: name the account the token is of", strconv.Quote(site))
		}
		if len(j.APITokenCommand) == 0 || j.APITokenCommand[0] == "" {
			return fmt.Errorf("jira.%s.api_token_command is not set: name the command that prints the account's API token", strconv.Quote(site))
		}
		for _, a := range j.TrustedAuthors {
			if id, ok := strings.CutPrefix(a, tracker.JiraAuthor); !ok || strings.TrimSpace(id) == "" {
				return fmt.Errorf("jira.%s.trusted_authors: %q is not a Jira account: want %s<accountId>", strconv.Quote(site), a, tracker.JiraAuthor)
			}
		}
	}
	tracked := map[string]string{} // by Jira project, the project that tracks it
	return eachProject(cfg.Projects, func(key string, pr Project) error {
		j := pr.Jira
		if j == nil {
			return nil
		}
		at := "projects." + strconv.Quote(key) + ".jira"
		if _, ok := wildcardOwner(key); ok {
			return fmt.Errorf("%s: a Jira project is one repository's: name it in that project's own table", at)
		}
		if pr.Linear != nil {
			return fmt.Errorf("%s: the project has a linear table too, and a project has one shared tracker", at)
		}
		site, _, err := tracker.ParseJiraProject(j.Project)
		if err != nil {
			return fmt.Errorf("%s.project: %w", at, err)
		}
		if _, ok := cfg.Jira[site]; !ok {
			return fmt.Errorf("%s.project: site %q needs a [jira.%s] with email and api_token_command", at, site, site)
		}
		if other, ok := tracked[j.Project]; ok {
			return fmt.Errorf("%s.project: %s is the Jira project of %s already", at, j.Project, other)
		}
		tracked[j.Project] = key
		if cfg.Projects.Project(key).Accounts == nil {
			return fmt.Errorf("%s: a ticket's text goes only to agents on the accounts that the project names, and it names none: "+
				"set projects.%s.accounts, or its owner's", at, strconv.Quote(key))
		}
		return nil
	})
}

// validatePrivate checks every project's private remote is a name that is not origin. Whether
// its URL is origin's needs the checkout, so main asks private.Verify after Load.
func validatePrivate(cfg Config) error {
	return eachProject(cfg.Projects, func(key string, pr Project) error {
		if pr.Private != nil {
			if err := pr.Private.Validate(); err != nil {
				return fmt.Errorf("projects.%s.private: %w", strconv.Quote(key), err)
			}
		}
		return nil
	})
}

// validatePublish checks `[publish]` and every project's `publish`: valid globs, limits of 0 or
// more, co-authors that are bare addresses, mentions that are GitHub logins, and a formatter, a project's only, whose first word
// is a program.
func validatePublish(cfg Config) error {
	check := func(where string, p Publish) error {
		for _, g := range p.Deny {
			if err := glob.Check(g); err != nil {
				return fmt.Errorf("%s.deny: %w", where, err)
			}
		}
		if p.MaxFiles < 0 || p.MaxLines < 0 {
			return fmt.Errorf("%s: max_files and max_lines are 0 (no limit) or more", where)
		}
		if p.MaxConflictRounds() < 0 {
			return fmt.Errorf("%s.conflict_rounds: %d, want 0 (none is sent back) or more", where, p.MaxConflictRounds())
		}
		for _, a := range p.Coauthors {
			if m, err := mail.ParseAddress(a); err != nil || m.Name != "" || m.Address != a {
				return fmt.Errorf("%s.coauthors: %q is not an address, as name@example.com", where, a)
			}
		}
		for _, m := range p.Mentions {
			if !githubLogin(m) {
				return fmt.Errorf("%s.mentions: %q is not a GitHub login, nor %q", where, m, tracker.Me)
			}
		}
		if p.Format != nil && (len(p.Format) == 0 || p.Format[0] == "") {
			return fmt.Errorf("%s.format: the first word is the program, not empty: leave the key out to format nothing", where)
		}
		return nil
	}
	if cfg.Publish.Format != nil {
		return errors.New("publish.format: a formatter is a project's, in projects.\"owner/repo\".publish")
	}
	if cfg.Publish.Review {
		return errors.New("publish.review: a review is a project's, in projects.\"owner/repo\".stages.review or projects.\"owner/*\".stages.review")
	}
	if l := cfg.Publish.FollowupLabel; l != "" {
		if err := tracker.CheckLabel(l); err != nil {
			return fmt.Errorf("publish.followup_label: %w", err)
		}
	}
	if err := check("publish", cfg.Publish); err != nil {
		return err
	}
	return eachProject(cfg.Projects, func(key string, pr Project) error {
		if pr.Publish == nil {
			return nil
		}
		where := "projects." + strconv.Quote(key) + ".publish"
		if pr.Publish.FollowupLabel != "" {
			return fmt.Errorf("%s.followup_label: the label is every project's, in [publish]", where)
		}
		return check(where, *pr.Publish)
	})
}

// reviewOf is p's review stage as its table has it, nil for none, and the key that turns it on:
// `stages.review`, else the deprecated `publish.review`.
func reviewOf(p Project) (stage *ReviewStage, key string) {
	switch {
	case p.Stages != nil && p.Stages.Review != nil:
		return p.Stages.Review, "stages.review"
	case p.Publish != nil && p.Publish.Review:
		return &ReviewStage{}, "publish.review"
	}
	return nil, ""
}

// validateStages checks `[stages]` and every project's `stages`: a plain opt-out label, a known
// review tier that a sandboxed channel can run, and documents that are paths inside the
// repository.
func validateStages(cfg Config) error {
	if l := cfg.Stages.OptOutLabel; l != "" {
		if err := tracker.CheckLabel(l); err != nil {
			return fmt.Errorf("stages.opt_out_label: %w", err)
		}
	}
	tiers, err := skills.Tiers()
	if err != nil {
		return err
	}
	return eachProject(cfg.Projects, func(key string, pr Project) error {
		where := "projects." + strconv.Quote(key)
		if pr.Stages != nil && pr.Stages.Rework != nil {
			if tier := pr.Stages.Rework.Tier; tier != "" {
				if !slices.Contains(tiers, tier) {
					return fmt.Errorf("%s.stages.rework.tier %q: not a tier; want one of %s", where, tier, strings.Join(tiers, ", "))
				}
				if cfg.bareElsewhere(key) {
					if !cfg.tierOn(tier, func(h string) bool { return cfg.CanGoElsewhere(h, KindHost) == nil }) {
						return fmt.Errorf("%s.stages.rework: no model that may run tier %s has a channel on a harness that can work on another machine, where the rework of a run there does: that takes a claude harness whose account sets model_minter and github_minter", where, tier)
					}
				} else if !cfg.sandboxedTier(key, tier) {
					return fmt.Errorf("%s.stages.rework: no model that may run tier %s has a channel on a harness that is sandboxed there (its environment's, or one that sets sandbox): the rework runs sandboxed", where, tier)
				}
			}
		}
		r, from := reviewOf(pr)
		if r == nil {
			return nil
		}
		from = "." + from
		if r.MaxRounds() < 1 {
			return fmt.Errorf("%s%s.rounds: %d, want at least 1 review", where, from, r.MaxRounds())
		}
		tier := cmp.Or(r.Tier, ReviewTier)
		if !slices.Contains(tiers, tier) {
			return fmt.Errorf("%s%s.tier %q: not a tier; want one of %s", where, from, tier, strings.Join(tiers, ", "))
		}
		if cfg.bareElsewhere(key) { // reviewed in a playpen here all the same
			if !cfg.tierOn(tier, cfg.Boxable) {
				return fmt.Errorf("%s%s: no model that may run tier %s has a channel on a harness that playpen can run, where the reviewer works: that takes a claude or antigravity harness whose account sets model_minter and github_minter", where, from, tier)
			}
		} else if !cfg.sandboxedTier(key, tier) {
			return fmt.Errorf("%s%s: no model that may run tier %s has a channel on a harness that is sandboxed there (its environment's, or one that sets sandbox): the reviewer runs sandboxed", where, from, tier)
		}
		for _, d := range r.Docs {
			// A leading `:` is git's pathspec magic.
			if p := strings.TrimSuffix(d, "/"); p == "." || path.Clean(p) != p || !filepath.IsLocal(p) || strings.HasPrefix(p, ":") {
				return fmt.Errorf("%s%s.docs: %q is not a path inside the repository", where, from, d)
			}
		}
		return nil
	})
}

// deprecations is a warning for each project table that sets a deprecated key, one for the
// harnesses that set sandbox, and one for each environment with a cap.
func deprecations(cfg Config) []string {
	var out []string
	_ = eachProject(cfg.Projects, func(key string, pr Project) error {
		if pr.Publish != nil && pr.Publish.Review {
			out = append(out, fmt.Sprintf("projects.%[1]s.publish.review is deprecated: it is read as the review stage; set projects.%[1]s.stages.review instead", strconv.Quote(key)))
		}
		return nil
	})
	if w := deprecatedSandbox(cfg); w != "" {
		out = append(out, w)
	}
	return append(out, deprecatedMax(cfg)...)
}

// githubLogin reports whether s is a GitHub login: 1 to 39 letters, digits and single hyphens,
// neither first nor last. tracker.Me is one.
func githubLogin(s string) bool {
	if s == "" || len(s) > 39 || s[0] == '-' || s[len(s)-1] == '-' || strings.Contains(s, "--") {
		return false
	}
	for _, c := range []byte(s) {
		if alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'; !alnum && c != '-' {
			return false
		}
	}
	return true
}

// sandboxedTier reports whether a model that may run tier, its minimum or one ranked above it,
// has a channel a run of the project or owner table key is sandboxed on. It does for a project whose new
// runs are all refused (NewRuns.None): no stage of theirs comes to need one.
func (c Config) sandboxedTier(key, tier string) bool {
	runs := c.NewRuns(key)
	if runs.None() {
		return true
	}
	return c.tierOn(tier, func(h string) bool {
		if runs.Bounded && runs.Isolations != nil {
			return runs.On(runs.Isolations[0], h)
		}
		return c.CanBox(key, h)
	})
}

// tierOn reports whether a model that may run tier has a channel on a harness that can.
func (c Config) tierOn(tier string, can func(harness string) bool) bool {
	from := slices.IndexFunc(c.Models, func(m Model) bool { return m.Name == c.MinimumFor(tier) })
	if from < 0 {
		return false
	}
	for _, m := range c.Models[from:] {
		if slices.ContainsFunc(m.Channels, func(ch Channel) bool { return can(ch.Harness) }) {
			return true
		}
	}
	return false
}

// validateRituals checks every ritual (ADR 0019): a unique name that makes an item id, a scope
// that names a configured harness or a project, a check to run, an action to show, and a
// positive timeout, which it defaults.
func validateRituals(cfg *Config) error {
	seen := map[string]bool{}
	for i := range cfg.Rituals {
		r := &cfg.Rituals[i]
		at := fmt.Sprintf("rituals[%d]", i)
		if r.Name != "" {
			at = "ritual " + strconv.Quote(r.Name)
		}
		if !note.ValidID(r.Name) {
			return fmt.Errorf("%s: name %q must be a slug: lowercase letters, digits and - only", at, r.Name)
		}
		if seen[r.Name] {
			return fmt.Errorf("%s: the name is used twice", at)
		}
		seen[r.Name] = true
		kind, target := r.ScopeParts()
		switch {
		case r.Scope == ScopeGlobal:
		case kind == ScopeHarness && r.Scope != kind:
			if _, ok := cfg.Harness[target]; !ok {
				return fmt.Errorf("%s: scope %q names no configured harness", at, r.Scope)
			}
		case kind == ScopeProject && r.Scope != kind:
			if !validRef(target) {
				return fmt.Errorf("%s: scope %q: want project:<owner/repo>", at, r.Scope)
			}
		default:
			return fmt.Errorf("%s: scope %q: want global, harness:<name> or project:<owner/repo>", at, r.Scope)
		}
		if len(r.Check) == 0 || r.Check[0] == "" {
			return fmt.Errorf("%s: check is empty: give the argv that tests it, as [\"tool\", \"arg\"]", at)
		}
		if a := r.Action; len(a.Argv) == 0 && strings.TrimSpace(a.Text) == "" || len(a.Argv) > 0 && a.Argv[0] == "" {
			return fmt.Errorf("%s: action is empty: give an argv or a sentence", at)
		}
		if r.Timeout == 0 {
			r.Timeout = Duration(DefaultRitualTimeout)
		}
	}
	return nil
}

// counterOf splits name, a harness name, into the name before a trailing `-<k>` and k, as send
// numbers the agents of one harness: ok is false when name ends in no such number.
func counterOf(name string) (base string, k int, ok bool) {
	i := strings.LastIndexByte(name, '-')
	if i <= 0 {
		return "", 0, false
	}
	k, err := strconv.Atoi(name[i+1:])
	return name[:i], k, err == nil
}

// HarnessesOfKind is the names of the harnesses of kind, sorted.
func (c Config) HarnessesOfKind(kind string) []string {
	var names []string
	for name, h := range c.Harness {
		if h.Kind == kind {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// validHarnessName reports whether name matches [a-z][a-z0-9_-]*, so it fits an agent name.
func validHarnessName(name string) bool {
	return name != "" && rex.NameStart(rune(name[0])) && !strings.ContainsFunc(name, func(r rune) bool { return !rex.NameChar(r) })
}

func expandPaths(cfg *Config, home string) error {
	fields := []struct {
		name string
		p    *string
	}{
		{"vault.repo", &cfg.Vault.Repo},
		{"dispatch.workspace_root", &cfg.Dispatch.WorkspaceRoot},
		{"projects.root", &cfg.Projects.Root},
		{"bosun.wake", &cfg.Bosun.Wake},
	}
	// A bare name is looked up on PATH, so only a path is expanded.
	if c := cfg.Playpen.Command; strings.ContainsRune(c, '/') || c == "~" {
		fields = append(fields, struct {
			name string
			p    *string
		}{"playpen.command", &cfg.Playpen.Command})
	}
	for _, f := range fields {
		v, err := expand(*f.p, home)
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		*f.p = v
	}
	if w := cfg.Bosun.Wake; w != "" && !filepath.IsAbs(w) {
		return fmt.Errorf("bosun.wake %q is not an absolute path", w)
	}
	if err := expandIdentities(cfg, home); err != nil {
		return err
	}
	for name, e := range cfg.Environment {
		if c := e.Command; strings.ContainsRune(c, '/') || c == "~" { // a bare name, as playpen.command
			v, err := expand(c, home)
			if err != nil {
				return fmt.Errorf("environment.%s.command: %w", name, err)
			}
			e.Command = v
		}
		v, err := expand(e.SSHKey, home)
		if err != nil {
			return fmt.Errorf("environment.%s.ssh_key: %w", name, err)
		}
		e.SSHKey = v
		cfg.Environment[name] = e
	}
	for name, h := range cfg.Harness {
		v, err := expand(h.TrustFile, home)
		if err != nil {
			return fmt.Errorf("harness.%s.trust_file: %w", name, err)
		}
		h.TrustFile = v
		for i, p := range h.SandboxToolchain {
			if v, err = expand(p, home); err != nil || v == "" {
				return fmt.Errorf("harness.%s.sandbox_toolchain: %q is not an absolute path", name, p)
			}
			h.SandboxToolchain[i] = v
		}
		cfg.Harness[name] = h
	}
	for _, owner := range slices.Sorted(maps.Keys(cfg.Projects.Wildcards)) {
		p := cfg.Projects.Wildcards[owner]
		v, err := expand(p.Path, home)
		if err != nil {
			return fmt.Errorf("projects.%s.path: %w", strconv.Quote(owner+"/*"), err)
		}
		p.Path = v
		cfg.Projects.Wildcards[owner] = p
	}
	for _, key := range slices.Sorted(maps.Keys(cfg.Projects.Repos)) {
		p := cfg.Projects.Repos[key]
		v, err := expand(p.Path, home)
		if err != nil {
			return fmt.Errorf("projects.%s.path: %w", strconv.Quote(key), err)
		}
		p.Path = v
		cfg.Projects.Repos[key] = p
	}
	return nil
}

func expand(p, home string) (string, error) { return projects.Expand(p, home) }

// wildcardOwner is the owner of key when key is an <owner>/* table's.
func wildcardOwner(key string) (string, bool) {
	owner, star, ok := strings.Cut(key, "/")
	return owner, ok && star == "*" && validOwner(owner)
}

// validRef reports whether key is owner/repo: two non-empty GitHub names joined by one slash.
func validRef(key string) bool {
	owner, repo, ok := strings.Cut(key, "/")
	return ok && validOwner(owner) && validRepo(repo)
}

// validOwner accepts letters, digits and hyphens.
func validOwner(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return !nameRune(r) })
}

// validRepo also accepts underscores and dots, but not the names "." and "..".
func validRepo(s string) bool {
	return s != "" && s != "." && s != ".." &&
		!strings.ContainsFunc(s, func(r rune) bool { return !nameRune(r) && r != '_' && r != '.' })
}

func nameRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-'
}
