package loop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agent-sh/momentum/internal/detect"
	"github.com/agent-sh/momentum/internal/plain"
	"github.com/agent-sh/momentum/internal/sandbox"
	"github.com/agent-sh/momentum/internal/store"
)

const buildSchema = `{"type":"object","additionalProperties":false,
"required":["summary","test_command","title","body","rollback","signal","window","lesson"],
"properties":{"summary":{"type":"string"},
"test_command":{"type":"array","items":{"type":"string"},"description":"The program and its arguments, one word each, such as [\"go\", \"test\", \"./internal/x\", \"-run\", \"TestY\"]. The host runs it in the sandbox without a shell, on BASE with only the change's test files (it must fail) and on the change (it must pass). Not a description of the test."},
"title":{"type":"string"},
"body":{"type":"string"},"rollback":{"type":"string"},"window":{"type":"string"},"lesson":{"type":"string","description":"One line of at most 300 characters: what a later agent should know from this case, or empty. A multi-line lesson is joined into one line; one longer than 300 characters is dropped."},"installed":{"type":"string"},
"signal":{"type":"object","additionalProperties":false,"required":["source","kinds","match"],
"properties":{"source":{"type":"string"},"kinds":{"type":"array","items":{"type":"string"}},
"tool":{"type":"string"},"harness":{"type":"string"},"match":{"type":"array","items":{"type":"string"}}}},
"out_of_reach":` + outOfReachSchema + `}}`

type BuildReport struct {
	Summary   string   `json:"summary"`
	Test      []string `json:"test_command"` // the program and its arguments; the host runs them without a shell
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Rollback  string   `json:"rollback"`
	Window    string   `json:"window"`
	Lesson    string   `json:"lesson"`
	Signal    Signal   `json:"signal"`
	Installed string   `json:"installed,omitempty"`
	// OutOfReach is the answer that the case's fix needs a path no change may touch, given instead of a change.
	OutOfReach *OutOfReach `json:"out_of_reach,omitempty"`
}

func buildReport(raw []byte) (BuildReport, error) {
	var report BuildReport
	if len(raw) > runFileMax {
		return report, errors.New("build report exceeds the report limit")
	}
	var probe struct {
		Test json.RawMessage `json:"test_command"`
	}
	if json.Unmarshal(raw, &probe) == nil && len(probe.Test) > 0 && !bytes.HasPrefix(bytes.TrimSpace(probe.Test), []byte("[")) &&
		!bytes.Equal(bytes.TrimSpace(probe.Test), []byte("null")) {
		return report, refused(`the test command is no list of words: give the program and its arguments as a list, such as ["go", "test", "./..."], which the host runs in the sandbox`)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&report); err != nil {
		return report, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return report, err
	}
	for _, name := range []string{"summary", "test_command", "title", "body", "rollback", "signal", "window", "lesson"} {
		if value, ok := fields[name]; !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return report, errors.New("build report has a missing required field")
		}
	}
	if report.OutOfReach != nil {
		return outOfReachReport(report)
	}
	for _, text := range []string{report.Summary, report.Title, report.Body, report.Rollback, report.Window} {
		if strings.TrimSpace(text) == "" {
			return report, errors.New("build report has an empty required field")
		}
	}
	if _, err := Argv(report.Test); err != nil {
		return report, err
	}
	if len(report.Body) > 64<<10 {
		return report, errors.New("proposal body exceeds its limit")
	}
	report.Lesson = lessonLine(report.Lesson)
	return report, nil
}

// lessonGiven reports whether a raw build report gave a lesson with text in it.
func lessonGiven(raw []byte) bool {
	var v struct {
		Lesson string `json:"lesson"`
	}
	return json.Unmarshal(raw, &v) == nil && strings.TrimSpace(v.Lesson) != ""
}

// lessonLine is a report's lesson as the proposal keeps it: its lines joined into one, or nothing when that is longer
// than 300 characters. The lesson is advice the case may publish when it closes as improved, not part of the change, so
// one that breaks its form drops alone and the build goes on.
func lessonLine(text string) string {
	line := strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(line) > 300 {
		return ""
	}
	return line
}

func planWindow(text string) (time.Duration, error) {
	if strings.HasSuffix(text, "d") {
		n, err := time.ParseDuration(strings.TrimSuffix(text, "d") + "h")
		if err != nil || n > time.Duration(1<<63-1)/24 {
			return 0, refused("invalid measurement window %q: give whole weeks, such as 7d or 14d", plainClip(text, 40))
		}
		return n * 24, nil
	}
	d, err := time.ParseDuration(text)
	if err != nil {
		return 0, refused("invalid measurement window %q: give whole weeks, such as 7d or 14d", plainClip(text, 40))
	}
	return d, nil
}

const repoAction = "build repository"

var repoName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// recordError is a case's own stored record that cannot be read: the pass skips that case, not its family.
type recordError struct{ err error }

func (e recordError) Error() string { return e.err.Error() }
func (e recordError) Unwrap() error { return e.err }

// prepareBuild readies a case's package for a build of kind at source (a repository's checkout, or a configuration
// file's name): it prepares a new one when the case has none or its package ended (mayPrepare), keeps working one of
// the same target, and holds while one of another target has not ended. The build paths and nothing else decide it
// here.
//
// A repository's place is its identity, as the gate resolves the source (a worktree or a subdirectory of a checkout is
// its repository's), which prepareBuild returns.
func (s *Ship) prepareBuild(ctx context.Context, c store.Case, kind, source string, tip *repoTip, copied string) (Package, string, error) {
	p, had, err := s.Load(c.ID)
	if err != nil {
		return p, "", err
	}
	place := source
	if had {
		if err := s.recoverTransition(ctx, c); err != nil {
			return p, place, err
		}
		p, had, err = s.Load(c.ID)
		if err != nil {
			return p, place, err
		}
	}
	if kind == KindRepo {
		t, err := s.Gate.Repository(ctx, source)
		if err != nil {
			return p, "", err
		}
		place = t.Repo
		if had && !ended(p) && p.Kind == KindRepo && t.Dir == p.Dir && !strings.EqualFold(t.Repo, p.Repo) {
			// the same checkout, which the gate now names as another repository: no new package rests on that
			return p, place, refused("the case's repository changed after preparation")
		}
	}
	if had && p.Kind == KindRepo && samePlace(p, kind, place) && oldEpisode(c, p) && (p.PR != "" || p.PublishedHead != "" || p.PendingHead != "") {
		p, err = s.continueRepository(ctx, c, p)
		return p, place, err
	}
	if prepare, err := mayPrepare(c, p, had, kind, place, false); err != nil || !prepare {
		return p, place, err
	}
	if kind == KindConfig {
		p, err = s.PrepareConfig(ctx, c.ID, source, copied)
	} else {
		p, err = s.prepare(ctx, c.ID, source, tip, false)
	}
	return p, place, err
}

