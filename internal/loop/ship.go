package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/scanner"
	"time"

	"github.com/agent-sh/momentum/internal/measure"
	"github.com/agent-sh/momentum/internal/plain"
	"github.com/agent-sh/momentum/internal/store"
)

// Ship is the one way a change of the loop's goes in: a change package per case, built in an independent run clone
// and imported as a patch into the host clone, checked by a test that fails without the change and passes with
// it, proposed as a pull request with a rollback and a measurement plan, reviewed in a clean context, revised for
// what a review finds (three rounds at most), and landed only when the loop is live and the last review found
// nothing high or medium. Every step checks the authority again (Gate). A repository changes through a pull request.
// A configuration file (loop.config_targets, off by default) is never written: its change is advice, a proposal an
// agent applies by hand (proposeConfig).
type Ship struct {
	SourceLive     func(string) bool // nil means every recorded source is live
	InstalledRoots []string          // admitted host read directories for a build report's installed file
	Store          *store.Store
	Gate           Gate
	Sandbox        Sandbox
	Dir            string // the loop's directory: packages/<case>, host/<case> and work/<case> under it
	Live           bool
	Actor          string
	Now            func() time.Time
	// Identity is the git author and committer every commit of the loop's takes: the user's own, from his global
	// git configuration, never a repository's override or the environment's.
	Identity [2]string
	GH       string // the GitHub CLI
	// Env is what a check's test adds to the sandbox's own environment (a toolchain's settings); nothing of the
	// user's session.
	Env []string
	// Public makes a text the loop posts publishable (loop.Public: secrets scrubbed, mentions neutral).
	Public func(ctx context.Context, text string) (string, error)
	// BeforeCommit is a test hook for an edit after the proposal's gates.
	BeforeCommit func()
	// AfterPatchRead is a test hook after the one confined read.
	AfterPatchRead func()
	// Crash is a test hook at each write of a package's lifecycle transition (wrote): an error stops the step there.
	Crash func(point string) error
	// Log is where a step's problems that do not stop it go, scrubbed: the pass's log for the loop's builds, standard
	// error when nil.
	Log func(format string, args ...any)
	// ConfigTargets are the configuration files the loop may propose a change to (loop.config_targets): none by default.
	ConfigTargets ConfigTargets
	// Wait is a test hook for the pause between two reads of a commit's checks (landingCI): a timer when nil.
	Wait func(ctx context.Context, d time.Duration) error
	// ReplayStore is a scrubbed copy of the store a change to the loop's own detectors is replayed over before it
	// lands (selfReplay): the pass's store copy, while a pass runs. With none, such a change is a person's to land.
	ReplayStore string
}

// logf writes a problem that does not stop a step to the ship tool's log, scrubbed; nothing when it cannot be scrubbed.
func (s *Ship) logf(format string, args ...any) {
	clean, err := Redact(context.Background(), fmt.Sprintf(format, args...))
	if err != nil {
		return
	}
	if s.Log != nil {
		s.Log("%s", clean)
		return
	}
	fmt.Fprintln(os.Stderr, clean)
}

// Package states.
const (
	Prepared    = "prepared"
	Checked     = "checked"
	Proposed    = "proposed"
	Landing     = "landing"
	Revising    = "revising" // a review found something: back to its build, on the same branch and pull request
	Landed      = "landed"
	RollingBack = "rolling back"
	RolledBack  = "rolled back"
	Kept        = "kept"
	// Withdrawn is a proposal for a hand landing whose pull request was closed without merging: its case reopened,
	// and a new build prepares a new package.
	Withdrawn = "withdrawn"
)

// MaxRounds is how many review rounds a package gets: prs.md's three.
const MaxRounds = 3

// MaxClosedProposals bounds automatic retries of closed, unmerged requests.
const MaxClosedProposals = 2