// wrote is a crash point after a write of a package's lifecycle transition: a test's Crash hook may stop the step
// there, as a crash would.
func (s *Ship) wrote(point string) error {
	if s.Crash == nil {
		return nil
	}
	return s.Crash(point)
}

// unfinished says a package has not reached a proposal a person or a merge ends: prepared, checked or revising, or a
// configuration proposal, which its case's close ends.
func unfinished(p Package) bool {
	return p.State == Prepared || p.State == Checked || p.State == Revising || p.Kind == KindConfig && p.State == Proposed
}

// ended says a package's change has ended (rolled back, kept, or withdrawn): a new package may take its place, and
// archives it. Changes still landing, measuring or rolling back keep their receipt.
func ended(p Package) bool {
	return p.State == RolledBack || p.State == Kept || p.State == Withdrawn
}

// samePlace says a package works on kind at place: a repository's identity, or a configuration file's name.
func samePlace(p Package, kind, place string) bool {
	if p.Kind != kind {
		return false
	}
	if kind == KindConfig {
		return p.Target == place
	}
	return strings.EqualFold(p.Repo, place)
}

// mayPrepare says whether a case's package (old, had) lets a new package of kind at place be prepared: there is none,
// or it ended. A changed target can be staged while the preceding package still exists.
// Retirement checks its outward state before switching. An active landing or rollback retains its package.
func mayPrepare(c store.Case, old Package, had bool, kind, place string, owner bool) (bool, error) {
	switch {
	case !had:
		return true, nil
	case old.State == Withdrawn && old.PR != "":
		return false, refused("case %s's hand landing withdrawal is not finished yet: the next selection finishes it", c.ID)
	case ended(old):
		return true, nil
	case old.State == Landing || old.State == Landed:
		return false, refused("case %s's change for %s is %s: its measurement ends it, or momentum ship rollback %s", c.ID, placeName(old), old.State, c.ID)
	case old.State == RollingBack:
		return false, refused("case %s's rollback must finish before another package starts", c.ID)
	case !samePlace(old, kind, place):
		return true, nil
	case oldEpisode(c, old) && (old.Kind == KindConfig || old.PR == "" && old.PublishedHead == "" && old.PendingHead == ""):
		return true, nil
	case owner:
		return false, refused("case %s has a package already (in %s)", c.ID, old.State)
	}
	return false, nil
}

// placeName is a package's place as a person names it: a repository, or a configuration file under the home.
func placeName(p Package) string {
	if p.Kind == KindConfig {
		return "~/" + p.Target
	}
	return p.Repo
}

// unfinishedPrefix begins the reason of a hold for a package of another place than the case's fix (unfinishedHold),
// whose note a week raises (raiseHold).
const unfinishedPrefix = "its unfinished change for "

// unfinishedHold is why a case whose package has not ended waits while its investigation names another place (kind,
// place): a static reason, which reads nothing, and names only what ends the package in its state. A repository's
// change ends with its owner's withdrawal (ship withdraw, once no pull request of it is open), with a person's merge of
// a hand landing's request, or with ship land for a proposal reviewed clean; a configuration proposal ends with its
// case's close, or the owner's withdrawal. The next pass then prepares the fix in place.
func unfinishedHold(c store.Case, old Package, kind, place string) string {
	next := place
	if kind == KindConfig {
		next = "~/" + place
	}
	if old.Kind == KindConfig {
		return fmt.Sprintf("%s%s must end first, before its fix in %s: momentum ship withdraw --case %s withdraws it, and the next pass "+
			"prepares the fix; or momentum case close %s closes the case and withdraws it", unfinishedPrefix, placeName(old), next, c.ID, c.ID)
	}
	ends := fmt.Sprintf("momentum ship withdraw --case %s withdraws it once no pull request of it is open, and the next pass prepares the fix", c.ID)
	switch {
	case len(old.Hand) > 0 && old.PR != "":
		ends += "; or a person lands its pull request by hand, which the next pass records, and its measurement decides the case"
	case old.State == Proposed && old.Clean():
		ends += fmt.Sprintf("; or momentum ship land %s lands it, and its measurement decides the case", c.ID)
	}
	return fmt.Sprintf("%s%s must end first, before its fix in %s: %s", unfinishedPrefix, placeName(old), next, ends)
}

// caseTarget is where the investigation of the case's episode put its fix: a repository's name, or a configuration
// file's home-relative path.
func (r *Runner) caseTarget(ctx context.Context, c store.Case) (string, string, error) {
	repo, config, _, err := r.caseFixPlace(ctx, c)
	return repo, config, err
}

// caseFixPlace is caseTarget with the place the investigation named for a fix that is in neither: a file outside
// the loop's repositories, another project, a program maintained elsewhere, a setting of the owner's.
func (r *Runner) caseFixPlace(ctx context.Context, c store.Case) (repo, config, place string, err error) {
	entries, err := r.Store.CaseLog(ctx, c.ID)
	if err != nil {
		return "", "", "", err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Action != repoAction {
			continue
		}
		var record struct {
			Repo    string `json:"repo"`
			Config  string `json:"config"`
			Place   string `json:"place"`
			Episode int64  `json:"episode"`
		}
		if err := json.Unmarshal([]byte(entries[i].Detail), &record); err != nil {
			return "", "", "", recordError{err}
		}
		if record.Episode != c.Episode {
			return "", "", "", nil
		}
		if record.Repo != "" && !repoName.MatchString(record.Repo) {
			return "", "", "", recordError{errors.New("invalid investigation repository name")}
		}
		if record.Config != "" {
			if _, err := configTargetName(record.Config); err != nil || record.Repo != "" {
				return "", "", "", recordError{errors.New("invalid investigation configuration path")}
			}
		}
		if record.Repo != "" || record.Config != "" {
			record.Place = ""
		}
		return record.Repo, record.Config, plainClip(plain.Line(record.Place), placeMax), nil
	}
	return "", "", "", nil
}

// noRepoHold is the hold of a case in testing whose investigation named no place for its fix, and elsewherePrefix
// opens the hold of one whose investigation named a place the loop does not build in.
const (
	noRepoHold      = "waits for a repository: the investigation named none"
	elsewherePrefix = "its fix is out of the loop's reach: "
)

// repoHold is the hold of a case in testing with no repository or configuration file to build in, by the place its
// investigation named for the fix.
func repoHold(place string) string {
	if place == "" {
		return noRepoHold
	}
	return elsewherePrefix + place
}

// waitingRepoNote is the report's note of a case in testing whose investigation named no repository, by its hold.
// A fix the investigation placed elsewhere says where and what it is: an agent or the owner makes it there.
func waitingRepoNote(c store.Case, hold string, at time.Time) store.Note {
	n := store.Note{ID: repoNoteID(c.ID), Kind: store.NoteProblem, Importance: store.ImportanceLow,
		Title:  "The loop's case " + c.ID + " waits for a repository",
		Detail: "The investigation named no code repository or configuration file. The case stays in testing without a build run.", At: at}
	if rest, ok := strings.CutPrefix(hold, followPrefix); ok {
		// nothing here is a person's to do: the note says where the fix is built and what ends the wait
		root, _, _ := strings.Cut(rest, ":")
		n.Title = "The loop's case " + c.ID + " follows case " + root + ": one cause"
		where := "The fix is built under that case, and none here. "
		if strings.HasSuffix(hold, followPlaced) {
			where = "That case's fix is a person's to make, and nothing is built here. "
		}
		n.Detail = "Its investigation found the cause that case " + root + " holds. " + where +
			"When case " + root + " closes with its problem gone, this case closes with it; when it closes any other way, reopens or comes to hold another cause, this case is investigated again. " +
			"While case " + root + " waits for a person, so does this one."
		return n
	}
	if place, ok := strings.CutPrefix(hold, elsewherePrefix); ok {
		n.Title = plainClip("The fix for case "+c.ID+" is outside the loop's reach: "+place, 120)
		if strings.Contains(place, SelfRepo) {
			// a path of the loop's own repository that no build may change: as high in the report as the hold for a
			// person that a build's out-of-reach answer leaves, which this takes the place of
			n.Importance = store.ImportanceNormal
		}
		done := "momentum case close " + c.ID + " --reason already-solved --why WHY"
		if c.Family == store.HealthFamily { // which closes naming what fixed it
			done = "momentum case close " + c.ID + " --reason already-solved --fix REF --why WHY"
		}
		// what to do comes first, then the fix: a short view keeps the start, and the title already names the place
		n.Detail = "The loop cannot build this fix. Make the change and close the case (" + done + "), or decline it (--reason not-worth-it)."
		if fix := plainClip(plain.Line(c.NextTest), 350); holdsText(fix) && fix != fixNotStated {
			n.Detail += " The fix: " + sentence(fix)
		}
		n.Detail += " Where: " + sentence(place)
	}
	return n
}

func (r *Runner) buildPackage(ctx context.Context, c store.Case, run store.LoopRun) (Package, error) {
	if r.Ship == nil {
		return Package{}, errors.New("build needs the host ship tool")
	}
	name, target, err := r.caseTarget(ctx, c)
	if err != nil {
		return Package{}, err
	}
	if target != "" {
		return r.buildConfigPackage(ctx, c, run, target)
	}
	var source string
	var read RepoInput
	for _, repo := range r.pass.manifest.Repositories {
		if repo.Name == name && repo.Error == "" {
			source, read = repo.Source, repo
		}
	}
	if name == "" || source == "" {
		return Package{}, refused("the investigation's repository is not an admitted read_dirs repository")
	}
	// The build's host clone is made from, and refreshed from, origin's mirror as this pass read it: fetched now, or as
	// it was last fetched. Without such a mirror (no fetch ever completed, or no origin to fetch) the build waits.
	if read.mirror == "" {
		return Package{}, mirrorHold(name, read.class)
	}
	tip := repoTip{dir: read.mirror, branch: read.Branch, commit: read.Commit, identity: read.identity}
	// a mirror that holds this pass's fetch ends what held the case's builds for their base, whatever the build does
	// next; a mirror's last fetch serves a private base alone (below), so it ends them only once the build goes on
	fresh := read.Fallback == ""
	if fresh {
		if err := r.endBaseNotes(ctx, c.ID, baseFetched); err != nil {
			r.logf("base notes of %s: %v", c.ID, err)
		}
	}
	p, repo, err := r.Ship.prepareBuild(ctx, c, KindRepo, source, &tip, "")
	if err != nil {
		return p, err
	}
	unlock, err := r.Ship.lock(ctx, c.ID)
	if err != nil {
		return p, err
	}
	defer unlock()
	p, had, err := r.Ship.Load(c.ID)
	if err != nil {
		return p, err
	}
	if !had || (p.State != Prepared && p.State != Checked && p.State != Revising) {
		return p, refused("the package is not ready for a build")
	}
	if !strings.EqualFold(repo, p.Repo) {
		return p, refused("the case's repository changed after preparation")
	}
	// The build's base is the default branch as the pass's mirror holds it, at the pass's snapshot while the branch
	// holds it, not the one the package was prepared at.
	if p, err = r.Ship.buildBase(r.Ship.gitContext(shipContext(ctx, p.Case)), p, tip); err != nil {
		return p, err
	}
	// The build tree holds the base commit's tree and one commit, no history. A public repository's base commit is
	// the default branch its remote serves to anyone, so the scrubber has nothing to keep from the run there, and
	// masking would break the build. Any other tree (its objects, refs and configuration) is scanned before it is
	// mounted: one the scrubber would change is never mounted.
	public, err := r.Ship.publicBase(r.Ship.gitContext(shipContext(ctx, p.Case)), p)
	if err != nil {
		removeInputTree(p.Work)
		return p, err
	}
	// The public rule rests on the branch as the remote serves it now: only this pass's fetch says that. With the
	// mirror's last fetch alone, a public base (one a force-push may have purged since) waits for the pass.
	if public && !fresh {
		removeInputTree(p.Work)
		return p, mirrorHold(name, read.class)
	}
	if !fresh {
		if err := r.endBaseNotes(ctx, c.ID, baseFetched); err != nil {
			r.logf("base notes of %s: %v", c.ID, err)
		}
	}
	if !public {
		if err = checkCloneObjects(ctx, p.Work); err != nil {
			removeInputTree(p.Work) // unscanned, it stays out of storage a later step might read
			if errors.Is(err, errNeedsScrubbing) {
				return p, refused("the repository %s is not public and its base holds text the scrubber would mask, so its build tree cannot be mounted", name)
			}
			return p, err
		}
	}
	return r.mountBuild(ctx, c, run, p)
}