// Package is a case's change: where it goes, what checks it, how it is measured and undone, and where it stands.
type Package struct {
	Case            string           `json:"case"`
	Generation      uint64           `json:"generation,omitempty"` // permanent identity of this package within the case
	Kind            string           `json:"kind"`                 // repo or config
	Repo            string           `json:"repo,omitempty"`
	Base            string           `json:"base,omitempty"`
	Branch          string           `json:"branch,omitempty"`
	Dir             string           `json:"dir"`                 // the repository's main checkout
	Work            string           `json:"work"`                // the run's build tree, never read by host steps
	Host            string           `json:"host"`                // host-only independent clone
	BaseCommit      string           `json:"base_commit"`         // immutable patch base
	WorkBase        string           `json:"work_base,omitempty"` // the run clone's one commit, of BaseCommit's tree
	PublishedHead   string           `json:"published_head,omitempty"`
	PendingHead     string           `json:"pending_head,omitempty"` // a publication attempted under its saved lease
	RefreshBase     bool             `json:"refresh_base,omitempty"`
	State           string           `json:"state"`
	Check           *Check           `json:"check,omitempty"`
	Plan            *Plan            `json:"plan,omitempty"`
	Rollback        string           `json:"rollback,omitempty"`
	Title           string           `json:"title,omitempty"`
	Body            string           `json:"body,omitempty"`
	Lesson          string           `json:"lesson,omitempty"`
	PR              string           `json:"pr,omitempty"`
	LandingHead     string           `json:"landing_head,omitempty"`
	Cleanup         string           `json:"cleanup,omitempty"`
	Head            string           `json:"head,omitempty"` // the commit proposed
	Reviews         []Review         `json:"reviews,omitempty"`
	ClosedProposals int              `json:"closed_proposals,omitempty"`
	Landed          []string         `json:"landed,omitempty"` // the commits that went in
	LandedAt        time.Time        `json:"landed_at,omitempty"`
	Undo            *RollbackJournal `json:"undo,omitempty"`
	Changed         []string         `json:"changed,omitempty"` // the paths the change touches
	// Hand names the changed paths the loop may not land itself (PathScope): the change is proposed for a person to
	// land by hand, and the loop never lands it.
	Hand []string `json:"hand,omitempty"`
	// Withdrew is the hand landing request a withdrawal closed, kept for the notes that point at it.
	Withdrew string    `json:"withdrew,omitempty"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
	// What the measure step found and did: the measurement that kept the change, the problem note it stands for
	// now (measure:CASE), the rollback it holds while the loop is not live, and its rollbacks that failed in a row.
	Result           *measure.Result  `json:"result,omitempty"`
	Problem          string           `json:"problem,omitempty"`
	Held             bool             `json:"held,omitempty"`
	Omitted          []string         `json:"omitted,omitempty"`
	WatchSources     []string         `json:"watch_sources,omitempty"`
	InstalledAt      time.Time        `json:"installed_at,omitzero"`
	InstalledHash    string           `json:"installed_hash,omitempty"`
	InstalledOK      bool             `json:"installed_ok,omitempty"`
	InstalledGo      bool             `json:"installed_go,omitempty"`  // the decision for this file was read from its Go build information
	InstalledWhy     string           `json:"installed_why,omitempty"` // and, when it is no, why
	WatchRecent      []measure.Counts `json:"watch_recent,omitempty"`  // last three completed watch windows
	CheckoutAt       time.Time        `json:"checkout_at,omitzero"`    // first observed checkout time, kept for an installed build
	ProposalAt       time.Time        `json:"proposal_at,omitzero"`    // boundary of the latest waiting proposal
	ReadUntil        time.Time        `json:"read_until,omitzero"`     // end of the window whose sources are behind
	ReadWait         time.Time        `json:"read_wait,omitzero"`      // first run waiting for a complete source read
	WatchWindow      int              `json:"watch_window,omitempty"`  // last completed window read since the close
	OutOfEffect      time.Time        `json:"out_of_effect,omitzero"`  // first run that found the measuring change absent
	RollbackFailures int              `json:"rollback_failures,omitempty"`
	RollbackProblem  string           `json:"rollback_problem,omitempty"` // cleaned cause of the last failed rollback
	// GuardFrom is when a guard's change first took effect: its exposure and its 30 days run from then,
	// whatever wait or restart came after. GuardSeq is the store's write sequence (store.Seq) the watch after a
	// guarded close has read to: each pass reads only the rows written or rewritten since. GuardAway are the
	// stretches its change was out of effect inside the watch, as the passes saw them: its exposure watched leaves
	// them out. GuardSeen is the last pass that saw its change in effect: a stretch out of effect starts there, since
	// the change may have gone out of effect any time after it, while no pass ran.
	GuardFrom time.Time      `json:"guard_from,omitzero"`
	GuardSeq  int64          `json:"guard_seq,omitempty"`
	GuardAway [][2]time.Time `json:"guard_away,omitempty"`
	GuardSeen time.Time      `json:"guard_seen,omitzero"`
	// ReachedAt is the first proved presence on the intended base, kept even
	// while a hand landing's recount is waiting. A commit date alone cannot prove it.
	ReachedAt time.Time `json:"reached_at,omitzero"`
	// A configuration package's file, home-relative, the hash of the content it was built on, and the hash of the
	// content its proposal leaves (configtarget.go).
	Target     string `json:"target,omitempty"`
	TargetBase string `json:"target_base,omitempty"`
	TargetNew  string `json:"target_new,omitempty"`
	// The case episode a package was made in; a configuration proposal's filing for an agent, when its note was last
	// raised for a long wait, and how many of the case's proposals its file's moves withdrew.
	Episode     int64     `json:"episode,omitempty"`
	Filed       time.Time `json:"filed,omitzero"`
	Raised      time.Time `json:"raised,omitzero"`
	GoneSince   time.Time `json:"gone_since,omitzero"` // the first pass that found an unfiled proposal's file gone
	Withdrawals int       `json:"withdrawals,omitempty"`
}

// RollbackJournal keeps the exact revert candidate before any remote write. A retry checks this head on the
// remote and finishes its receipt rather than reverting a second time.
type RollbackJournal struct {
	Head    string   `json:"head"`
	Commits []string `json:"commits"`
	Why     string   `json:"why"`
}

// Check is the evidence that a test discriminates the change: it fails on the code without the change (the
// test's own files kept) and passes with it, both run on what the change commits (its tree), not on the files
// beside it in the work tree.
type Check struct {
	Test         []string  `json:"test"`
	TestFiles    []string  `json:"test_files"`
	Before       Outcome   `json:"before"`
	After        Outcome   `json:"after"`
	Tree         string    `json:"tree"` // the tree it checked: an edit after it needs a new check
	At           time.Time `json:"at"`
	CommandInput string    `json:"command_input,omitempty"` // host-only execution data; Test is display text
	// Replay is what a change to the loop's own detectors does to the keys of the stored history (selfReplay).
	Replay *SelfReplay `json:"replay,omitempty"`
}

// Plan is how the change is measured: a signal over the store's events, counted in units of activity over
// the three windows before the gated window and one window after it is in effect (internal/measure).
type Plan struct {
	Sources    []string      `json:"sources,omitempty"` // signal and every source in the counted span
	Omitted    []string      `json:"omitted,omitempty"`
	Signal     Signal        `json:"signal"`
	Window     time.Duration `json:"window"`
	Units      string        `json:"units"`       // what it counts in: session hours, owner hours or machine hours
	Before     int           `json:"before"`      // the units the signal counted in the three windows before the gate
	BeforeBase int           `json:"before_base"` // the units of activity in it
	Gate       int           `json:"gate"`        // hits in the last window before the plan
	GateBase   int           `json:"gate_base"`   // activity in that window
	At         time.Time     `json:"at"`          // when it was counted: the gated window ends here
	// Installed is the built or installed file the machine runs (a binary, an installed configuration):
	// a recorded Go revision must hold the change; other files are checked by their hash and time.
	Installed string `json:"installed,omitempty"`
	// Guard, when set, makes the plan a guard rather than a measurement: the problem is too new or too rare for a
	// share to fall, or no recent event reaches it, and the watch asks only whether it comes back (guardPlan).
	Guard *Guard `json:"guard,omitempty"`
	// Replay, when set, makes the plan the check's detector replay rather than a count: the change is confined to
	// the loop's own detectors and its replay moved every stored event of the case's own signatures (replayPlan), so
	// the case's problem is the detector's keying, which no forward count of the signal measures. Its signal is the
	// build's, kept for the record and never counted; once the change is in effect the case closes as a detector fix.
	Replay bool `json:"replay,omitempty"`
}

// Guard is a plan's recurrence watch for a problem that has stopped (SPEC, Measurement, Guards): a watch, not a
// proof. It holds the incidents of its signal in the history the plan reads and the exposure they came in, which its
// report's P rests on, and the unit its exposure is narrowed to.
type Guard struct {
	Instead string    `json:"instead"` // why a measured plan could not stand
	Since   time.Time `json:"since"`   // the history's start: the span's, or past the incident the signal's source began with
	// Begun is where the proposal's count began (the span's start, or the signal's source's first event), and Anchored
	// whether it began at that first event, dropping the incident that holds it: the close counts again from there.
	Begun    time.Time     `json:"begun,omitzero"`
	Anchored bool          `json:"anchored,omitempty"`
	Gap      time.Duration `json:"gap"` // a longer quiet stretch between two events starts a new incident: measure.GuardGap
	// Units are the plan's, kept here: the plan's own are left empty in its JSON (Plan.MarshalJSON).
	Units string `json:"units,omitempty"`
	// Tools, Server and Cwds narrow its exposure to the hours in which the problem's unit was in use: of the units that
	// hold every event of its history, the one with the least exposure there (guardCandidates), named by Unit: a tool, a
	// set of tools, an MCP server (any of its tools), a directory, or one of those tool units within it (both apply).
	// Its JSON keeps one tool or directory as tool or cwd, as the builds before sets wrote and read it
	// (Guard.MarshalJSON).
	Unit      string   `json:"unit,omitempty"`
	Tools     []string `json:"-"`
	Server    string   `json:"server,omitempty"`
	Cwds      []string `json:"-"`
	Incidents int      `json:"incidents"` // in the history
	Exposure  int      `json:"exposure"`  // units of exposure in the history
}

// guardFields is a Guard without its JSON methods.
type guardFields Guard

// guardWire is a guard as its plan's JSON keeps it: a unit of one tool or directory as tool or cwd, as the builds
// before sets wrote and read it, so a guard of one reads the same in either; a set of more as tools or cwds.
type guardWire struct {
	guardFields
	Tool  string   `json:"tool,omitempty"`
	Cwd   string   `json:"cwd,omitempty"`
	Tools []string `json:"tools,omitempty"`
	Cwds  []string `json:"cwds,omitempty"`
}

// MarshalJSON writes a guard with its unit in the form guardWire keeps.
func (g Guard) MarshalJSON() ([]byte, error) {
	w := guardWire{guardFields: guardFields(g)}
	one := func(set []string) (string, []string) {
		if len(set) == 1 {
			return set[0], nil
		}
		return "", set
	}
	w.Tool, w.Tools = one(g.Tools)
	w.Cwd, w.Cwds = one(g.Cwds)
	return json.Marshal(w)
}

// UnmarshalJSON reads a guard back in either form of its unit.
func (g *Guard) UnmarshalJSON(raw []byte) error {
	var w guardWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return err
	}
	*g = Guard(w.guardFields)
	g.Tools, g.Cwds = w.Tools, w.Cwds
	if w.Tool != "" && len(g.Tools) == 0 {
		g.Tools = []string{w.Tool}
	}
	if w.Cwd != "" && len(g.Cwds) == 0 {
		g.Cwds = []string{w.Cwd}
	}
	return nil
}

// planFields is a Plan without its JSON methods.
type planFields Plan

// MarshalJSON keeps a guard's units in its guard and leaves the plan's own empty: a build from before guards reads a
// plan with no units as one to measure by hand, so it never measures a guard as a plan with an empty baseline.
func (p Plan) MarshalJSON() ([]byte, error) {
	f := planFields(p)
	if p.Guard != nil {
		g := *p.Guard
		g.Units, f.Units, f.Guard = p.Units, "", &g
	}
	return json.Marshal(f)
}

// UnmarshalJSON reads a plan back, a guard's units from its guard.
func (p *Plan) UnmarshalJSON(raw []byte) error {
	var f planFields
	if err := json.Unmarshal(raw, &f); err != nil {
		return err
	}
	if f.Guard != nil && f.Units == "" {
		f.Units = f.Guard.Units
	}
	*p = Plan(f)
	return nil
}

// Signal is a deterministic filter of the store's events: of a source and kinds, of a tool and a harness when
// named, whose summary holds every one of Match's texts (case blind). It counts the problem the case is about.
type Signal struct {
	Source  string   `json:"source"`
	Kinds   []string `json:"kinds"`
	Tool    string   `json:"tool,omitempty"`
	Harness string   `json:"harness,omitempty"`
	Match   []string `json:"match"`
}

// Finding is one finding of a review.
type Finding struct {
	Severity string `json:"severity"` // high, medium or low
	Where    string `json:"where"`
	Problem  string `json:"problem"`
	Fix      string `json:"fix"`
}

// Review is one round of the clean-context review.
type Review struct {
	Round    int       `json:"round"`
	High     int       `json:"high"`
	Medium   int       `json:"medium"`
	Low      int       `json:"low"`
	Findings []Finding `json:"findings,omitempty"`
	Head     string    `json:"head"`
	Comment  string    `json:"comment,omitempty"` // where it was posted
	Text     string    `json:"text"`
	At       time.Time `json:"at"`
}

func (s *Ship) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Ship) pkgDir(c string) string { return filepath.Join(s.Dir, "packages", c) }
func (s *Ship) workDir(c string) string {
	if p, ok, err := s.Load(c); err == nil && ok {
		return s.packageWork(p)
	}
	return filepath.Join(s.Dir, "work", c)
}

// Load reads a case's package; ok is false when it has none.
func (s *Ship) Load(caseID string) (Package, bool, error) {
	if caseID == "" || caseID != filepath.Base(caseID) || strings.HasPrefix(caseID, ".") {
		return Package{}, false, refused("%q is no case id", caseID)
	}
	raw, err := os.ReadFile(filepath.Join(s.pkgDir(caseID), "package.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return Package{}, false, nil
	}
	if err != nil {
		return Package{}, false, err
	}
	var p Package
	if err := json.Unmarshal(raw, &p); err != nil {
		return Package{}, false, fmt.Errorf("%s's package: %w", caseID, err)
	}
	return p, true, nil
}

func (s *Ship) save(p *Package) error {
	p.Updated = s.now()
	dir := s.pkgDir(p.Case)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return writeFileSafe(filepath.Join(dir, "package.json"), raw)
}

type shipCaseKey struct{}

func shipContext(ctx context.Context, id string) context.Context {
	return store.WithTextCleaner(context.WithValue(ctx, shipCaseKey{}, id), Redact)
}

func (s *Ship) authority(ctx context.Context, id string) error {
	c, err := s.Store.CaseByID(ctx, id)
	if err != nil {
		return err
	}
	if c.Into != "" {
		return refused("the assigned case was merged; no ship side effect is authorized")
	}
	return nil
}

func (s *Ship) assignedAuthority(ctx context.Context) error {
	if id, ok := ctx.Value(shipCaseKey{}).(string); ok {
		return s.authority(ctx, id)
	}
	return nil
}

func cleanedNote(ctx context.Context) context.Context {
	return store.WithTextCleaner(ctx, func(_ context.Context, text string) (string, error) { return text, nil })
}

func (s *Ship) saveAuthorized(ctx context.Context, p *Package) error {
	if err := s.authority(ctx, p.Case); err != nil {
		return err
	}
	if p.Cleanup != "" {
		clean, err := Redact(ctx, p.Cleanup)
		if err != nil {
			return err
		}
		p.Cleanup = clean
	}
	return s.save(p)
}

// working reads a case that a change may be built for: in testing, as the investigation left it.
func (s *Ship) working(ctx context.Context, caseID string) (store.Case, error) {
	c, err := s.Store.CaseByID(ctx, caseID)
	if err != nil {
		return store.Case{}, err
	}
	if c.Status != store.CaseTesting {
		return store.Case{}, refused("case %s is %s: a change is built only for a case in testing (a mechanism and a discriminating test on record)", c.ID, c.Status)
	}
	return c, nil
}

// public is a text as the loop may post it.
func (s *Ship) public(ctx context.Context, text string) (string, error) {
	if s.Public == nil {
		return Public(ctx, text)
	}
	return s.Public(ctx, text)
}

// Prepare creates a host-only clone and an independent run clone before any writable mount uses it. The host clone is
// made from origin's mirror, which Prepare fetches as a pass does (mirrorTip); a build passes its pass's own (prepare).
func (s *Ship) Prepare(ctx context.Context, caseID, repoDir string) (Package, error) {
	return s.prepare(ctx, caseID, repoDir, nil, true)
}

// prepare is Prepare from origin's branch as the mirror holds it (tip), or as Prepare fetches it into the mirror when
// tip is nil. The host clone is a local clone of the mirror, whose origin then names the checkout's origin, for the
// pushes a proposal and a landing make; nothing it holds came from the network itself. Prepare's fetch records in the
// mirror's record that it used the mirror now (recordSource), and Prepare holds the mirror's lock from that fetch until
// its package is saved: a pass's prune leaves a mirror whose lock is held, and one used within a week (pruneMirrors).
// A build's mirror is its pass's, which pruned before any build. A read of the proposal branch that goes through ends
// the notes of builds that waited for it (proposalNotePrefix).
//
// owner says the owner's prepare runs it (Prepare), which replaces no proposal (replaceable).
func (s *Ship) prepare(ctx context.Context, caseID, repoDir string, tip *repoTip, owner bool) (Package, error) {
	ctx = s.gitContext(shipContext(ctx, caseID))
	unlock, err := s.lock(ctx, caseID)
	if err != nil {
		return Package{}, err
	}
	defer unlock()
	c, err := s.working(ctx, caseID)
	if err != nil {
		return Package{}, err
	}
	if p, pending, err := s.resumeReplacement(ctx, c); pending {
		return p, err
	}
	old, had, err := s.Load(c.ID)
	if err != nil {
		return Package{}, err
	}
	if repoDir == "" {
		return Package{}, refused("prepare needs --repo, a host repository")
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return Package{}, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return Package{}, err
	}
	if under(abs, s.Dir) || under(real, s.Dir) || s.Sandbox.Cache != "" && under(real, s.Sandbox.Cache) {
		return Package{}, refused("prepare reads host repositories, never the loop's clones, run directories or writable caches")
	}
	abs = real
	t, err := s.Gate.Repository(ctx, abs)
	if err != nil {
		return Package{}, err
	}
	if prepare, err := mayPrepare(c, old, had, KindRepo, t.Repo, owner); err != nil {
		return old, err
	} else if !prepare {
		return old, refused("case %s has a package already (in %s)", c.ID, old.State)
	}
	generation, branch, host, work := s.packageLayout(c.ID, old)
	if err := s.authority(ctx, c.ID); err != nil {
		return Package{}, err
	}
	origin, err := gitOutput(ctx, t.Dir, "remote", "get-url", "origin")
	if err != nil {
		return Package{}, err
	}
	origin = strings.TrimSpace(origin)
	var mirrorLock *os.File // the mirror's lock, which Prepare's fetch took, until the package is saved
	release := func() {
		if mirrorLock != nil {
			mirrorLock.Close()
			mirrorLock = nil
		}
	}
	defer release()
	if tip == nil {
		got, lock, err := s.mirrorTip(ctx, t.Repo, t.Dir)
		if err != nil {
			return Package{}, err
		}
		tip, mirrorLock = &got, lock
	}
	if err := sameRepository(t.Repo, origin, *tip); err != nil {
		return Package{}, err
	}
	// The first publication may create only an absent ref. An existing ref is
	// never evidence that this new package published it.
	branch, err = s.freeProposalBranch(ctx, t.Repo, *tip, branch)
	if err != nil {
		return Package{}, err
	}
	for _, d := range []string{host, work} {
		if err := os.MkdirAll(filepath.Dir(d), 0700); err != nil {
			return Package{}, err
		}
		if err := removeAll(d); err != nil {
			return Package{}, err
		}
	}
	// a local clone of the mirror, the loop's own storage that usableMirror checked (a bare repository of plain files
	// whose configuration names no program), with the input pins: no network, no hook, no template
	if _, err := hostInputGit(ctx, "", "clone", "--quiet", "--no-local", "--no-checkout", "--template=", "--", tip.dir, host); err != nil {
		return Package{}, err
	}
	if _, err := s.git(ctx, host, "remote", "set-url", "origin", origin); err != nil {
		return Package{}, err
	}
	defaultBranch, base, err := s.mirrorBase(ctx, host, *tip, false)
	if err != nil {
		return Package{}, err
	}
	if _, err := s.git(ctx, host, "checkout", "--quiet", "-B", branch, base); err != nil {
		return Package{}, err
	}
	p := Package{Case: c.ID, Generation: generation, Episode: c.Episode, Kind: KindRepo, Repo: t.Repo, Base: defaultBranch, BaseCommit: base, Dir: t.Dir, Branch: branch,
		Work: work, Host: host, State: Prepared, Created: s.now()}
	if had && old.State == Withdrawn && old.Kind != KindConfig {
		// a closed hand landing proposal counts toward the case's two; a configuration proposal's withdrawals count
		// toward its own kind's (PrepareConfig)
		p.ClosedProposals = old.ClosedProposals
	}
	if err := s.freshRunClone(ctx, &p); err != nil {
		return Package{}, err
	}
	note, err := Redact(ctx, fmt.Sprintf("%s at %s", p.Repo, p.BaseCommit))
	if err != nil {
		return Package{}, err
	}
	// the old package, which ended (mayPrepare), is archived only once its replacement is ready: a preparation that
	// fails keeps it, and what it counts (a withdrawn package's closed proposals)
	release()
	return s.commitPreparation(ctx, c, old, had, p, note)
}

// freshRunClone is used only before a run starts. No later host operation inspects this clone. It is a build tree
// (writeBuildTree): one commit of the base commit's tree, never the host clone's history. It sets the package's
// WorkBase. The build scans the tree before it mounts it (buildPackage). A package whose tree's directory is gone (a
// run directory removed with its tree in it) gets its tree in the case's work directory.
func (s *Ship) freshRunClone(ctx context.Context, p *Package) error {
	if err := s.assignedAuthority(ctx); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Dir(p.Work)); errors.Is(err, fs.ErrNotExist) {
		p.Work = s.packageWork(*p)
		if err := os.MkdirAll(filepath.Dir(p.Work), 0o700); err != nil {
			return err
		}
	}
	if err := removeAll(p.Work); err != nil {
		return err
	}
	// Build the tree in host-only storage, before exposing it to a run.
	staging := filepath.Join(s.Dir, "host", "."+p.Case+"-build")
	if err := removeAll(staging); err != nil {
		return err
	}
	defer func() { _ = removeAll(staging) }()
	if err := CheckHostStorage(s.gitContext(ctx), p.Host); err != nil {
		return err
	}
	if err := CheckGitConfig(ctx, p.Host); err != nil {
		return err
	}
	if err := os.Mkdir(staging, 0700); err != nil {
		return err
	}
	base, err := writeBuildTree(ctx, p.Host, p.BaseCommit, staging)
	if err != nil {
		return err
	}
	// the reflog records this host's paths and generated identity; a run has no use for it
	if err := removeAll(filepath.Join(staging, ".git", "logs")); err != nil {
		return err
	}
	if err := os.Rename(staging, p.Work); err != nil {
		return err
	}
	p.WorkBase = base
	return nil
}

// buildBase readies the package's build tree before a build is mounted, at the default branch as origin's mirror holds
// it for the build's pass (tip), so a base the episode prepared earlier never pins an old tree. The host clone is
// refreshed from the mirror, never from the network (mirrorBase): the base is the pass's snapshot commit while the
// mirror's branch still holds it, so /ro/history, /ro/diffs and BASE show the same history; else, and for a change a
// landing found no longer rebases (RefreshBase), the mirror's tip. When that is the package's base, the tree is made
// again from it. When it moved, or for RefreshBase, the host clone is reset to it and the build reworks the change
// there: the cumulative patch stays in the package's data and reaches the run as previous.patch, and the old build
// tree is never read. The default branch is the one the mirror's record names origin's HEAD, so a branch origin
// renamed is followed, and the package's base branch with it. The mirror must hold the package's repository, the one
// its host clone's origin names (sameRepository). A failure here is the build's own, but for the gate's refusals
// (Gate.Repository: the repository in use, its scope check, the configuration's policy), which hold the build for the
// pass as they hold a preparation; a build waits for its base only on a mirror with no usable fetch, before it starts
// (mirrorHold).
func (s *Ship) buildBase(ctx context.Context, p Package, tip repoTip) (Package, error) {
	if p.RefreshBase && roundsUsed(p) {
		return p, refused("review rounds used; the change waits for a person")
	}
	t, err := s.Gate.Repository(ctx, p.Dir)
	if err != nil {
		return p, err
	}
	origin, err := s.git(ctx, p.Host, "config", "--get", "remote.origin.url")
	if err != nil {
		return p, err
	}
	if !strings.EqualFold(t.Repo, p.Repo) {
		return p, refused("the case's repository changed after preparation")
	}
	if err := sameRepository(p.Repo, strings.TrimSpace(origin), tip); err != nil {
		return p, err
	}
	branch, target, err := s.mirrorBase(ctx, p.Host, tip, p.RefreshBase)
	if err != nil {
		return p, err
	}
	p.Base = branch // the caller saves it with the build tree
	moved := target != p.BaseCommit || p.RefreshBase
	if moved {
		if roundsUsed(p) {
			return p, refused("review rounds used; the change waits for a person")
		}
		p.BaseCommit = target
		if _, err := s.git(ctx, p.Host, "reset", "--hard", p.BaseCommit); err != nil {
			return p, err
		}
		p.Check, p.Head, p.RefreshBase, p.State = nil, "", false, Prepared
	}
	if err := s.freshRunClone(ctx, &p); err != nil || !moved {
		return p, err
	}
	err = s.saveAuthorized(ctx, &p)
	return p, err
}

// testFileRe are the names a test file has in the languages the owned repositories use.
var testFileRe = regexp.MustCompile(`(_test\.go|\.test\.[cm]?[jt]sx?|\.spec\.[cm]?[jt]sx?|(^|/)test_[^/]*\.py|_test\.py|(^|/)tests?/.*|\.bats)$`)

// Check runs the case's test twice in the sandbox, each time in a tree of the change's commit as it would be (no
// ignored file of the work tree in it): the default branch with only the test's own files of the change (it must
// fail), and the change (it must pass). The test's files are those the change touches that are named as tests, or
// the ones named. A check that does not come out so is recorded as it came out, and the package stays unchecked.
func (s *Ship) Check(ctx context.Context, caseID, test string, testFiles []string, patch ...Patch) (pkg Package, stepErr error) {
	return s.check(ctx, caseID, testCommand{text: test}, testFiles, patch...)
}

// CheckArgs is Check for a test command given as its program and arguments, as a build report gives it: the words
// run as they are, without a shell.
func (s *Ship) CheckArgs(ctx context.Context, caseID string, args []string, testFiles []string, patch ...Patch) (Package, error) {
	return s.check(ctx, caseID, testCommand{args: args, given: true}, testFiles, patch...)
}

// testCommand is a check's command: the owner's text, split as a shell splits plain and quoted words, or a build
// report's words.
type testCommand struct {
	text  string
	args  []string
	given bool
}

func (c testCommand) words() ([]string, error) {
	if c.given {
		return Argv(c.args)
	}
	return Words(c.text)
}

// display is the command as the package shows it, cleaned word by word.
func (c testCommand) display(ctx context.Context) ([]string, error) {
	if !c.given {
		text, err := Redact(ctx, c.text)
		if err != nil {
			return nil, err
		}
		return commandWords(text, false)
	}
	return RedactAll(ctx, c.args)
}

func (s *Ship) check(ctx context.Context, caseID string, test testCommand, testFiles []string, patch ...Patch) (pkg Package, stepErr error) {
	ctx = s.gitContext(shipContext(ctx, caseID))
	unlock, err := s.lock(ctx, caseID)
	if err != nil {
		return Package{}, err
	}
	defer unlock()
	if _, err := s.working(ctx, caseID); err != nil {
		return Package{}, err
	}
	p, ok, err := s.Load(caseID)
	if err != nil {
		return Package{}, err
	}
	if !ok || (p.State != Prepared && p.State != Checked && p.State != Revising) {
		return p, refused("case %s has no package to check (prepare it first; a proposed one is reviewed, not checked again)", caseID)
	}
	if p.Host == "" || p.BaseCommit == "" {
		return p, errNoHostClone // `ship check` reaches it; a build fails at build prepare first (buildBase)
	}
	if err := s.packageAuthority(ctx, p); err != nil {
		return p, err
	}
	words, err := test.words()
	if err != nil {
		return p, err
	}
	if err := s.Sandbox.resolve(words[0]); err != nil {
		return p, err
	}
	tree, paths, err := s.applyPatch(ctx, p, patch)
	if err != nil {
		return p, err
	}
	if len(paths) == 0 {
		return p, refused("the patch is empty: produce a cumulative diff against %s", p.BaseCommit)
	}
	var hand []string
	if p.Kind != KindConfig {
		if hand, err = PathScope(Target{Repo: p.Repo}, paths); err != nil {
			return p, err
		}
		if hand, err = s.selfScope(ctx, p, p.BaseCommit, tree, paths, hand); err != nil {
			return p, err
		}
		if err := handStays(p, hand); err != nil {
			return p, err
		}
	}
	if len(testFiles) == 0 {
		for _, c := range paths {
			if p.Kind == KindConfig && strings.HasPrefix(c, "tests/") || p.Kind != KindConfig && testFileRe.MatchString(c) {
				testFiles = append(testFiles, c)
			}
		}
	}
	if len(testFiles) == 0 {
		return p, refused("the change holds no test file (by its name, or --test-files): a change ships with a test that fails without it")
	}
	for _, f := range testFiles {
		if !slices.Contains(paths, f) {
			return p, refused("%s is not a file the change touches", f)
		}
	}
	if p.Kind == KindConfig {
		if err := s.checkConfigChange(ctx, p, tree, paths, testFiles); err != nil {
			return p, err
		}
	}
	before, err := s.export(ctx, p, "before", p.BaseCommit)
	if err != nil {
		return p, err
	}
	exports := []string{before}
	cleanup := func() error {
		pending := exports
		exports = nil
		var err error
		for _, dir := range pending {
			err = errors.Join(err, s.unexport(p, dir))
		}
		return err
	}
	defer func() { stepErr = errors.Join(stepErr, cleanup()) }()
	for _, f := range testFiles {
		b, err := s.git(ctx, p.Host, "show", tree+":"+f)
		if err != nil {
			return p, err
		}
		entry, err := s.git(ctx, p.Host, "ls-tree", tree, "--", f)
		if err != nil {
			return p, err
		}
		mode := os.FileMode(0o644)
		switch fields := strings.Fields(entry); {
		case len(fields) < 3 || fields[1] != "blob":
			return p, refused("test file is not a regular blob: %s", f)
		case fields[0] == "100755":
			mode = 0o755
		case fields[0] != "100644":
			return p, refused("test file has no accepted mode: %s", f)
		}
		if err := writeTest(before, f, []byte(b), mode); err != nil {
			return p, err
		}
	}
	after, err := s.export(ctx, p, "after", tree)
	if err != nil {
		return p, err
	}
	exports = append(exports, after)
	b, err := s.Sandbox.Run(ctx, before, words, s.Env)
	if err != nil {
		return p, err
	}
	if err := s.authority(ctx, caseID); err != nil {
		return p, err
	}
	a, err := s.Sandbox.Run(ctx, after, words, s.Env)
	if err != nil {
		return p, err
	}
	var replay *SelfReplay
	if b.Exit != 0 && a.Exit == 0 && p.Kind != KindConfig {
		if err := s.selfSuite(ctx, p, tree, paths); err != nil {
			return p, err
		}
		if replay, err = s.selfReplay(ctx, p, tree, paths, hand); err != nil {
			return p, err
		}
	}
	if err := cleanup(); err != nil {
		return p, err
	}
	// Execute the original words. Persist only their cleaned display form.
	display, err := test.display(ctx)
	if err != nil {
		return p, err
	}
	note, err := Redact(ctx, fmt.Sprintf("%s: fails without the change (exit %d), passes with it", strings.Join(words, " "), b.Exit))
	if err != nil {
		return p, err
	}
	if err := s.authority(ctx, caseID); err != nil {
		return p, err
	}
	const commandInput = "test-command.json"
	ck := &Check{Test: display, TestFiles: testFiles, Before: b, After: a, Tree: tree, At: s.now(), CommandInput: commandInput, Replay: replay}
	if replay != nil {
		note += "; " + replay.Summary()
	}
	if err := writeJSON(filepath.Join(s.pkgDir(caseID), commandInput), checkCommand{Tree: tree, Args: words}); err != nil {
		return p, err
	}
	if err := writeJSON(filepath.Join(s.pkgDir(caseID), "check.json"), ck); err != nil {
		return p, err
	}
	switch {
	case b.Exit == 0:
		return p, refused("the test passes without the change too (exit 0 on the base with the test's files): it does not discriminate the change; the check is in check.json")
	case a.Exit != 0:
		return p, refused("the test fails with the change (exit %d): the change does not pass its own test; the check is in check.json", a.Exit)
	}
	p.Check, p.State, p.Changed, p.Hand = ck, Checked, paths, hand
	if err := s.keepPatch(p); err != nil {
		return p, err
	}
	if err := s.saveAuthorized(ctx, &p); err != nil {
		return p, err
	}
	return p, s.Store.CaseNote(cleanedNote(ctx), caseID, "checked", note, s.Actor)
}

// Proposal is what a change is proposed with.
type Proposal struct {
	Installed                     string // built or installed file the machine runs
	Title, Body, Rollback, Lesson string
	Signal                        Signal
	Window                        time.Duration
}

// MinSignal is the least the measurement's signal must count over the window before the change: below it, no
// window could show the change helped.
const MinSignal = measure.MinBefore

// Propose makes the checked change a proposal: it checks the measurement plan against the case's own evidence,
// commits the change as the user, checks the gate on the committed tree, pushes the branch and opens its pull
// request, or, for a revision after a review, updates the one it has. The change must be the one the check passed.
// A proposal that failed after its commit is taken up again where it stopped.
func (s *Ship) Propose(ctx context.Context, caseID string, pr Proposal, patch ...Patch) (Package, error) {
	ctx = s.gitContext(shipContext(ctx, caseID))
	unlock, err := s.lock(ctx, caseID)
	if err != nil {
		return Package{}, err
	}
	defer unlock()
	c, err := s.working(ctx, caseID)
	if err != nil {
		return Package{}, err
	}
	p, ok, err := s.Load(caseID)
	if err != nil {
		return Package{}, err
	}
	if !ok || p.State != Checked || p.Check == nil {
		return p, refused("case %s has no checked package: a change is proposed only after its check passed", caseID)
	}
	if err := s.currentProposal(ctx, c, p); err != nil {
		return p, err
	}
	tree, paths, err := s.applyPatch(ctx, p, patch)
	if err != nil {
		return p, err
	}
	if tree != p.Check.Tree {
		return p, refused("the change differs from the one the check passed: check it again")
	}
	parent, err := s.git(ctx, p.Host, "rev-parse", firstOf(p.Head, p.BaseCommit))
	if err != nil {
		return p, err
	}
	parent = strings.TrimSpace(parent)
	var hand []string
	if p.Kind == KindConfig {
		if err := s.checkConfigChange(ctx, p, tree, paths, p.Check.TestFiles); err != nil {
			return p, err
		}
		if pr.Installed != "" {
			return p, refused("a configuration change is in effect in its own file: it names no installed file")
		}
	} else if hand, err = PathScope(Target{Repo: p.Repo}, paths); err != nil {
		return p, err
	} else if hand, err = s.selfScope(ctx, p, p.BaseCommit, tree, paths, hand); err != nil {
		return p, err
	} else if err := handStays(p, hand); err != nil {
		return p, err
	}
	p.Hand = hand
	switch {
	case strings.TrimSpace(pr.Title) == "" || strings.TrimSpace(pr.Body) == "":
		return p, refused("a proposal needs a title and a body (what changes, why, the evidence, the prior art)")
	case strings.TrimSpace(pr.Rollback) == "":
		return p, refused("a proposal needs its rollback: how the change is undone")
	}
	var plan Plan
	replay, err := s.replayPlan(ctx, c, p, pr, s.now())
	if err != nil {
		return p, err
	}
	if p.Kind == KindConfig {
		if plan, err = configPlan(pr.Signal, pr.Window, s.now()); err != nil {
			return p, err
		}
	} else if replay != nil {
		plan = *replay
	} else if plan, err = s.validPlan(ctx, c, pr.Signal, pr.Window, pr.Installed, s.now()); err != nil {
		var wait *waitingPlan
		if errors.As(err, &wait) {
			if waitErr := s.waitProposal(ctx, &p, plan, wait); waitErr != nil {
				return p, waitErr
			}
		}
		return p, err
	}
	p.ProposalAt = time.Time{}
	if !p.ReadWait.IsZero() {
		p.ReadWait, p.ReadUntil = time.Time{}, time.Time{}
		s.runner().resolve(ctx, &p)
	}
	if replay == nil { // a replay plan counts no signal: a detector fix may rewrite the words its detector keys
		if err := s.editsSignal(ctx, p, pr.Signal); err != nil {
			return p, err
		}
	}
	title, err := s.public(ctx, strings.TrimSpace(pr.Title))
	if err != nil {
		return p, err
	}
	body, err := s.public(ctx, strings.TrimSpace(pr.Body))
	if err != nil {
		return p, err
	}
	private := true // a configuration change never leaves the machine
	if p.Kind != KindConfig {
		if private, err = s.repositoryPrivate(ctx, p); err != nil {
			return p, err
		}
	}
	commitTitle, commitBody := title, body
	if !private {
		commitTitle = fmt.Sprintf("Change for case %s", p.Case)
		commitBody = fmt.Sprintf("Base: %s\nChecked tree: %s", p.BaseCommit, tree)
	}
	p.Plan, p.Rollback, p.Title, p.Body, p.Lesson, p.Changed = &plan, pr.Rollback,
		title, body, pr.Lesson, paths
	for _, field := range []*string{&p.Rollback, &p.Lesson} {
		*field, err = Redact(ctx, *field)
		if err != nil {
			return p, err
		}
	}
	p.Lesson = lessonLine(p.Lesson) // a redaction marker can make it longer than the report's check allowed
	// A review cannot be satisfied by a new commit with the same tree.
	if n := len(p.Reviews); n > 0 {
		reviewed, err := s.git(ctx, p.Host, "rev-parse", p.Reviews[n-1].Head+"^{tree}")
		if err != nil {
			return p, err
		}
		if strings.TrimSpace(reviewed) == tree {
			return p, refused("the revision changes nothing of the tree the review read")
		}
	}
	if got, err := s.git(ctx, p.Host, "rev-parse", parent+"^{tree}"); err != nil || strings.TrimSpace(got) != tree {
		if s.BeforeCommit != nil {
			s.BeforeCommit()
		}
		if err := s.commitTree(ctx, p, tree, parent, fmt.Sprintf("%s\n\n%s\n\nCase %s.", commitTitle, wrap(commitBody), c.ID)); err != nil {
			return p, err
		}
	} else {
		if _, err := s.git(ctx, p.Host, "update-ref", "refs/heads/"+p.Branch, parent); err != nil {
			return p, err
		}
	}
	head, err := s.git(ctx, p.Host, "rev-parse", "HEAD")
	if err != nil {
		return p, err
	}
	p.Head = strings.TrimSpace(head)
	committedTree, err := s.git(ctx, p.Host, "rev-parse", p.Head+"^{tree}")
	if err != nil || strings.TrimSpace(committedTree) != tree {
		return p, refused("the commit is not the checked tree")
	}
	if n := len(p.Reviews); n > 0 && p.Reviews[n-1].Head == p.Head {
		return p, refused("the revision changes nothing of the commit the review read: change what its findings name")
	}
	if err := s.keepPatch(p); err != nil {
		return p, err
	}
	if err := s.saveAuthorized(ctx, &p); err != nil {
		return p, err
	}
	if p.Kind == KindConfig {
		return p, s.proposeConfig(ctx, c, &p, title, plan)
	}
	if _, err := s.Gate.Repository(ctx, p.Dir); err != nil {
		return p, err
	}
	if current, err := s.working(ctx, p.Case); err != nil {
		return p, err
	} else if err := s.currentProposal(ctx, current, p); err != nil {
		return p, err
	}
	if err := s.publish(ctx, &p, p.Head); err != nil {
		return p, err
	}
	text, err := s.public(ctx, s.packageText(c, p))
	if err != nil {
		return p, err
	}
	private, err = s.repositoryPrivate(ctx, p)
	if err != nil {
		return p, err
	}
	postTitle, postBody := title, body+"\n\n"+text
	if !private {
		postTitle = fmt.Sprintf("Change for case %s", p.Case)
		postBody, err = s.hostPackageText(ctx, c, p)
		if err != nil {
			return p, err
		}
	}
	var labels []string
	if len(p.Hand) > 0 {
		// a proposal for a hand landing says so first, and carries its label, so a reader of the pull request list
		// knows the loop will not land it
		postBody = HandLine + "\n\n" + postBody
		if _, err := s.gh(ctx, p.Host, "label", "create", HandLabel, "--repo", p.Repo, "--force", "--color", "FBCA04",
			"--description", "A change momentum's loop checked and reviews but never lands: land it by hand or close it"); err != nil {
			return p, err
		}
		labels = []string{"--label", HandLabel}
	}
	edits := addLabels(labels)
	if p.PR != "" && len(p.Hand) == 0 {
		raw, err := s.gh(ctx, p.Host, "pr", "view", p.PR, "--repo", p.Repo, "--json", "labels")
		if err != nil {
			return p, err
		}
		var existing struct {
			Labels []struct {
				Name string `json:"name"`
			} `json:"labels"`
		}
		if err := json.Unmarshal([]byte(raw), &existing); err != nil {
			return p, err
		}
		for _, label := range existing.Labels {
			if label.Name == HandLabel {
				edits = append(edits, "--remove-label", HandLabel)
				break
			}
		}
	}
	if p.PR == "" {
		if err := s.saveAuthorized(ctx, &p); err != nil {
			return p, err
		}
		// Creation can succeed while its response is lost. Match the package's exact branch, base and commit
		// before issuing another create. A closed request does not reclaim a new proposal.
		list, err := s.gh(ctx, p.Host, "pr", "list", "--repo", p.Repo, "--head", p.Branch, "--base", p.Base, "--state", "all",
			"--json", "number,url,headRefOid,state")
		if err != nil {
			return p, err
		}
		var prs []struct {
			Number int    `json:"number"`
			URL    string `json:"url"`
			Head   string `json:"headRefOid"`
			State  string `json:"state"`
		}
		if err := json.Unmarshal([]byte(list), &prs); err != nil {
			return p, fmt.Errorf("read existing pull requests: %w", err)
		}
		for _, pr := range prs {
			if pr.State != "CLOSED" && pr.Head == p.Head && pr.Number > 0 && pr.URL != "" {
				if p.PR != "" {
					return p, refused("multiple pull requests match the package's commit")
				}
				p.PR = pr.URL
			}
		}
		if p.PR == "" {
			url, err := s.gh(ctx, p.Host, append([]string{"pr", "create", "--repo", p.Repo, "--base", p.Base, "--head", p.Branch, "--title", postTitle, "--body", postBody}, labels...)...)
			if err != nil {
				return p, err
			}
			p.PR = strings.TrimSpace(lastOf(strings.Split(strings.TrimSpace(url), "\n")))
			// the request is the package's from its creation: saved before anything else can stop the step
			if err := s.saveAuthorized(ctx, &p); err != nil {
				return p, err
			}
		}
	} else if _, err := s.gh(ctx, p.Host, append([]string{"pr", "edit", p.PR, "--repo", p.Repo, "--title", postTitle, "--body", postBody},
		edits...)...); err != nil {
		s.saveAuthorized(ctx, &p)
		return p, err
	}
	p.State = Proposed
	line := fmt.Sprintf("%s %s; measured in %s: %d of %d in the baseline; gate %d of %d", p.PR, title, plan.Units, plan.Before, plan.BeforeBase, plan.Gate, plan.GateBase)
	if plan.Replay {
		line = fmt.Sprintf("%s %s; judged by its detector replay, not counted (%s); it closes as a detector fix once in effect", p.PR, title, p.Check.Replay.Summary())
	} else if g := plan.Guard; g != nil {
		line = fmt.Sprintf("%s %s; guarded in %s: %d incidents in %d of exposure; it watches %s for a recurrence; a problem that stopped by itself shows the same",
			p.PR, title, plan.Units, g.Incidents, g.Exposure, days(guardRetention))
	}
	note, err := Redact(ctx, line)
	if err != nil {
		return p, err
	}
	if err := s.saveAuthorized(ctx, &p); err != nil {
		return p, err
	}
	if err := s.Store.CaseNote(cleanedNote(ctx), caseID, "proposed", note, s.Actor); err != nil {
		return p, err
	}
	if len(p.Hand) > 0 {
		return p, s.handProposed(ctx, c, p)
	}
	return p, nil
}

// editsSignal refuses a change that edits the texts its own measurement counts: a change of words that only stops
// the signal from matching would measure as a fix. It also reads neighboring
// literals, since a removed fragment can belong to a split signal.
func (s *Ship) editsSignal(ctx context.Context, p Package, sig Signal) error {
	// Git's maximum context includes the whole old file, even when only one
	// fragment changes. The host's normal output bound still applies.
	diff, err := s.git(ctx, p.Host, "diff", "--no-renames", "--no-ext-diff", "--no-textconv", "--text", "-U2147483647", p.BaseCommit, p.Check.Tree)
	if err != nil {
		return err
	}
	var removed []string
	var old []string
	var changed []bool
	flush := func() {
		removed = append(removed, changedLiterals(old, changed)...)
		old, changed = nil, nil
	}
	inHunk := false
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			flush()
			inHunk = false
		case strings.HasPrefix(l, "@@"):
			flush()
			inHunk = true
		case inHunk && strings.HasPrefix(l, "-"):
			removed = append(removed, strings.ToLower(l[1:]))
			old, changed = append(old, l[1:]), append(changed, true)
		case inHunk && strings.HasPrefix(l, " "):
			old, changed = append(old, l[1:]), append(changed, false)
		}
	}
	flush()
	for _, m := range sig.Match {
		m = strings.ToLower(m)
		for _, l := range removed {
			if strings.Contains(l, m) {
				return refused("the change edits %q, a text its measurement counts: measure what the agents do, not the words the change rewrites", m)
			}
		}
	}
	return nil
}

// changedLiterals joins adjacent quoted literals, with an optional + between
// them. It returns only sequences with an edited literal or joining operator.
// This is a source-text guard, not evaluation of arbitrary program expressions.
func changedLiterals(lines []string, changed []bool) []string {
	var scan scanner.Scanner
	scan.Init(strings.NewReader(strings.Join(lines, "\n")))
	scan.Mode = scanner.ScanStrings | scanner.ScanRawStrings | scanner.ScanComments | scanner.SkipComments
	scan.Error = func(*scanner.Scanner, string) {} // arbitrary repository text is not necessarily Go
	var joined strings.Builder
	var out []string
	touched := false
	flush := func() {
		if touched {
			out = append(out, strings.ToLower(joined.String()))
		}
		joined.Reset()
		touched = false
	}
	mark := func(first, last int) {
		for line := first; line <= last && line <= len(changed); line++ {
			if line > 0 && changed[line-1] {
				touched = true
			}
		}
	}
	for token := scan.Scan(); token != scanner.EOF; token = scan.Scan() {
		switch token {
		case scanner.String, scanner.RawString:
			text, err := strconv.Unquote(scan.TokenText())
			if err != nil {
				flush()
				continue
			}
			joined.WriteString(text)
			mark(scan.Position.Line, scan.Pos().Line)
		case '+':
			if joined.Len() > 0 {
				mark(scan.Position.Line, scan.Position.Line)
			}
		default:
			flush()
		}
	}
	flush()
	return out
}

// Reviewed records a round of the clean-context review on the proposed head: its findings, counted by severity
// from the findings themselves, and where it was posted. A review that finds something high or medium sends the
// package back to its build (revising), until its rounds are used.
func (s *Ship) Reviewed(ctx context.Context, caseID string, r Review) (Package, error) {
	ctx = s.gitContext(shipContext(ctx, caseID))
	unlock, err := s.lock(ctx, caseID)
	if err != nil {
		return Package{}, err
	}
	defer unlock()
	p, ok, err := s.Load(caseID)
	if err != nil {
		return Package{}, err
	}
	if !ok || p.State != Proposed {
		return p, refused("case %s has no proposed package to review", caseID)
	}
	if r.Head == "" {
		return p, refused("the review head differs from the proposed head")
	}
	if r.Head != p.Head {
		// the package moved on while the review ran: no fault of the reviewer's, and the next pass reviews the new head
		return p, &shipHold{err: refused("the review head differs from the proposed head")}
	}
	if len(p.Reviews) >= MaxRounds {
		return p, refused("review rounds used; the change waits for a person")
	}
	for _, previous := range p.Reviews {
		if previous.Head == p.Head {
			return p, refused("this head has already been reviewed")
		}
	}
	if strings.TrimSpace(r.Text) == "" {
		return p, refused("a review needs a nonempty summary")
	}
	// Persist only cleaned model text. Posting later must not be the first scrub.
	clean, err := Redact(ctx, r.Text)
	if err != nil {
		return p, err
	}
	r.Text = clean
	r.Findings = append([]Finding(nil), r.Findings...)
	for i := range r.Findings {
		for _, field := range []*string{&r.Findings[i].Where, &r.Findings[i].Problem, &r.Findings[i].Fix} {
			clean, err := Redact(ctx, *field)
			if err != nil {
				return p, err
			}
			*field = clean
		}
	}
	if len(r.Findings) > 0 || (r.High == 0 && r.Medium == 0 && r.Low == 0) {
		h, m, l, err := countFindings(r.Findings)
		if err != nil {
			return p, err
		}
		if (r.High != 0 || r.Medium != 0 || r.Low != 0) && (h != r.High || m != r.Medium || l != r.Low) {
			return p, refused("the review counts %d high, %d medium, %d low, and its findings %d, %d, %d: the counts are the findings'",
				r.High, r.Medium, r.Low, h, m, l)
		}
		r.High, r.Medium, r.Low = h, m, l
	}
	r.Round, r.At = len(p.Reviews)+1, s.now()
	note, err := Redact(ctx, fmt.Sprintf("round %d: %d high, %d medium, %d low %s", r.Round, r.High, r.Medium, r.Low, r.Comment))
	if err != nil {
		return p, err
	}
	p.Reviews = append(p.Reviews, r)
	if r.Comment != "" && (r.High > 0 || r.Medium > 0) && len(p.Reviews) < MaxRounds {
		p.State = Revising
	}
	if err := s.saveAuthorized(ctx, &p); err != nil {
		return p, err
	}
	return p, s.Store.CaseNote(cleanedNote(ctx), caseID, "reviewed", note, s.Actor)
}

func countFindings(fs []Finding) (h, m, l int, err error) {
	for _, f := range fs {
		switch strings.ToLower(f.Severity) {
		case "high":
			h++
		case "medium":
			m++
		case "low":
			l++
		default:
			return 0, 0, 0, refused("a finding of severity %q: high, medium or low", f.Severity)
		}
	}
	return h, m, l, nil
}

// Clean reports whether a package's last review found nothing high or medium on the commit it proposes now, and
// was posted on its pull request.
func (p Package) Clean() bool {
	if len(p.Reviews) == 0 {
		return false
	}
	r := p.Reviews[len(p.Reviews)-1]
	return r.High == 0 && r.Medium == 0 && r.Head == p.Head && r.Comment != ""
}

// Land puts a proposed change in: only when the loop is live, its last review is clean on the work tree's head,
// and the gate allows the repository again. Its branch is rebased on the default branch, checked again on its
// tree, pushed to its pull request when the rebase moved it, and pushed to the default branch as a fast-forward by
// the user's own identity (prs.md), so GitHub marks the pull request merged. The case is then deployed.
func (s *Ship) Land(ctx context.Context, caseID string) (Package, error) {
	ctx = s.gitContext(shipContext(ctx, caseID))
	unlock, err := s.lock(ctx, caseID)
	if err != nil {
		return Package{}, err
	}
	defer unlock()
	p, ok, err := s.Load(caseID)
	if err == nil && ok && p.Kind == KindConfig {
		return p, refused("case %s's change is a configuration proposal: an agent applies it by hand, and the loop never writes %s", caseID, p.Target)
	}
	if err == nil && ok && p.State == Landing && len(p.Hand) == 0 {
		if err := s.landPaths(ctx, p, p.BaseCommit, p.Head); err != nil {
			return p, err
		}
		if !s.Live {
			return p, refused("the loop is not live")
		}
		// a landing resumed after a crash is still a landing of a case in testing, as a new one is
		if _, err := s.working(ctx, caseID); err != nil {
			return p, err
		}
		// Restore only this package's interrupted operation before the clean-tree scope check.
		_, _ = s.git(ctx, p.Host, "rebase", "--abort")
		if _, err := s.git(ctx, p.Host, "reset", "--hard", p.Head); err != nil {
			return p, err
		}
		if _, err := s.Gate.Repository(ctx, p.Dir); err != nil {
			return p, err
		}
		if _, err := s.git(ctx, p.Host, "fetch", "--quiet", "origin", p.Base); err != nil {
			return p, err
		}
		if p.LandingHead != "" {
			if _, err := s.git(ctx, p.Host, "merge-base", "--is-ancestor", p.LandingHead, "origin/"+p.Base); err == nil {
				return s.finishLanding(ctx, p)
			}
			// A lost publication response can leave the remote on this exact head.
			// Keep and reconcile it before another rebase can produce a different one.
			if p.PublishedHead != p.LandingHead {
				if err := s.publish(ctx, &p, p.LandingHead); err != nil {
					return p, err
				}
			}
			_, relationErr := s.git(ctx, p.Host, "merge-base", "--is-ancestor", "origin/"+p.Base, p.LandingHead)
			var exit *exec.ExitError
			if relationErr != nil && (!errors.As(relationErr, &exit) || exit.ExitCode() != 1) {
				return p, relationErr // an uncertain read must retain the journal
			}
			if relationErr == nil {
				// the head that reaches the base passes the repository's CI first, as in a landing that was not cut
				// (it does not wait for a CI that still runs: the next landing reads again)
				if _, err := s.landingCI(ctx, &p, caseID, p.LandingHead, false); err != nil {
					return p, err
				}
				if err := s.openPR(ctx, p); err != nil {
					if errors.Is(err, errPRClosed) {
						return s.closedProposal(ctx, p)
					}
					return p, err
				}
				if _, err := s.push(ctx, p, p.Host, "--no-verify", "origin", p.LandingHead+":refs/heads/"+p.Base); err != nil {
					return p, refused("the journaled push to %s did not go as a fast-forward: %v", p.Base, err)
				}
				return s.finishLanding(ctx, p)
			}
			// Publication is known, but the default branch moved. Its receipt
			// now leases the next checked rebase; the reviewed head stays p.Head.
		}
		if _, err := s.git(ctx, p.Host, "reset", "--hard", p.Head); err != nil {
			return p, err
		}
		p.State, p.LandingHead = Proposed, ""
		if err := s.saveAuthorized(ctx, &p); err != nil {
			return p, err
		}
	}
	var pathErr error
	if err == nil && ok && p.State == Proposed && len(p.Hand) == 0 {
		pathErr = s.landPaths(ctx, p, p.BaseCommit, p.Head)
	}
	switch {
	case err != nil:
		return Package{}, err
	case !ok || p.State != Proposed:
		return p, refused("case %s has no proposed package to land", caseID)
	case len(p.Hand) > 0:
		return p, refused("case %s's change is proposed for a hand landing (%s): the loop never lands it", caseID, strings.Join(p.Hand, ", "))
	case pathErr != nil:
		return p, pathErr
	case !s.Live:
		return p, refused("the loop is not live (loop.live): it proposes and does not land")
	case !p.Clean():
		return p, refused("case %s's last review is not clean on its head, or was not posted: no landing", caseID)
	case p.Check == nil:
		return p, refused("case %s's package has no check", caseID)
	}
	if _, err := s.working(ctx, caseID); err != nil {
		return p, err
	}
	if head, err := s.git(ctx, p.Host, "rev-parse", "HEAD"); err != nil || strings.TrimSpace(head) != p.Head {
		return p, refused("the work tree's head is not the reviewed %s: no landing", p.Head)
	}
	if st, err := s.git(ctx, p.Host, "status", "--porcelain"); err != nil || strings.TrimSpace(st) != "" {
		return p, refused("the work tree holds changes besides the reviewed commit: no landing")
	}
	if _, err := s.Gate.Repository(ctx, p.Dir); err != nil {
		return p, err
	}
	// The request first: a closed one is settled whatever its CI says, and a red one is what a person closes. One
	// that is neither open nor closed (a person merged it) goes on as it did: the landing finds its head on the
	// base and finishes, and its CI gates nothing any more.
	switch err := s.openPR(ctx, p); {
	case errors.Is(err, errPRClosed):
		return s.closedProposal(ctx, p)
	case err == nil:
		if _, err := s.ciPassed(ctx, p, p.Head, false); err != nil {
			return p, err
		}
	}
	if _, err := s.git(ctx, p.Host, "fetch", "--quiet", "origin", p.Base); err != nil {
		return p, err
	}
	p.State = Landing
	if err := s.saveAuthorized(ctx, &p); err != nil {
		return p, err
	}
	basePush := false
	complete := false
	defer func() {
		if complete || basePush || p.LandingHead != "" {
			return
		}
		if _, err := s.git(context.Background(), p.Host, "reset", "--hard", p.Head); err != nil {
			return
		}
		p.State, p.LandingHead = Proposed, ""
		_ = s.saveAuthorized(ctx, &p)
	}()
	if _, err := s.git(ctx, p.Host, "rebase", "origin/"+p.Base); err != nil {
		s.git(context.Background(), p.Host, "rebase", "--abort")
		p.State, p.RefreshBase = Revising, true
		complete = true
		if err := s.saveAuthorized(ctx, &p); err != nil {
			return p, err
		}
		return p, refused("the change does not rebase on %s: %v", p.Base, err)
	}
	head, err := s.git(ctx, p.Host, "rev-parse", "HEAD")
	if err != nil {
		return p, err
	}
	head = strings.TrimSpace(head)
	tree, err := s.export(ctx, p, "land", head)
	if err != nil {
		return p, err
	}
	command, err := s.checkCommand(p)
	if err != nil {
		return p, errors.Join(err, s.unexport(p, tree))
	}
	a, err := s.Sandbox.Run(ctx, tree, command, s.Env)
	err = errors.Join(err, s.unexport(p, tree))
	if err != nil {
		return p, err
	}
	if a.Exit != 0 {
		return p, refused("after the rebase the test fails (exit %d): no landing", a.Exit)
	}
	// the rebased change is read as the reviewed one was: what it does to the loop's own files, and their suite
	if err := s.selfLanding(ctx, p, head); err != nil {
		return p, err
	}
	base, err := s.git(ctx, p.Host, "rev-parse", "origin/"+p.Base)
	if err != nil {
		return p, err
	}
	commits, err := s.git(ctx, p.Host, "rev-list", "--reverse", strings.TrimSpace(base)+"..HEAD")
	if err != nil {
		return p, err
	}
	p.LandingHead, p.Landed = head, strings.Fields(commits)
	if err := s.saveAuthorized(ctx, &p); err != nil {
		return p, err
	}
	if head != p.Head { // the pull request's head is what reaches the base, so GitHub marks it merged
		if err := s.publish(ctx, &p, head); err != nil {
			if !errors.Is(err, errPublicationUncertain) {
				p.LandingHead, p.Landed = "", nil // the remote was read and the push was not accepted: the reviewed head comes back
			}
			return p, err
		}
	}
	// A rebase made a commit the repository's CI has not read. It is on the proposal branch now, where the CI
	// runs; the base waits for it. A wait that runs out keeps the journaled head, and the next landing resumes
	// from it. A head the rebase left as it was is read once more: its checks may have been run again since.
	if closed, err := s.landingCI(ctx, &p, caseID, head, true); err != nil {
		complete = closed // a closed proposal's package is already put back
		return p, err
	}
	if err := s.openPR(ctx, p); err != nil {
		if errors.Is(err, errPRClosed) {
			complete = true
			return s.closedProposal(ctx, p)
		}
		return p, err
	}
	basePush = true
	if _, err := s.push(ctx, p, p.Host, "--no-verify", "origin", head+":refs/heads/"+p.Base); err != nil {
		return p, refused("the push to %s did not go as a fast-forward: %v", p.Base, err)
	}
	complete = true
	return s.finishLanding(ctx, p)
}

// blob is a file of a commit or a tree in the host clone, when it is a plain file there (a regular blob, not
// executable): absent, a link, a directory or an executable has no bytes and is not plain.
func (s *Ship) blob(ctx context.Context, p Package, rev, name string) ([]byte, bool, error) {
	entry, err := s.git(ctx, p.Host, "ls-tree", rev, "--", name)
	if err != nil || !strings.HasPrefix(entry, "100644 blob ") {
		return nil, false, err
	}
	b, err := s.git(ctx, p.Host, "show", rev+":"+name)
	return []byte(b), err == nil, err
}

// selfScope reads the content of a change to the loop's own repository, between a base and a tree of the host
// clone, and settles what the paths alone cannot (PathScope): a path the loop lands by its name becomes a hand path
// when its content does more than the loop lands (selfKept), when it leaves no plain file there, and, for a
// detector, when no copy of the store is there to replay it over (selfReplay) and the package's check replayed none.
// Elsewhere the hand paths stand as given.
func (s *Ship) selfScope(ctx context.Context, p Package, base, tree string, changed, hand []string) (out []string, err error) {
	if !strings.EqualFold(p.Repo, SelfRepo) {
		return hand, nil
	}
	out = slices.Clone(hand)
	had := map[string][3]map[string]bool{}
	facts := map[string]pkgFacts{} // each package's imports at the base, by its directory: its landable code's, then every file's
	for _, c := range changed {
		if !selfLandable(c) || slices.Contains(out, c) {
			continue
		}
		old, _, err := s.blob(ctx, p, base, c)
		if err != nil {
			return nil, err
		}
		now, plainNow, err := s.blob(ctx, p, tree, c)
		if err != nil {
			return nil, err
		}
		gone, err := s.absent(ctx, p, tree, c)
		if err != nil {
			return nil, err
		}
		why := ""
		switch {
		case !plainNow && !gone:
			why = "the change leaves no plain file there"
		case old == nil && strings.HasPrefix(c, "internal/capacity/"):
			why = "the loop adds no file to the package that deletes files"
		case isReplayed(c) && s.ReplayStore == "" && (p.Check == nil || p.Check.Replay == nil):
			why = "no copy of the store is here to replay a detector change over: a loop pass checks it"
		default:
			dir := path.Dir(c)
			if _, ok := had[dir]; !ok {
				if had[dir], facts[dir], err = s.packageImports(ctx, p, base, dir); err != nil {
					return nil, err
				}
			}
			if gone {
				now = nil
			}
			imports := had[dir][0]
			if strings.HasSuffix(c, "_test.go") {
				imports = had[dir][1]
			}
			if why = selfKept(c, old, now, imports, had[dir][2]); why == "" {
				why = pkgKept(c, old, now, facts[dir])
			}
		}
		if why != "" {
			out = append(out, c)
			s.logf("case %s: %s is a person's to land: %s", p.Case, c, why)
		}
	}
	slices.Sort(out)
	return out, nil
}

// absent says whether a tree holds nothing at a path.
func (s *Ship) absent(ctx context.Context, p Package, rev, name string) (bool, error) {
	entry, err := s.git(ctx, p.Host, "ls-tree", rev, "--", name)
	return strings.TrimSpace(entry) == "", err
}

// packageImports are the imports of the Go files a directory holds at a revision: of the files the loop lands that are
// no test files (what a file of its code may add), and of all of them (what a test file may add). A file a person
// lands, or a test, may import what the loop's code may not.
func (s *Ship) packageImports(ctx context.Context, p Package, rev, dir string) ([3]map[string]bool, pkgFacts, error) {
	// names end with a NUL (-z): git quotes a name with a byte it does not print
	list, err := s.git(ctx, p.Host, "ls-tree", "-z", "--name-only", rev, "--", dir+"/")
	if err != nil {
		return [3]map[string]bool{}, pkgFacts{}, err
	}
	files := map[string][]byte{}
	out := [3]map[string]bool{{}, {}, {}} // the landable code's imports, every file's, and the names the landable code selects
	for _, name := range strings.Split(list, "\x00") {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		b, plainFile, err := s.blob(ctx, p, rev, name)
		if err != nil {
			return out, pkgFacts{}, err
		}
		if plainFile {
			files[name] = b
			code := selfLandable(name) && !strings.HasSuffix(name, "_test.go")
			for _, i := range fileImports(b) {
				out[1][i] = true
				if code {
					out[0][i] = true
				}
			}
			if f, err := parser.ParseFile(token.NewFileSet(), "", b, parser.SkipObjectResolution); err == nil && code {
				for _, n := range selectors(f) {
					out[2][n] = true
				}
			}
		}
	}
	return out, readFacts(files), nil
}

// landPaths is the landing's check of a package's paths: the gate's, with the content of a change to the loop's own
// repository read between a base and a head (selfScope). No path may be left for a person.
func (s *Ship) landPaths(ctx context.Context, p Package, base, head string) error {
	hand, err := PathScope(Target{Repo: p.Repo}, p.Changed)
	if err != nil {
		return err
	}
	if hand, err = s.selfScope(ctx, p, base, head, p.Changed, hand); err != nil || len(hand) == 0 {
		return err
	}
	if err := CheckPaths(Target{Repo: p.Repo}, hand); err != nil {
		return err
	}
	return refused("%s: the change does more there than the loop lands (an import its package lacks, a directive, a test taken away or skipped)", strings.Join(hand, ", "))
}

// selfSuite runs, for a change to the loop's own repository, the whole test suite of each Go package the change
// touches there, and vets the whole module, in the sandbox: the build's own command may name one test, the tests
// each package had must pass with the change, and a package that imports a changed one must still build with its
// tests. It runs on an export of rev made for it: the build's own test command writes where it runs, and a suite run
// there would prove nothing.
func (s *Ship) selfSuite(ctx context.Context, p Package, rev string, changed []string) error {
	if !strings.EqualFold(p.Repo, SelfRepo) {
		return nil
	}
	cmd := []string{"go", "test", "-count=1"}
	n := len(cmd)
	for _, c := range changed {
		if pkg := "./" + path.Dir(c); strings.HasSuffix(c, ".go") && selfLandable(c) && !slices.Contains(cmd[n:], pkg) {
			cmd = append(cmd, pkg)
		}
	}
	if len(cmd) == n {
		return nil
	}
	if err := s.Sandbox.resolve(cmd[0]); err != nil {
		return err
	}
	dir, err := s.export(ctx, p, "suite", rev)
	if err != nil {
		return err
	}
	for _, words := range [][]string{{"go", "vet", "./..."}, cmd} {
		o, err := s.Sandbox.Run(ctx, dir, words, s.Env)
		if err != nil {
			return errors.Join(err, s.unexport(p, dir))
		}
		if o.Exit != 0 {
			return errors.Join(refused("the module's own checks do not pass with the change (%s: exit %d): a change keeps the tests it found passing, and every package building", strings.Join(words, " "), o.Exit), s.unexport(p, dir))
		}
	}
	return s.unexport(p, dir)
}

// selfLanding reads a rebased change to the loop's own repository as the check read the reviewed one: against the
// base it now stands on, no path of it is a person's, and the suite of the package it touches passes.
func (s *Ship) selfLanding(ctx context.Context, p Package, head string) error {
	if !strings.EqualFold(p.Repo, SelfRepo) {
		return nil
	}
	base, err := s.git(ctx, p.Host, "rev-parse", "origin/"+p.Base)
	if err != nil {
		return err
	}
	base = strings.TrimSpace(base)
	if err := s.landPaths(ctx, p, base, head); err != nil {
		return err
	}
	return s.selfSuite(ctx, p, head, p.Changed)
}

// ciOK are the conclusions of a workflow's run that passed, or that chose not to run.
var ciOK = map[string]bool{"success": true, "neutral": true, "skipped": true}

// ciWaits is a refusal that only time ends: a workflow of the repository's CI has not finished on a commit, or none
// has reported on it yet.
type ciWaits struct{ error }

func (e ciWaits) Unwrap() error { return e.error }

// ciPassed refuses a landing unless the repository's own CI has passed on a commit: every check suite of GitHub
// Actions there (one for each workflow run, the code scanning analysis among them where the repository has it on)
// is complete and passed. It returns how many the commit lists. A suite, not its check runs: a job that waits on
// another has no check run until it is queued, and a suite is complete only when its last job is. Another app's
// suite (an advisory bot, or an app that opens one and reports nothing) is not waited for. must says the commit
// has to list a suite: the loop's own repository has CI, and so does one whose reviewed head listed one. A suite
// an earlier run of a workflow left failed or cancelled refuses until that run is run again.
func (s *Ship) ciPassed(ctx context.Context, p Package, sha string, must bool) (int, error) {
	raw, err := s.gh(ctx, p.Host, "api", "repos/"+p.Repo+"/commits/"+sha+"/check-suites?per_page=100")
	if err != nil {
		return 0, err
	}
	var list struct {
		Total  int `json:"total_count"`
		Suites []struct {
			Status, Conclusion string
			App                struct{ Slug string }
		} `json:"check_suites"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return 0, refused("case %s's checks could not be read: no landing", p.Case)
	}
	if list.Total > len(list.Suites) {
		return 0, refused("case %s's commit has more check suites than one read holds (%d): no landing", p.Case, list.Total)
	}
	own, running := 0, false
	for _, r := range list.Suites {
		if r.App.Slug != "github-actions" {
			continue
		}
		own++
		switch {
		case r.Status != "completed":
			running = true
		case !ciOK[r.Conclusion]:
			return own, refused("case %s's CI did not pass on %s (%s): no landing", p.Case, sha, plain.Line(r.Conclusion))
		}
	}
	switch {
	case running:
		return own, ciWaits{refused("case %s's CI has not finished on %s: no landing yet", p.Case, sha)}
	case own == 0 && (must || strings.EqualFold(p.Repo, SelfRepo)):
		return own, ciWaits{refused("case %s's CI has not reported on %s: no landing yet", p.Case, sha)}
	}
	return own, nil
}

// A landing waits ciWait for the CI of the head it is about to push, reading every ciPoll: several times what a CI
// of format, vet and build takes. A slower one is met by the next landing, which resumes from the journaled head.
const (
	ciWait = 10 * time.Minute
	ciPoll = 15 * time.Second
)

// landingCI holds the push of a landing's head to the base until the repository's CI has passed on it. The pull
// request is read first: a closed one gets no run, and ends the landing as it does at the push (closedProposal),
// which closed reports. The reviewed head says whether the repository has CI.
//
// A head a rebase made is a new commit: it lists no suite for its first seconds and then one after another, so a
// workflow that skips at once could pass alone. Such a head passes only on two reads, a ciPoll apart, that list
// the same number of suites, all passed. The reviewed head has been listed since its review, and one read is
// enough.
//
// While the head's workflows run or have not reported, a landing that waits reads again, for ciWait at most, and
// then returns the refusal; a resumed one does not wait for them, and the next landing reads again. After a pause
// the case is read again: it may have left testing.
func (s *Ship) landingCI(ctx context.Context, p *Package, caseID, head string, waits bool) (closed bool, err error) {
	if err := s.openPR(ctx, *p); err != nil {
		if errors.Is(err, errPRClosed) {
			*p, err = s.closedProposal(ctx, *p)
			return true, err
		}
		return false, err
	}
	listed, err := s.ciPassed(ctx, *p, p.Head, false)
	if err != nil {
		return false, err
	}
	end, paused, last := s.now().Add(ciWait), false, -1
	for {
		n, err := s.ciPassed(ctx, *p, head, listed > 0)
		switch w := (ciWaits{}); {
		case err == nil && (head == p.Head || n == last):
			if paused {
				_, err = s.working(ctx, caseID)
			}
			return false, err
		case err == nil:
			last = n // passed, on a list that may still grow: the next read settles it
		case !waits || !errors.As(err, &w) || !s.now().Before(end):
			return false, err
		default:
			last = -1
		}
		if err := s.wait(ctx, ciPoll); err != nil {
			return false, err
		}
		paused = true
	}
}