// buildConfigPackage readies a configuration package's build tree: prepared from the target as the host reads it now,
// which must be the text the run's /ro/config copy holds, and checked again before the tree is mounted. A package not
// yet proposed whose file changed since its preparation is built on the file as it is.
func (r *Runner) buildConfigPackage(ctx context.Context, c store.Case, run store.LoopRun, target string) (Package, error) {
	name, err := configTargetName(target)
	if err != nil {
		return Package{}, err
	}
	copied := ""
	if r.pass != nil {
		for _, f := range r.pass.manifest.Configuration.Files {
			if f.Path == name {
				copied = f.SHA256
			}
		}
	}
	if copied == "" {
		// known only once the inputs are built, so selection cannot hold it: a refusal its runs count (the stop rule)
		return Package{}, refused("the run's configuration copy left out %s: the run could not read the file it would change", name)
	}
	p, _, err := r.Ship.prepareBuild(ctx, c, KindConfig, name, nil, copied)
	if err != nil {
		return p, err
	}
	unlock, err := r.Ship.lock(ctx, c.ID)
	if err != nil {
		return p, err
	}
	defer unlock()
	p, had, err := r.Ship.Load(c.ID)
	if err != nil {
		return p, err
	}
	if !had || p.Kind != KindConfig || (p.State != Prepared && p.State != Checked && p.State != Revising) {
		return p, refused("the package is not ready for a build")
	}
	if name != p.Target || p.TargetBase == "" {
		return p, refused("the case's configuration target changed after preparation")
	}
	// every check selection made, again (targetReady); the scrubber's comes before the copy's hash, since the run's copy
	// of a masked file is the scrubbed text, whose hash says nothing of the file
	d, cur, err := r.Ship.targetReady(ctx, p.Target)
	if err != nil {
		return p, err
	}
	d.Close()
	switch {
	case copied != cur.SHA256:
		return p, &shipHold{err: refused("%s changed since the run's configuration copy was made: the next pass builds on it", p.Target)}
	case cur.SHA256 != p.TargetBase:
		// the file changed before the change was proposed: the build is on the file as it is
		if p, err = r.Ship.refreshConfigBase(ctx, p, cur); err != nil {
			return p, err
		}
	}
	if err = r.Ship.freshRunClone(shipContext(ctx, p.Case), &p); err != nil {
		return p, err
	}
	if err = checkCloneObjects(ctx, p.Work); err != nil {
		removeInputTree(p.Work)
		if errors.Is(err, errNeedsScrubbing) {
			return p, &shipHold{err: refused("the configuration file %s holds text the scrubber would mask", p.Target)}
		}
		return p, err
	}
	return r.mountBuild(ctx, c, run, p)
}

// mountBuild moves a scanned run clone into the run's storage, where it is mounted at /work.
func (r *Runner) mountBuild(ctx context.Context, c store.Case, run store.LoopRun, p Package) (Package, error) {
	if err := os.MkdirAll(run.Dir, 0700); err != nil {
		return p, err
	}
	work := filepath.Join(run.Dir, "work")
	// run.Dir is newly generated host storage and has not been mounted.
	if err := os.Rename(p.Work, work); err != nil {
		return p, err
	}
	p.Work, p.Check, p.State = work, nil, Prepared
	if err := r.Ship.saveAuthorized(ctx, &p); err != nil {
		return p, err
	}
	_, _, err := r.Store.DoneNote(ctx, "loop-repo:"+store.IDPart(c.ID), r.now())
	if errors.Is(err, store.ErrNoNote) {
		err = nil
	}
	return p, err
}

// returnWork moves the case's build tree back to the case's work directory when it is in runDir, a prepared build's
// run directory about to be removed because the build was never reserved, and saves the package naming it there. It
// takes the case's lock, so no ship step reads the package between the move and the save. A tree elsewhere stays.
// stays says the tree is still in runDir (the lock was held, the package could not be read, the move failed), so
// runDir must stay too; an error then or after the move says where the tree is.
func (s *Ship) returnWork(ctx context.Context, caseID, runDir string) (stays bool, err error) {
	unlock, err := s.lock(ctx, caseID)
	if err != nil {
		return true, fmt.Errorf("its tree stays in %s: %w", runDir, err)
	}
	defer unlock()
	p, had, err := s.Load(caseID)
	if err != nil {
		return true, fmt.Errorf("its tree stays in %s: %w", runDir, err)
	}
	if !had || p.Work == "" || !within(runDir, p.Work) {
		return false, nil
	}
	work, named := s.packageWork(p), p.Work
	if _, err := os.Lstat(named); errors.Is(err, fs.ErrNotExist) {
		// no tree is in runDir: an earlier move put it in the work directory and could not save the package, which then
		// is all that is left to do, or it is gone (the next build makes it again, freshRunClone)
		if _, err := os.Lstat(work); err != nil {
			return false, nil
		}
		p.Work = work
		if err := s.saveAuthorized(ctx, &p); err != nil {
			return false, fmt.Errorf("its tree is in %s, but its package, which names %s, was not saved: %w", work, named, err)
		}
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(work), 0o700); err != nil {
		return true, fmt.Errorf("its tree stays in %s: %w", named, err)
	}
	if err := removeAll(work); err != nil {
		return true, fmt.Errorf("its tree stays in %s: %w", named, err)
	}
	if err := os.Rename(named, work); err != nil {
		return true, fmt.Errorf("its tree stays in %s: %w", named, err)
	}
	p.Work = work
	if err := s.saveAuthorized(ctx, &p); err != nil {
		return false, fmt.Errorf("its tree is in %s, but its package, which names %s, was not saved: %w", work, named, err)
	}
	return false, nil
}