func (s *Ship) wait(ctx context.Context, d time.Duration) error {
	if s.Wait != nil {
		return s.Wait(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type checkCommand struct {
	Tree string   `json:"tree"`
	Args []string `json:"args"`
}

func (s *Ship) checkCommand(p Package) ([]string, error) {
	if p.Check.CommandInput == "" {
		return append([]string(nil), p.Check.Test...), nil
	} // legacy checks stored execution words
	if p.Check.CommandInput != "test-command.json" {
		return nil, refused("invalid check command input")
	}
	f, err := OpenFile(s.pkgDir(p.Case), p.Check.CommandInput)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := ReadFile(f, runFileMax)
	if err != nil {
		return nil, err
	}
	var input checkCommand
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, err
	}
	if input.Tree != p.Check.Tree || len(input.Args) == 0 || !testPrograms[input.Args[0]] {
		return nil, refused("check execution input does not match its checked tree")
	}
	return input.Args, nil
}

func (s *Ship) finishLanding(ctx context.Context, p Package) (Package, error) {
	p.Head, p.State = p.LandingHead, Landed
	if p.LandedAt.IsZero() {
		p.LandedAt = s.now()
	}
	if p.ReachedAt.IsZero() {
		p.ReachedAt = p.LandedAt.Truncate(time.Millisecond)
	}
	// Deployment can fail or be interrupted. Keep deletion intent with the landing.
	p.Cleanup = "proposal branch cleanup pending"
	if err := s.saveAuthorized(ctx, &p); err != nil {
		return p, err
	}
	if p.Plan != nil && p.Plan.Guard != nil {
		c, err := s.Store.CaseByID(ctx, p.Case)
		if err != nil {
			return p, err
		}
		if err := s.judgeGuardLanding(ctx, c, &p); err != nil {
			return p, err
		}
		if err := s.saveAuthorized(ctx, &p); err != nil {
			return p, err
		}
	}
	if err := s.deploymentReceipt(ctx, p); err != nil {
		return p, err
	}
	what := fmt.Sprintf("%s: %s", p.PR, p.Title)
	if _, err := s.Store.DeployCase(ctx, p.Case, s.pkgDir(p.Case), p.LandedAt, what, s.Actor); err != nil {
		return p, err
	}
	return s.cleanupBranch(ctx, p)
}

func (s *Ship) cleanupBranch(ctx context.Context, p Package) (Package, error) {
	remote, err := s.remoteBranch(ctx, p)
	if err != nil {
		return p, err
	}
	if remote == "" {
		p.Cleanup = ""
		err = s.saveAuthorized(ctx, &p)
		return p, err
	}
	_, cleanupErr := s.push(ctx, p, p.Host, "--no-verify", "--quiet",
		"--force-with-lease=refs/heads/"+p.Branch+":"+p.LandingHead, "origin", "--delete", p.Branch)
	if cleanupErr != nil {
		p.Cleanup = "proposal branch cleanup refused: " + cleanupErr.Error()
		if err := s.saveAuthorized(ctx, &p); err != nil {
			return p, err
		}
		return p, refused("%s", p.Cleanup)
	}
	p.Cleanup = ""
	err = s.saveAuthorized(ctx, &p)
	return p, err
}

func (s *Ship) retryCleanup(ctx context.Context, caseID string) (Package, error) {
	ctx = s.gitContext(shipContext(ctx, caseID))
	unlock, err := s.lock(ctx, caseID)
	if err != nil {
		return Package{}, err
	}
	defer unlock()
	p, ok, err := s.Load(caseID)
	if err != nil || !ok || p.Cleanup == "" {
		return p, err
	}
	if !s.Live {
		return p, refused("resuming cleanup needs loop.live")
	}
	return s.cleanupBranch(ctx, p)
}

// RollBack undoes a landed change: a revert of its commits, by the user's identity, pushed to the default branch
// as a fast-forward; the case goes back to testing.
func (s *Ship) RollBack(ctx context.Context, caseID, why string) (pkg Package, stepErr error) {
	unlock, err := s.lock(ctx, caseID)
	if err != nil {
		return Package{}, err
	}
	defer unlock()
	return s.rollBackLocked(ctx, caseID, why)
}

// rollBackLocked reloads the package under the caller's case lock.
func (s *Ship) rollBackLocked(ctx context.Context, caseID, why string) (pkg Package, stepErr error) {
	ctx = s.gitContext(shipContext(ctx, caseID))
	cleanWhy, cleanErr := Redact(ctx, why)
	if cleanErr != nil {
		return Package{}, cleanErr
	}
	why = cleanWhy
	p, ok, err := s.Load(caseID)
	if err != nil {
		return Package{}, err
	}
	if !ok || (p.State != Landed && p.State != RollingBack && p.State != RolledBack) {
		return p, refused("case %s has no landed package to roll back", caseID)
	}
	if len(p.Hand) > 0 && p.State == Landed {
		return p, refused("case %s's change was landed by hand (%s): revert it through a pull request; the loop pushes nothing to those paths", caseID, strings.Join(p.Hand, ", "))
	}
	if p.State == RolledBack {
		return p, s.rollbackReceipt(ctx, p, why)
	}
	if p.State == RollingBack && !s.Live {
		return p, refused("resuming rollback needs loop.live")
	}
	c, err := s.Store.CaseByID(ctx, caseID)
	if err != nil {
		return p, err
	}
	if c.Status != store.CaseDeployed && c.Status != store.CaseMeasuring {
		return p, refused("only a deployed or measuring case has a change to roll back")
	}
	if p.Host == "" || p.BaseCommit == "" {
		return p, refused("legacy package has no host clone; migrate its receipt before rollback")
	}
	if _, err := s.Gate.Repository(ctx, p.Dir); err != nil {
		return p, err
	}
	dir := filepath.Join(s.Dir, "rollback", caseID)
	if err := s.dropRollback(p, dir); err != nil {
		return p, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return p, err
	}
	if _, err := s.git(ctx, p.Host, "fetch", "--quiet", "origin", p.Base); err != nil {
		return p, err
	}
	start := "origin/" + p.Base
	if p.Undo != nil {
		_, ancestorErr := s.git(ctx, p.Host, "merge-base", "--is-ancestor", p.Undo.Head, start)
		if ancestorErr == nil {
			p.State = RolledBack
			if err := s.saveAuthorized(ctx, &p); err != nil {
				return p, err
			}
			return p, s.rollbackReceipt(ctx, p, why)
		}
		var exit *exec.ExitError
		if !errors.As(ancestorErr, &exit) || exit.ExitCode() != 1 {
			return p, ancestorErr
		}
		_, relationErr := s.git(ctx, p.Host, "merge-base", "--is-ancestor", start, p.Undo.Head)
		switch {
		case relationErr == nil:
			start = p.Undo.Head
		case !errors.As(relationErr, &exit) || exit.ExitCode() != 1:
			return p, relationErr
		default:
			// The default branch moved without accepting this revert. Keep the
			// old journal on disk until its replacement is ready.
			why, p.Undo = p.Undo.Why, nil
		}
	}
	if _, err := s.git(ctx, p.Host, "worktree", "add", "--detach", dir, start); err != nil {
		return p, err
	}
	defer func() { stepErr = errors.Join(stepErr, s.dropRollback(p, dir)) }()
	if p.Undo == nil {
		shas := append([]string{}, p.Landed...)
		if len(shas) == 0 {
			return p, refused("the landed package has no commits to revert")
		}
		slices.Reverse(shas)
		if _, err := s.git(ctx, dir, append([]string{"revert", "--no-edit"}, shas...)...); err != nil {
			return p, err
		}
		head, err := s.git(ctx, dir, "rev-parse", "HEAD")
		if err != nil {
			return p, err
		}
		commits, err := s.git(ctx, dir, "rev-list", "--reverse", "origin/"+p.Base+"..HEAD")
		if err != nil {
			return p, err
		}
		p.State, p.Undo = RollingBack, &RollbackJournal{Head: strings.TrimSpace(head), Commits: strings.Fields(commits), Why: why}
		if err := s.saveAuthorized(ctx, &p); err != nil {
			return p, err
		}
	}
	if _, err := s.push(ctx, p, dir, "--no-verify", "origin", p.Undo.Head+":refs/heads/"+p.Base); err != nil {
		return p, err
	}
	p.State = RolledBack
	if err := s.saveAuthorized(ctx, &p); err != nil {
		return p, err
	}
	return p, s.rollbackReceipt(ctx, p, why)
}

// rollbackReceipt finishes only a pending case transition. A receipt already written is idempotent.
func (s *Ship) rollbackReceipt(ctx context.Context, p Package, why string) error {
	c, err := s.Store.CaseByID(ctx, p.Case)
	if err != nil {
		return err
	}
	if c.Status == store.CaseTesting {
		return nil
	}
	if p.Undo != nil {
		why = p.Undo.Why
	}
	if err := s.runner().noteOnce(ctx, store.Note{ID: noteID("rolled-back", p), Kind: store.NoteDecided,
		Title: plainClip("momentum rolled back its change for: "+c.Title, store.TitleMax),
		Detail: why + ". To keep the change after all: revert the revert on the default branch, then momentum case close " + c.ID +
			" --reason already-solved --why ..., or the loop builds another change for the problem.", Links: prLinks(p.PR)}); err != nil {
		return err
	}
	_, err = s.Store.RollBackCase(ctx, p.Case, why, s.Actor)
	return err
}

// commitTree commits the exact validated object and advances only the expected branch head.
func (s *Ship) commitTree(ctx context.Context, p Package, tree, parent, msg string) error {
	if s.Identity[0] == "" || s.Identity[1] == "" {
		// the host's configuration, not the build's output: no refusal
		return errors.New("no git identity: set user.name and user.email in the global git configuration")
	}
	head, err := s.git(ctx, p.Host, "commit-tree", tree, "-p", parent, "-m", msg)
	if err != nil {
		return err
	}
	head = strings.TrimSpace(head)
	got, err := s.git(ctx, p.Host, "rev-parse", head+"^{tree}")
	if err != nil || strings.TrimSpace(got) != tree {
		return refused("commit-tree did not produce the checked tree")
	}
	_, err = s.git(ctx, p.Host, "update-ref", "refs/heads/"+p.Branch, head, parent)
	return err
}

// git runs git as the ship tool does: no hooks (a tracked hooks directory is the change's own), no file-system
// monitor, no external diff, and the user's identity for every commit it writes (a commit, a rebase, a revert),
// whatever the repository's configuration or the environment say.
func (s *Ship) git(ctx context.Context, dir string, args ...string) (string, error) {
	if dir == "" {
		return "", refused("host Git requires an explicit host repository")
	}
	real := gitResolved(dir)
	if under(real, filepath.Join(s.Dir, "work")) || under(real, filepath.Join(s.Dir, "runs")) || s.Sandbox.Cache != "" && under(real, s.Sandbox.Cache) {
		return "", refused("host Git never reads a run clone, run directory or writable build cache")
	}
	return s.gitInput(ctx, dir, nil, args...)
}

func (s *Ship) gitInput(ctx context.Context, dir string, input []byte, args ...string) (string, error) {
	if err := CheckHostStorage(s.gitContext(ctx), dir); err != nil {
		return "", err
	}
	if id, ok := ctx.Value(shipCaseKey{}).(string); ok {
		if err := s.authority(ctx, id); err != nil {
			return "", err
		}
	}
	if err := CheckGitConfig(ctx, dir); err != nil {
		return "", err
	}
	cctx, cancel := withLimit(ctx, "git call", 2*time.Minute)
	defer cancel()
	full := append([]string{"-C", dir}, []string{"-c", "diff.external=", "-c", "commit.gpgsign=false",
		"-c", "user.name=" + s.Identity[0], "-c", "user.email=" + s.Identity[1]}...)
	full = append(full, GitSafety()...)
	full = append(full, "-c", "credential.helper=",
		"-c", "credential.https://github.com.helper=!"+ShellQuote(firstOf(s.GH, "gh"))+" auth git-credential",
		"-c", "protocol.ext.allow=never", "-c", "push.followTags=false")
	full = append(full, remotePins()...) // a fetch or push never prompts and gives up on a silent remote
	full = append(full, args...)
	cmd := exec.CommandContext(cctx, "git", full...)
	endWithContext(cmd)
	cmd.Stdin = bytes.NewReader(input)
	// no askpass program: a remote call never prompts, as the mirror's fetch never does (fetchGit)
	for _, kv := range noGitEnv() {
		if !strings.HasPrefix(kv, "SSH_ASKPASS") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "SSH_ASKPASS_REQUIRE=never", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME="+s.Identity[0], "GIT_AUTHOR_EMAIL="+s.Identity[1], "GIT_COMMITTER_NAME="+s.Identity[0], "GIT_COMMITTER_EMAIL="+s.Identity[1])
	out, errOut := Capture{Limit: MaxStream}, Capture{Limit: MaxStream}
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := s.assignedAuthority(ctx); err != nil {
		return "", err
	}
	err := cmd.Run()
	if out.Over() || errOut.Over() {
		return "", refused("Git output exceeds the whole-stream limit")
	}
	if err != nil && cctx.Err() != nil {
		return out.String(), fmt.Errorf("git %s: %s: %s", strings.Join(args, " "), endedBy(cctx), strings.TrimSpace(errOut.String()))
	}
	if err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errOut.String()))
	}
	return out.String(), nil
}

// baseOutage is a build whose base cannot be fetched now, or whose proposal branch cannot be read now (proposal), held
// for the pass (shipHold): its repository and its class, which its note names, and, for a proposal read, the line of
// Git's diagnostics that shows it (holdClass), which only the pass's log gets, scrubbed. A mirror's fetch logged its
// own line at the pass. It is a refusal to the ship tool's callers, as every hold is.
type baseOutage struct {
	repo, class, line string
	proposal          bool
}

func (e *baseOutage) Error() string {
	if e.proposal {
		return fmt.Sprintf("%v: the proposal branch of %s cannot be read now (%s)", ErrRefused, e.repo, e.class)
	}
	return fmt.Sprintf("%v: the default branch of %s cannot be fetched now (%s)", ErrRefused, e.repo, e.class)
}
func (e *baseOutage) Unwrap() error { return ErrRefused }

// mirrorTip is origin's branch as the repository's mirror holds it (sourceTip, as a pass reads it): fetched now, or as
// it was last fetched when the fetch fails. It returns the mirror's lock, which the fetch took: the caller holds it
// while it reads the mirror and closes it. A mirror with no usable fetch holds the build (mirrorHold), and so does one
// whose lock another preparation or a fetch holds: the owner's preparation never reads a mirror unlocked.
func (s *Ship) mirrorTip(ctx context.Context, repo, dir string) (repoTip, *os.File, error) {
	tip, _, lock, err := lockedSourceTip(ctx, dir, filepath.Join(s.Dir, "mirrors"), s.GH)
	switch {
	case err != nil:
		return repoTip{}, nil, err
	case tip.dir == dir: // the checkout's own branch: no mirror, and no lock held
		return repoTip{}, nil, mirrorHold(repo, tip.class)
	case lock == nil && tip.busy:
		return repoTip{}, nil, &shipHold{err: refused("another preparation or fetch holds the mirror of %s: run again once it ends", repo)}
	case lock == nil: // the mirror could not be locked, for another reason
		return repoTip{}, nil, mirrorHold(repo, tip.class)
	}
	return tip, lock, nil
}