// returnTrees gives back, with returnWork, every case's build tree that is in dir. It passes over a package that
// cannot be read or whose case the store does not know, and says which with why (a build tree it names is made again
// at its next build, freshRunClone); it fails when the packages cannot be listed, or a tree cannot go back, so dir
// stays.
func (s *Ship) returnTrees(ctx context.Context, dir string) (passed map[string]string, err error) {
	entries, err := os.ReadDir(filepath.Join(s.Dir, "packages"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pass := func(name, why string) {
		if passed == nil {
			passed = map[string]string{}
		}
		passed[name] = why
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p, had, err := s.Load(e.Name())
		if err != nil {
			pass(e.Name(), "it cannot be read: "+err.Error())
			continue
		}
		if !had || p.Work == "" || !within(dir, p.Work) {
			continue
		}
		stays, err := s.returnWork(ctx, p.Case, dir)
		if stays && errors.Is(err, store.ErrNoCase) { // returnWork takes the case's lock, which needs the case
			pass(e.Name(), "the store knows no case "+p.Case)
			continue
		}
		if stays {
			return passed, err
		}
		if err != nil {
			s.logf("build tree of %s: %v", p.Case, err)
		}
	}
	return passed, nil
}

func stageFailure(res Result, key string, err error) (Result, error) {
	var wait *waitingPlan
	if errors.As(err, &wait) {
		err = &shipHold{err: err}
	}
	if held(err) {
		return res, &buildStageError{key: key, err: err}
	}
	res.Status, res.Failure = store.RunFailed, key
	res.Text = key + ": " + err.Error()
	res.Cause = stageCause(key, err)
	return res, nil
}

// stageFailureIn is a build stage's failure as stageFailure keeps it, unless the pass was told to stop meanwhile and the
// failure is the host's (a host stage's, or a host error at a refusal stage): the run is then stopped, which says
// nothing of the host or the build. A hold and the build's own refusal stay what they are.
func stageFailureIn(ctx context.Context, res Result, key string, err error) (Result, error) {
	if ctx.Err() == nil || held(err) || !slices.Contains(hostStages, key) && stageCause(key, err) != hostCause {
		return stageFailure(res, key, err)
	}
	res.Status, res.Failure, res.Cause = store.RunFailed, "stopped", ""
	res.Text = key + ": the pass was told to stop: " + err.Error()
	return res, nil
}

// notStartedMarker is the file in a build's host directory from its preparation (prepareRun, before its reservation)
// until its agent is about to start: a process that dies in between leaves it, and endStale ends that run at no cost.
const notStartedMarker = "agent-not-started"

// heldBeforeAgent says a build was held at the capacity gate before its agent started, having spent nothing: its
// reservation is released with no receipt, and its run's directories go once its build tree is back (completeStep).
func heldBeforeAgent(res Result, err error) bool {
	var busy *busyMachine
	return held(err) && errors.As(err, &busy) && !res.Started && res.USD == 0 && res.RelayAdmitted == 0
}

// paidCheck is a check's error after the build's agent ran and was paid for. A machine with no room for the test then
// is no hold: a hold keeps no run, drops the report and the patch, and the next pass pays for another agent run, until
// the case's budget is gone with nothing counted. It is the host's error at the check, which the stop rule counts on
// the stage, so two stop the case. Holds happen only at the gate before the agent.
func paidCheck(err error) error {
	var busy *busyMachine
	if held(err) && errors.As(err, &busy) {
		return busy
	}
	return err
}

type buildStageError struct {
	key string
	err error
}

func (e *buildStageError) Error() string { return e.key + ": " + e.err.Error() }
func (e *buildStageError) Unwrap() error { return e.err }

func (r *Runner) build(ctx context.Context, c store.Case, run store.LoopRun) (Result, error) {
	inv, manifest, err := r.preparedInvocation(run, buildSchema)
	if err != nil {
		return stageFailureIn(ctx, Result{}, "build inputs", err)
	}
	binds, env, err := r.Toolchains.inputs()
	if err != nil {
		return stageFailureIn(ctx, Result{}, "build toolchains", err)
	}
	inv.Binds, inv.Env = append(inv.Binds, binds...), env
	// the build's check needs room: a machine with none holds the build before its agent spends anything, and a gate
	// that cannot run fails it there, at no cost, as the host's error at the check, which the stop rule counts; a pass
	// told to stop meanwhile ends the build there, stopped
	if r.Ship == nil {
		return stageFailureIn(ctx, Result{}, "build package", errors.New("build needs the host ship tool"))
	}
	// The gate waits in the build's own turn, beside the other families' builds and investigations, so its wait holds
	// none of them. The marker prepareRun wrote stays until the agent is about to start; a hold's goes with the run's
	// directories once its reservation is released (completeStep), so a process that dies anywhere before the agent
	// ends the run at no cost.
	waiting := filepath.Join(HostDir(run.Dir), notStartedMarker)
	unmark := func() error {
		if err := os.Remove(waiting); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("the agent-not-started marker cannot be removed: %w", err)
		}
		return nil
	}
	if err := r.Ship.Sandbox.room(ctx); err != nil {
		if !held(err) {
			// no hold: the run ends now, at no cost and with no start
			if err := unmark(); err != nil {
				r.logf("build %s: %v", c.ID, err)
			}
			if ctx.Err() == nil {
				r.logf("build %s: the capacity gate failed before its agent: %v%s", c.ID, err, gateWords(err))
				if err := r.endCapacityNote(ctx, c.ID, gateBroke); err != nil {
					r.logf("capacity note of %s: %v", c.ID, err)
				}
			}
		}
		return stageFailureIn(ctx, Result{}, "build check", err)
	}
	if err := r.endCapacityNote(ctx, c.ID, roomFound); err != nil {
		r.logf("capacity note of %s: %v", c.ID, err)
	}
	// with the marker in place, a kill during the agent would end its paid run at no cost: a marker that cannot go
	// fails the build here, before the agent, as the host's error at no cost
	if err := unmark(); err != nil {
		return stageFailureIn(ctx, Result{}, "build run", err)
	}
	res, err := r.Agent.RunOrFallback(ctx, inv)
	res.InputSummary = manifest.Summary()
	if brokerOutage(res, err) {
		return stageFailureIn(ctx, res, "broker", err)
	}
	if err != nil {
		return stageFailureIn(ctx, res, "build run", err)
	}
	if exitedBeforeStart(res) {
		// a harness that does not start: the host's at build run, at no cost and with no start, which the stop rule
		// counts on the stage
		return stageFailureIn(ctx, res, "build run", neverStarted(res))
	}
	if res.Status != store.RunOK {
		return res, nil
	}
	report, err := buildReport(res.Report)
	if err != nil {
		return stageFailureIn(ctx, res, "build report", err)
	}
	if report.Lesson == "" && lessonGiven(res.Report) {
		r.logf("build %s: its lesson is over 300 characters, so the proposal has none", c.ID)
	}
	p, ok, err := r.Ship.Load(c.ID)
	if err != nil || !ok {
		return stageFailureIn(ctx, res, "build package", firstError(err, "package is absent"))
	}
	if p.Kind == KindConfig && report.Installed != "" {
		return stageFailureIn(ctx, res, "build report", refused("a configuration change is in effect in its own file: it names no installed file"))
	} else if err := r.Ship.installedReadable(report.Installed); err != nil {
		return stageFailureIn(ctx, res, "build report", err)
	}
	// Reject stale or merged case reports before any host side effect.
	current, err := r.Store.CaseByID(ctx, c.ID)
	if err != nil || current.Episode != run.CaseEpisode || current.Into != "" || current.Status != store.CaseTesting {
		return stageFailureIn(ctx, res, "build authority", firstError(err, "case changed during the build"))
	}
	if report.OutOfReach != nil {
		return r.outOfReach(ctx, c, run, res, p, *report.OutOfReach)
	}
	patch, err := r.patchUnit(ctx, run, p)
	if err != nil {
		return stageFailureIn(ctx, res, "build patch", err)
	}
	// One confined read. Check and Propose share its immutable byte snapshot.
	data, err := readPatch(patch)
	if err != nil {
		return stageFailureIn(ctx, res, "build patch", err)
	}
	snapshot := Patch{data: data}
	// a change to the loop's own detectors is replayed over the pass's copy of the store (selfReplay)
	r.Ship.ReplayStore = r.passStore()
	defer func() { r.Ship.ReplayStore = "" }()
	if _, err := r.Ship.CheckArgs(ctx, c.ID, report.Test, nil, snapshot); err != nil {
		return stageFailureIn(ctx, res, "build check", paidCheck(err))
	}
	window, err := planWindow(report.Window)
	if err != nil {
		return stageFailureIn(ctx, res, "build propose", err)
	}
	_, err = r.Ship.Propose(ctx, c.ID, Proposal{Title: report.Title, Body: report.Body, Rollback: report.Rollback,
		Lesson: report.Lesson, Signal: report.Signal, Window: window, Installed: report.Installed}, snapshot)
	if err != nil {
		return stageFailureIn(ctx, res, "build propose", err)
	}
	return res, nil
}

// passStore is the pass's scrubbed copy of the store, when the pass made one, else "".
func (r *Runner) passStore() string {
	if r.pass == nil || r.pass.err != nil || r.pass.dir == "" {
		return ""
	}
	path := filepath.Join(r.pass.dir, "store.sqlite")
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return path
}

func firstError(err error, message string) error {
	if err != nil {
		return err
	}
	return errors.New(message)
}

// patchSpec is a fixed data-export job. It has no harness, relay or host input.
func patchSpec(run store.LoopRun, p Package, host string) (sandbox.Spec, error) {
	// The run clone is a build tree: its one commit, WorkBase, holds BaseCommit's tree, so a diff against it applies
	// to BaseCommit on the host.
	if !regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`).MatchString(p.WorkBase) {
		return sandbox.Spec{}, errors.New("patch base is not a commit id")
	}
	env := map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_ATTR_SOURCE": "4b825dc642cb6eb9a060e54bf8d69288fbee4904", "GIT_ATTR_NOSYSTEM": "1", "GIT_TERMINAL_PROMPT": "0"}
	pins := strings.Join(GitSafety(), " ")
	script := "git -C /work " + pins + " add -A && git -C /work " + pins +
		" diff --cached --binary --no-ext-diff --no-textconv --no-renames --src-prefix=a/ --dst-prefix=b/ " +
		p.WorkBase + " -- > /out/change.patch"
	return sandbox.Spec{Unit: "momentum-run-loop-patch-" + strings.TrimPrefix(runUnit(run.ID, run.Dir, ""), "momentum-run-loop-"),
		Host: host, Binds: []sandbox.Bind{{Src: p.Work, Dst: "/work", Write: true},
			{Src: filepath.Join(run.Dir, "out"), Dst: "/out", Write: true}},
		Dir: "/work", Env: env, Argv: []string{"/bin/sh", "-c", script}}, nil
}

func (r *Runner) patchUnit(ctx context.Context, run store.LoopRun, p Package) (Patch, error) {
	host := filepath.Join(HostDir(run.Dir), "patch")
	if err := hostDir(host); err != nil {
		return Patch{}, err
	}
	spec, err := patchSpec(run, p, host)
	if err != nil {
		return Patch{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, r.Budgets.RunTime)
	defer cancel()
	out, diag := Capture{Limit: MaxStream}, Capture{Limit: MaxStream}
	result, err := spec.Run(cctx, &out, &diag)
	if err != nil || result.Code != 0 || result.Failed || out.Over() || diag.Over() {
		return Patch{}, firstError(err, "patch unit did not export a patch")
	}
	return Patch{Dir: run.Dir, File: "out/change.patch"}, nil
}

// buildScope tells a build, before it starts, which paths of its repository the loop may land, which it may only
// propose for a person to land by hand, and which no change may touch (PathScope).
func buildScope(repo string) string {
	ci := strings.Join(ciPaths, ", ")
	if !strings.EqualFold(repo, SelfRepo) {
		return "Paths: the loop lands a change to any path of this repository except CI configuration (" + ci + "), which no change touches."
	}
	return "Paths: this is the loop's own repository. The loop lands a change itself when every path it touches is one of " +
		strings.Join(SelfLandable(), ", ") + " (each file's own test file with it), but not " + strings.Join(SelfHand(), ", ") + ". " +
		"In those paths a change may add files and tests, and the host reads its Go files: each must parse, add no comment the toolchain " +
		"reads (a //go: directive, a build constraint), and add no import its package does not already have but the standard library " +
		"(not " + strings.Join(riskyImports, ", ") + ") and this module's own packages; a test file must keep every test function it held, " +
		"and add no TestMain and no Skip, SkipNow or Skipf. The host then vets the whole module and runs the whole test suite of each " +
		"package the change touches: both must pass. A change to internal/detect/ is replayed over the last week of the stored " +
		"history with the base's detectors and with the change's: it may key events by other signatures, and it may stop keying the " +
		"events of this case's own signatures when they are no failures, but a change that stops keying events of any other signature " +
		"is refused. A change confined to internal/detect/ whose replay re-keys or drops every event of this case's own signatures is " +
		"judged by that replay, not by a forward count of its signal: the case closes as a detector fix once it is in effect. " +
		"A fix that needs other paths is still checked and reviewed, then proposed for a person to land by hand; the loop " +
		"never lands it. No change touches CI configuration (" + ci + ") or these, which the loop's judgment and authority rest on: " +
		strings.Join(ProposalProtected(), ", ") + " " + ownReachException + "."
}

// reviewPrompt is a review's task. It carries the paths the build was given (buildScope), so a reviewer knows what the
// build could change. A cause whose fix needs a path no change may touch, or anything outside the repository, is a low
// finding for a person: its where names that path in the repository, or the thing outside it by its kind, its fix is
// the change a person makes there, and no part of the finding or the summary names a host path. It lowers no other
// finding, and a change that is not worth landing without that fix is a high one. In the loop's own repository, a fix
// a hand landing may make is the build's to make.
func reviewPrompt(c store.Case, p Package) string {
	return fmt.Sprintf("Review case %s (%s): %s. Read /run/input/case.json, /run/input/change.patch and /run/input/package.json. "+
		"The proposed tree is read-only at /ro/change with no .git. /ro holds the shared pass inputs. "+
		"End with a nonempty summary, findings and reviewed_files naming every changed file once.\n"+
		"The build was given these paths. %s "+
		"A cause whose fix needs a path no change may touch, as named above, or anything outside this repository, is a "+
		"follow-up for a person: file it as a low finding whose where names that path in this repository, or the thing "+
		"outside it by its kind, and whose fix is the change a person makes there; no part of the finding or the summary "+
		"names a host path. The follow-up lowers no finding on what "+
		"this change does. When this change is not worth landing without that fix, for example because it changes nothing of "+
		"the case's problem, only hides its signal, or is wrong on its own, file a high finding that says so.", c.ID, c.Family, p.Title, buildScope(p.Repo)) + handReach(p)
}

// handReach is the review's sentence on the paths only a hand landing may change, which only the loop's own
// repository has.
func handReach(p Package) string {
	if !strings.EqualFold(p.Repo, SelfRepo) {
		return ""
	}
	text := " A fix in a path a hand landing may change is the build's to make, not a follow-up: rate a change that leaves it out as any change that misses part of its fix."
	if len(p.Hand) == 0 {
		text += selfReach
	}
	return text
}

// selfReach is the review's sentence on a change the loop lands in its own repository itself (no hand path): it
// may add a check or tighten one, and what makes a test prove less, or widens the loop's own reach, is a person's
// to decide. The host has read the change's declarations; what its functions do is the review's.
const selfReach = " The loop lands this change itself, with no person between. It may add a check or tighten one. File a high finding when " +
	"it makes a test prove less than it did (an old test's assertion loosened; a rule that tells a test run from a real one, by the " +
	"clock or by anything else; a function that sets a variable of another file; an added test that changes what a later test sees), " +
	"weakens a guard that keeps a session from being typed into or its owner from being woken, re-keys or drops detector events " +
	"beyond the case's own problem (the check's replay counts them), or widens what the loop may touch, land or spend: a person " +
	"lands such a change."

// refusalKeys are the build stages whose failure is the run's own output: its report, its patch, its check or its
// proposal. Preparation, inputs, toolchains and authority are the host's and tell a build nothing to change.
var refusalKeys = []string{"build report", "build patch", "build check", "build propose"}

// hostCause is the cause a run keeps for a failure of the host's own at a refusal stage: a network, git or gh error,
// a full disk. It is one fixed key, so the stop rule stops on the stage alone there, as for a host stage, and the
// stop keeps the stage's signature.
const hostCause = "host"

// stageCause is the one decision of whether a build's failure at a stage refused its own output, kept as the run's
// cause for the stop rule and for the next build's refusal.md (lastBuildRefusal). At a refusal stage, an unreadable
// report or the host's refusal (ErrRefused) keeps its error's text, and any other error there is the host's
// (hostCause). Another stage keeps none.
func stageCause(key string, err error) string {
	switch {
	case !slices.Contains(refusalKeys, key):
		return ""
	case key == "build report" || errors.Is(err, ErrRefused):
		return err.Error()
	}
	return hostCause
}

// causeMax is how many characters of a refusal's masked cause a run keeps whole. A longer one keeps its start and a
// short hash of the whole, so two causes that differ past it stay two.
const causeMax = 400

var (
	runIDText = regexp.MustCompile(`\b\d{8}-\d{6}-[0-9a-f]{8}\b`) // newRunID's form
	starRun   = regexp.MustCompile(`\*+`)                         // a value the scrubber masked, star by star
)

// refusalCause is the cause a run refused for its own output keeps for the stop rule: its cleaned error text, with
// what varies between two sightings of one cause masked as the detectors mask it (numbers, paths, hashes, quoted
// values), a run id as one id however many of its letters are digits, and a value the scrubber masked as one S
// however long it was. Two refusals for one cause compare equal, and two for different causes do not. hostCause and
// no cause stay as they are.
func refusalCause(text string) string {
	if text == "" || text == hostCause {
		return text
	}
	// 0x0 masks as an id (H), as a run id whose random part has a letter does
	m := starRun.ReplaceAllString(detect.Norm(runIDText.ReplaceAllString(text, "0x0"), math.MaxInt), "S")
	if utf8.RuneCountInString(m) <= causeMax {
		return m
	}
	sum := sha256.Sum256([]byte(m))
	tag := "~" + hex.EncodeToString(sum[:4])
	return string([]rune(m)[:causeMax-len(tag)]) + tag
}

// refusalStop says a run's build was refused for its own output at a refusal stage: the stop rule holds it only on
// an earlier refusal there for the same cause. A host error there (hostCause) is not one.
func refusalStop(run store.LoopRun) bool {
	return run.Step == StepBuild && slices.Contains(refusalKeys, run.Failure) && stopCause(run) != hostCause
}

// stopCause is the cause the stop rule compares for a run: its own, or hostCause for a refusal-stage run kept before
// causes were that its text tells as the host's (hostFailure), so the old host errors of a stage still hold as the
// new ones do, under the stage's signature.
func stopCause(run store.LoopRun) string {
	if run.Cause == "" && slices.Contains(refusalKeys, run.Failure) && hostFailure(run) {
		return hostCause
	}
	return run.Cause
}

// hostStages are the build stages whose failure is the host's or the harness's, not the build's output: the next
// build reads past them to the last refusal of its output.
var hostStages = []string{"build prepare", "build inputs", "build toolchains", "build run", "build package", "build authority"}

// actionPrepared is the case log line a package's preparation writes (Ship.prepare): it starts the package.
const actionPrepared = "prepared"

// buildSpan is the build runs a case's next build answers for, out of runs (newest first): those of its episode since
// its current package was prepared, back to the newest that passed every stage, which ends it. A build that passed
// every stage was proposed, so what was refused before it is behind the case, and a package this one replaced (a
// withdrawn hand landing, a rolled-back change) was another change. The next build's refusal.md (lastBuildRefusal)
// and the stop rule's match of a refusal (stopRuns) read only this span, so the two cannot drift apart.
func buildSpan(ctx context.Context, st *store.Store, c store.Case, runs []store.LoopRun) ([]store.LoopRun, error) {
	start, err := st.LastActionAt(ctx, c.ID, actionPrepared)
	if err != nil {
		return nil, err
	}
	var span []store.LoopRun
	for _, run := range runs {
		if run.Step != StepBuild || run.Status == store.RunRunning {
			continue
		}
		if run.CaseEpisode != c.Episode || runAt(run).Before(start) || run.Status == store.RunOK {
			break
		}
		span = append(span, run)
	}
	return span, nil
}

// stageText is the text a build's failure at its stage gave, from the stage's key on, or "" when its summary holds none.
func stageText(run store.LoopRun) string {
	i := strings.Index(run.Summary, run.Failure+": ")
	if i < 0 {
		return ""
	}
	return run.Summary[i:]
}

// hostFailure says a build failed at the host's hand, which tells it nothing of what it wrote: at a host stage, or
// with a host error at a refusal stage (hostCause, which stageCause decided; a run kept before causes were tells by
// its text, a refusal's starting with "refused").
func hostFailure(run store.LoopRun) bool {
	switch {
	case slices.Contains(hostStages, run.Failure), run.Cause == hostCause:
		return true
	case run.Cause != "" || run.Failure == "build report" || !slices.Contains(refusalKeys, run.Failure):
		return false
	}
	text := stageText(run)
	return text != "" && !strings.HasPrefix(text[len(run.Failure)+2:], "refused")
}

// lastBuildRefusal is why the host refused the case's newest build refused for its own output that the next build
// answers for (buildSpan), for the next build's inputs (refusal.md), reading past the builds that left no refusal of
// their output (the host's failures, hostFailure, and agent runs that ended without output), or "" when there is none.
func (r *Runner) lastBuildRefusal(ctx context.Context, c store.Case) (string, error) {
	// only runs that ran and ended on their own: a reservation the budgets refused, or a run the host ended, says
	// nothing of a build's output
	runs, err := r.Store.LoopRuns(ctx, store.RunFilter{Case: c.ID, Ran: true, Judged: true})
	if err != nil {
		return "", err
	}
	span, err := buildSpan(ctx, r.Store, c, runs)
	if err != nil {
		return "", err
	}
	for _, run := range span { // newest first
		if hostFailure(run) || run.Status != store.RunFailed || !slices.Contains(refusalKeys, run.Failure) {
			continue // no refusal of its output: the host's failure, or an agent run that left none (turns, a timeout)
		}
		text := refusalText(run)
		if text == "" {
			return "", nil
		}
		return "# Why the host refused this case's last build\n\nRun " + run.ID + " failed at " + run.Failure + ":\n\n" +
			text + "\n\nFix that cause in this build.\n", nil
	}
	return "", nil
}

// refusalText is a refusal's cleaned text from its stage on, without the relay's accounting or the harness's claims
// the summary adds after it, or "" when its summary holds none.
func refusalText(run store.LoopRun) string {
	text := stageText(run)
	for _, tail := range []string{" (relay: ", " (the relay refused ", " (untrusted harness diagnostics"} {
		if i := strings.Index(text, tail); i >= 0 {
			text = text[:i]
		}
	}
	return strings.TrimSpace(text)
}