// sameRepository refuses a mirror that is not the case's repository: its identity (origin's, as the mirror fetched it)
// must be the one the host clone's origin names (originURL), and, for a GitHub repository, the package's (repo). A
// checkout whose origin was pointed at another repository since the package was prepared would otherwise build, and
// mount, that repository's tree as the package's.
func sameRepository(repo, originURL string, tip repoTip) error {
	identity := remoteIdentity(originURL)
	if tip.identity == "" || tip.identity != identity || !strings.HasPrefix(identity, "url:") && !strings.EqualFold(identity, repo) {
		return refused("the case's repository changed after preparation")
	}
	return nil
}

// proposalHead is the commit the case's proposal branch has on origin, or "" when it has none, read from the mirror's
// directory over the mirror's own transport (GitHub over https by its name, with the GitHub CLI's credentials), within
// a ship call's limit. A read that fails holds the build by its class (baseOutage); an answer the host cannot read is
// the build's own.
func (s *Ship) proposalHead(ctx context.Context, repo string, tip repoTip, branch string) (string, error) {
	url := strings.TrimPrefix(tip.identity, "url:")
	if !strings.HasPrefix(tip.identity, "url:") {
		url = githubURL(tip.identity)
	}
	rctx, cancel := withLimit(ctx, "proposal branch's read", 2*time.Minute)
	defer cancel()
	out, err := fetchGit(rctx, mirrorCall{mirror: tip.dir, gh: s.GH}, "ls-remote", "--refs", url, "refs/heads/"+branch)
	if err != nil {
		class, line := reason(err), ""
		var failed *remoteError
		if errors.As(err, &failed) {
			class, line = failed.class, failed.line
		}
		return "", &shipHold{err: &baseOutage{repo: repo, class: class, line: line, proposal: true}}
	}
	fields := strings.Fields(string(out))
	switch {
	case len(fields) == 0:
		return "", nil
	case len(fields) != 2 || fields[1] != "refs/heads/"+branch || !commitName.MatchString(fields[0]):
		return "", refused("unreadable proposal branch")
	}
	return fields[0], nil
}

// mirrorHold holds a build whose repository's mirror has no usable fetch, by the fetch's class (holdClass).
func mirrorHold(repo, class string) error {
	return &shipHold{err: &baseOutage{repo: repo, class: class}}
}

// endProposalNotes ends the notes of the case's builds that waited to read its proposal branch (proposalNotePrefix):
// a read of the branch went through.
func (s *Ship) endProposalNotes(ctx context.Context, caseID string) error {
	notes, err := s.Store.Notes(ctx)
	if err != nil {
		return err
	}
	return endHoldNotes(ctx, s.Store, s.now(), notes, proposalNotePrefix(caseID), proposalRead)
}

// mirrorBase refreshes the host clone's remote-tracking branch from origin's mirror (tip.dir), never from the network:
// the mirror is what the pass fetched and its snapshot read, kept usable by its own checks (clearStale, takeOrphan,
// makeMirror, packMirror). It returns the branch, the one the mirror's record names origin's HEAD (tip.branch), and
// the base: the snapshot's commit (tip.commit) while the mirror's branch holds it, so /ro/history, /ro/diffs and BASE
// show the same history; else, and for a change a landing found no longer rebases (refresh), the mirror's tip.
func (s *Ship) mirrorBase(ctx context.Context, host string, tip repoTip, refresh bool) (string, string, error) {
	if tip.dir == "" || tip.branch == "" {
		return "", "", refused("no mirror holds origin's default branch")
	}
	if _, err := hostInputGit(ctx, "", "check-ref-format", "refs/heads/"+tip.branch); err != nil {
		return "", "", refused("origin's default branch has no valid name")
	}
	ref := "refs/remotes/origin/" + tip.branch
	if _, err := s.git(ctx, host, "fetch", "--quiet", "--no-tags", tip.dir, "+refs/heads/"+tip.branch+":"+ref); err != nil {
		return "", "", err
	}
	out, err := s.git(ctx, host, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", "", err
	}
	target := strings.TrimSpace(out)
	// a change that no longer rebases goes to the tip it failed on, or a later one, never back to the pass's snapshot
	if !refresh && tip.commit != "" && tip.commit != target {
		if _, err := s.git(ctx, host, "merge-base", "--is-ancestor", tip.commit, target); err == nil {
			target = tip.commit
		}
	}
	return tip.branch, target, nil
}

func (s *Ship) gh(ctx context.Context, dir string, args ...string) (string, error) {
	if err := CheckHostStorage(s.gitContext(ctx), dir); err != nil {
		return "", err
	}
	if id, ok := ctx.Value(shipCaseKey{}).(string); ok {
		if err := s.authority(ctx, id); err != nil {
			return "", err
		}
	}
	if err := CheckGitConfig(ctx, dir); err != nil {
		return "", err
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, firstOf(s.GH, "gh"), args...)
	cmd.Dir = dir
	cmd.Env = gitChildEnv()
	out, diag := Capture{Limit: MaxStream}, Capture{Limit: MaxStream}
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := s.assignedAuthority(ctx); err != nil {
		return "", err
	}
	err := cmd.Run()
	if out.Over() || diag.Over() {
		return "", refused("GitHub CLI output exceeds the whole-stream limit")
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("gh %s: %w: %s", args[0], err, strings.TrimSpace(diag.String()))
		}
		return "", err
	}
	return out.String(), nil
}

// packageText is what a proposal adds to its body: the case, its check, its measurement and its rollback.
func (s *Ship) packageText(c store.Case, p Package) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Change package\n\n- Case: `%s` (%s), %d evidence.\n", c.ID, c.Family, c.Evidence)
	fmt.Fprintf(&b, "- Check: `%s` fails without the change (exit %d) and passes with it (%.0f s).\n", strings.Join(p.Check.Test, " "),
		p.Check.Before.Exit, p.Check.After.Seconds)
	sig, _ := json.Marshal(p.Plan.Signal)
	if p.Plan.Replay && p.Check.Replay != nil {
		fmt.Fprintf(&b, "- Judged by its detector replay, not counted: the change is confined to momentum's own detectors, and its replay (%s) moved every stored event of the case's own signatures and no other signature's. The case's problem is the detector's keying, which no forward count measures: once the change is in effect the case closes as a detector fix, not as an improvement.\n",
			p.Check.Replay.Summary())
	} else if g := p.Plan.Guard; g != nil {
		chance := "the history holds no incident after its first, so there is no rate to compare"
		if g.Incidents > 0 {
			chance = fmt.Sprintf("its report gives P, the probability that the problem, had it kept happening, would have recurred within the exposure watched (%.0f%% at %d units)",
				100*measure.GuardRecur(g.Incidents, g.Exposure, g.Exposure), g.Exposure)
		}
		fmt.Fprintf(&b, "- Guarded, not measured: no rate can be compared for it (%s). The signal `%s` counted %d incidents (runs of events no more than %s apart) in %d %s of exposure since %s%s. The watch starts when the change first takes effect and lasts %s; it reports the exposure watched while the change was in effect. One recurrence, of the signal or of the case's own evidence, brings the case back. No recurrence closes it as guarded, a close that claims nothing for the change; %s. A problem that stopped by itself gives the same result.\n",
			g.Instead, sig, g.Incidents, days(g.Gap), g.Exposure, p.Plan.Units, g.Since.UTC().Format(time.DateOnly), guardUnitText(*g), days(guardRetention), chance)
	} else {
		fmt.Fprintf(&b, "- Measurement: the signal `%s` counted events in %d of %d %s in the %s baseline before the gated window; the gate counted %d of %d in its last %s. The %s after the change is in effect is compared with the baseline (Fisher's exact test, one-sided, p below 0.05).\n",
			sig, p.Plan.Before, p.Plan.BeforeBase, p.Plan.Units, days(measure.BaselineWindows*p.Plan.Window), p.Plan.Gate, p.Plan.GateBase, days(p.Plan.Window), days(p.Plan.Window))
	}
	if p.Plan.Installed != "" {
		fmt.Fprintf(&b, "- In effect once `%s`, where it is installed, changed after the checkout took the change.\n", filepath.Base(p.Plan.Installed))
	}
	fmt.Fprintf(&b, "- Rollback: %s\n", p.Rollback)
	if len(p.Hand) > 0 {
		fmt.Fprintf(&b, "- Hand landing: it changes paths the loop may not land itself (%s). The loop checks and reviews it and never lands it; a session lands it or closes it. Its measurement starts once it is on the default branch; a close without merging reopens the case.\n", strings.Join(p.Hand, ", "))
		b.WriteString("\nOpened by momentum's improvement loop for a hand landing.\n")
		return b.String()
	}
	b.WriteString("\nOpened by momentum's improvement loop. It lands by fast-forward only after a clean-context review finds nothing high or medium.\n")
	return b.String()
}

// publicBase says whether the package's base commit is on the default branch of a repository GitHub reports public,
// which anyone can clone. The host clone must name the package's repository, and the base must still be on the
// branch as origin's mirror holds it, which the build's base just refreshed from (mirrorBase): a force-push that
// purged it leaves it to the scan. Any other answer is false; a visibility that cannot be read now is a hold, so a
// passing outage refuses no build for a cause it lacks.
func (s *Ship) publicBase(ctx context.Context, p Package) (bool, error) {
	repo, err := s.Gate.repo(ctx, p.Host)
	if err != nil || !strings.EqualFold(repo, p.Repo) {
		return false, nil
	}
	raw, err := s.gh(ctx, p.Host, "repo", "view", "github.com/"+p.Repo, "--json", "visibility")
	var visibility struct {
		Visibility string `json:"visibility"`
	}
	if err != nil || json.Unmarshal([]byte(raw), &visibility) != nil || visibility.Visibility == "" {
		return false, &shipHold{err: refused("the visibility of %s cannot be read now", p.Repo)}
	}
	if visibility.Visibility != "PUBLIC" {
		return false, nil
	}
	_, err = s.git(ctx, p.Host, "merge-base", "--is-ancestor", p.BaseCommit, "refs/remotes/origin/"+p.Base)
	return err == nil, nil
}

func (s *Ship) repositoryPrivate(ctx context.Context, p Package) (bool, error) {
	raw, err := s.gh(ctx, p.Host, "repo", "view", p.Repo, "--json", "isPrivate")
	if err != nil {
		return false, err
	}
	var visibility struct {
		Private *bool `json:"isPrivate"`
	}
	if json.Unmarshal([]byte(raw), &visibility) != nil || visibility.Private == nil {
		// gh's answer does not parse: the host's condition, no refusal of the build's output
		return false, errors.New("repository visibility is unknown")
	}
	return *visibility.Private, nil
}

func (s *Ship) hostPackageText(ctx context.Context, c store.Case, p Package) (string, error) {
	stat, err := s.git(ctx, p.Host, "diff", "--shortstat", p.BaseCommit, p.Head, "--")
	if err != nil {
		return "", err
	}
	text := fmt.Sprintf("Case: %s\nEvidence count: %d\nBase: %s\nHead: %s\nDiff: %s\nCheck: before exit %d; after exit %d.",
		c.ID, c.Evidence, p.BaseCommit, p.Head, strings.TrimSpace(stat), p.Check.Before.Exit, p.Check.After.Exit)
	if len(p.Hand) > 0 {
		text += fmt.Sprintf("\nHand landing paths: %s.\nThe package, its check and its measurement plan: momentum ship status --case %s --json.", strings.Join(p.Hand, ", "), c.ID)
	}
	return s.public(ctx, text)
}

func (s *Ship) openPR(ctx context.Context, p Package) error {
	raw, err := s.gh(ctx, p.Host, "pr", "view", p.PR, "--repo", p.Repo, "--json", "state")
	if err != nil {
		return err
	}
	var pr struct {
		State string `json:"state"`
	}
	if json.Unmarshal([]byte(raw), &pr) != nil {
		return refused("the pull request is not open")
	}
	if pr.State == "CLOSED" {
		return errors.Join(refused("the pull request is closed"), errPRClosed)
	}
	if pr.State != "OPEN" {
		return refused("the pull request is not open")
	}
	return nil
}

var errPRClosed = errors.New("pull request closed")

func (s *Ship) closedProposal(ctx context.Context, p Package) (Package, error) {
	if _, err := s.git(ctx, p.Host, "reset", "--hard", p.Head); err != nil {
		return p, err
	}
	p.ClosedProposals++
	p.State, p.PR, p.LandingHead, p.Landed, p.Reviews = Checked, "", "", nil, nil
	if err := s.saveAuthorized(ctx, &p); err != nil {
		return p, err
	}
	if err := s.Store.CaseNote(ctx, p.Case, "proposal closed",
		"The pull request was closed without merging. The checked package can be proposed again.", s.Actor); err != nil {
		return p, err
	}
	return p, refused("the pull request was closed; the checked package can be proposed again")
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

func lastOf(xs []string) string {
	if len(xs) == 0 {
		return ""
	}
	return xs[len(xs)-1]
}

// wrap breaks a text's paragraphs at 72 characters, for a commit message.
func wrap(s string) string {
	var out []string
	for _, para := range strings.Split(strings.TrimSpace(s), "\n\n") {
		var line []string
		n := 0
		var lines []string
		for _, w := range strings.Fields(para) {
			if n+len(w)+len(line) > 72 && len(line) > 0 {
				lines, line, n = append(lines, strings.Join(line, " ")), nil, 0
			}
			line, n = append(line, w), n+len(w)
		}
		if len(line) > 0 {
			lines = append(lines, strings.Join(line, " "))
		}
		out = append(out, strings.Join(lines, "\n"))
	}
	return strings.Join(out, "\n\n")
}

// CheckGitConfig refuses repository settings that name programs before an unsandboxed operation.
// The directory's own configuration and includes are read without our pins, system or global settings.
func CheckGitConfig(ctx context.Context, dir string) error {
	if err := CheckHostStorage(ctx, dir); err != nil {
		return err
	}
	return checkPinnedGitConfig(ctx, dir)
}

func checkPinnedGitConfig(ctx context.Context, dir string) error {
	return CheckGitConfigWith(func(args ...string) ([]byte, error) {
		out, err := hostConfig(ctx, dir, args...)
		return []byte(out), err
	})
}

// CheckGitConfigWith inspects configuration through the caller's filesystem boundary.
// The host checks the repository storage before these reads.
func CheckGitConfigWith(config func(...string) ([]byte, error)) error {
	out, err := config("--no-includes", "--null", "--name-only", "--list")
	if err != nil {
		return fmt.Errorf("inspect Git configuration names: %w", err)
	}
	for _, name := range strings.Split(string(out), "\x00") {
		// git lists a name with its section and variable in lower case and its subsection as written, and a subsection is
		// case sensitive: a value is read by the name as git listed it
		key := strings.ToLower(name)
		if key == "core.fsmonitor" {
			value, err := config("--type=bool", "--get", name)
			if err == nil && strings.TrimSpace(string(value)) == "false" {
				continue
			}
			return refused("repository Git setting %s names a program", key)
		}
		blocked := false
		switch key {
		case "core.sshcommand", "core.askpass", "core.gitproxy", "core.alternaterefscommand", "core.worktree", "core.pager", "core.editor", "sequence.editor",
			"interactive.difffilter", "gc.recentobjectshook":
			blocked = true
		}
		for _, prefix := range []string{"credential.", "url.", "include.", "includeif.", "filter.", "gpg.", "uploadpack.", "pager.", "hook.", "trailer."} {
			blocked = blocked || strings.HasPrefix(key, prefix)
		}
		for _, pair := range [][2]string{{"merge.", ".driver"}, {"diff.", ".textconv"}, {"diff.", ".command"}, {"remote.", ".receivepack"},
			{"remote.", ".uploadpack"}, {"remote.", ".vcs"}} {
			blocked = blocked || strings.HasPrefix(key, pair[0]) && strings.HasSuffix(key, pair[1])
		}
		if strings.HasPrefix(key, "submodule.") && strings.HasSuffix(key, ".update") {
			// checkout, rebase, merge and none are the modes git submodule init writes; any other value (! and a
			// command) runs a program
			value, err := config("--get-all", name)
			for _, v := range strings.Split(strings.TrimSpace(string(value)), "\n") {
				blocked = blocked || err != nil || !slices.Contains([]string{"checkout", "rebase", "merge", "none"}, strings.ToLower(strings.TrimSpace(v)))
			}
		}
		if blocked {
			return refused("repository Git setting %s names a program", key)
		}
	}
	return nil
}

// writeTest refuses links in the base export. Root confines the write even if a component changes.
func writeTest(dir, name string, data []byte, mode os.FileMode) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	parts := strings.Split(filepath.ToSlash(name), "/")
	for i := range parts {
		part := filepath.Join(parts[:i+1]...)
		st, err := root.Lstat(part)
		if err == nil && st.Mode()&os.ModeSymlink != 0 {
			return refused("base test path contains a symlink: %s", name)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if i < len(parts)-1 && errors.Is(err, fs.ErrNotExist) {
			if err := root.Mkdir(part, 0o700); err != nil {
				return err
			}
		}
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Chmod(mode), f.Close())
}

// push checks the actual work tree's destinations and current authority immediately before every push.
func (s *Ship) push(ctx context.Context, p Package, dir string, args ...string) (string, error) {
	t, err := s.Gate.Repository(ctx, p.Dir)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(t.Repo, p.Repo) {
		return "", refused("the push destination is not the package's repository")
	}
	actual, err := originRepository(ctx, dir)
	if err != nil {
		return "", err
	}
	source, err := originRepository(ctx, p.Dir)
	if err != nil || actual != source {
		return "", refused("the host clone's destination changed")
	}
	for _, arg := range args {
		candidate, ref, ok := strings.Cut(arg, ":")
		// A journaled rollback restores commits already published by this
		// repository. Its push still passes every repository gate above.
		if p.State != RollingBack && ok && (ref == "refs/heads/"+p.Branch || ref == "refs/heads/"+p.Base) {
			if err := s.checkPublicPatch(ctx, p, candidate); err != nil {
				return "", err
			}
		}
	}
	return s.git(ctx, dir, append([]string{"push", "--no-follow-tags"}, args...)...)
}

// ShellQuote is s as one POSIX shell word: a configured executable path in Git's credential helper, a word of a note's
// command line.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
