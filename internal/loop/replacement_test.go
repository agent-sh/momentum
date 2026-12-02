package loop

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-sh/momentum/internal/store"
)

func TestReplacementStagesAnIndependentPackageAndPreservesAnOccupiedBranch(t *testing.T) {
	w := newLifeWorld(t)
	if err := w.event("owner prepare"); err != nil {
		t.Fatal(err)
	}
	old, _ := w.load()
	run(t, w.f.dir, "git", "--git-dir="+w.f.origin, "update-ref", "refs/heads/"+old.Branch, old.BaseCommit)
	w.personPushes(w.f.origin, old.Branch)
	person := w.person[w.f.origin+" "+old.Branch]
	if err := w.event("new episode, another repository"); err != nil {
		t.Fatal(err)
	}
	_, _, why, err := w.r.pick(w.ctx, "failures", w.c.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = w.event("pass prepare"); err != nil {
		t.Fatalf("replacement blocked: %v (dry verdict %s)", err, why)
	}
	next, _ := w.load()
	if next.Repo != "agent-sh/other" || next.Branch == old.Branch || next.Host == old.Host || next.PublishedHead != "" {
		t.Fatalf("successor lacks independent identity: %+v", next)
	}
	if got := originHead(t, w.f, old.Branch); got != person {
		t.Fatalf("outgoing remote moved: %s", got)
	}
	if _, err := os.Stat(filepath.Join(w.s.pkgDir(w.c.ID), "past", archiveName(old), "package.json")); err != nil {
		t.Fatal(err)
	}
	run(t, w.g.dir, "git", "--git-dir="+w.g.origin, "update-ref", "refs/heads/"+next.Branch, next.BaseCommit)
	w.personPushes(w.g.origin, next.Branch)
	person = w.person[w.g.origin+" "+next.Branch]
	if err := w.s.publish(w.ctx, &next, next.BaseCommit); err == nil {
		t.Fatal("first publication adopted an occupied ref")
	}
	if got := originHead(t, w.g, next.Branch); got != person {
		t.Fatal("occupied branch changed")
	}
}

func TestReplacementRecoversEveryDurableBoundary(t *testing.T) {
	for _, point := range []string{"replacement: staged", "replacement: withdrawal recorded", "replacement: archived", "replacement: installed", "replacement: recorded"} {
		t.Run(point, func(t *testing.T) {
			w := newLifeWorld(t)
			if err := w.event("owner prepare"); err != nil {
				t.Fatal(err)
			}
			old, _ := w.load()
			if err := w.event("new episode, another repository"); err != nil {
				t.Fatal(err)
			}
			stop := errors.New("synthetic interruption")
			w.s.Crash = func(at string) error {
				if at == point {
					return stop
				}
				return nil
			}
			if err := w.event("pass prepare"); !errors.Is(err, stop) {
				t.Fatalf("interruption at %s: %v", point, err)
			}
			w.s.Crash = nil
			if err := w.event("pass prepare"); err != nil {
				t.Fatal(err)
			}
			next, _ := w.load()
			if next.Generation != old.Generation+1 || next.Repo != "agent-sh/other" {
				t.Fatalf("replayed successor: %+v", next)
			}
			if _, err := os.Stat(w.s.transitionPath(w.c.ID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unfinished receipt: %v", err)
			}
			log, err := w.st.CaseLog(w.ctx, w.c.ID)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, line := range log {
				if line.Action == ActionWithdrawn && strings.Contains(line.Detail, old.Branch) {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("%d outgoing records after replay", count)
			}
		})
	}
}

func TestAClosedOutgoingRequestIsRetiredAndALostCreateStaysTracked(t *testing.T) {
	w := newLifeWorld(t)
	for _, step := range []string{"owner prepare", "check", "the next create's response is lost"} {
		if err := w.event(step); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.event("propose"); err == nil {
		t.Fatal("expected loss of the create response")
	}
	old, _ := w.load()
	if old.PR != "" || old.PublishedHead == "" {
		t.Fatalf("lost request receipt: %+v", old)
	}
	if err := w.event("new episode, another repository"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := w.r.pick(w.ctx, "failures", w.c.ID, false); err != nil {
		t.Fatal(err)
	}
	old, _ = w.load()
	if old.PR == "" {
		t.Fatal("open request was not recovered")
	}
	if err := w.event("a person closes the request"); err != nil {
		t.Fatal(err)
	}
	if picked, _, _, err := w.r.pick(w.ctx, "failures", w.c.ID, false); err != nil || picked.ID != w.c.ID {
		t.Fatalf("closed request blocked successor: %+v %v", picked, err)
	}
	if err := w.event("pass prepare"); err != nil {
		t.Fatal(err)
	}
	next, _ := w.load()
	log, err := w.st.CaseLog(w.ctx, w.c.ID)
	if err != nil || next.Generation != old.Generation+1 || !logHas(log, ActionWithdrawn, old.PR) {
		t.Fatalf("outgoing request lost: %v %+v", err, next)
	}
}

func TestCheckedPackageCannotProposeAfterTheTargetChanges(t *testing.T) {
	w := newLifeWorld(t)
	for _, step := range []string{"owner prepare", "check", "new episode, another repository"} {
		if err := w.event(step); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.event("propose"); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "earlier case episode") {
		t.Fatalf("stale checked proposal: %v", err)
	}
	p, _ := w.load()
	if p.PR != "" || p.PublishedHead != "" {
		t.Fatalf("stale package published: %+v", p)
	}
}

func TestPublicationRecoversOnlyTheJournaledPush(t *testing.T) {
	w := newLifeWorld(t)
	if err := w.event("owner prepare"); err != nil {
		t.Fatal(err)
	}
	p, _ := w.load()
	stop := errors.New("synthetic lost save")
	w.s.Crash = func(point string) error {
		if point == "publish: remote" {
			return stop
		}
		return nil
	}
	if err := w.s.publish(w.ctx, &p, p.BaseCommit); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	saved, _ := w.load()
	if saved.PendingHead != p.BaseCommit || saved.PublishedHead != "" {
		t.Fatalf("interrupted push: %+v", saved)
	}
	w.s.Crash = nil
	if err := w.s.publish(w.ctx, &saved, saved.BaseCommit); err != nil {
		t.Fatal(err)
	}
	saved, _ = w.load()
	if saved.PublishedHead != p.BaseCommit || saved.PendingHead != "" {
		t.Fatalf("push reconciliation: %+v", saved)
	}
}

func TestHumanMergeOfOutgoingOrdinaryProposalStartsMeasurement(t *testing.T) {
	w := newLifeWorld(t)
	for _, step := range []string{"owner prepare", "check", "propose", "new episode, another repository"} {
		if err := w.event(step); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := w.load()
	run(t, w.f.dir, "git", "--git-dir="+w.f.origin, "update-ref", "refs/heads/main", p.Head)
	w.s.GH = script(t, w.f.dir, "gh-merged", `case "$1 $2" in
"pr view") echo '{"state":"MERGED","headRefOid":"`+p.Head+`","baseRefName":"main","mergeCommit":{"oid":"`+p.Head+`"},"mergedAt":"`+p.Plan.At.UTC().Format(time.RFC3339Nano)+`"}';;
*) exit 1;;
esac`)
	if _, _, _, err := w.r.pick(w.ctx, "failures", w.c.ID, false); err != nil {
		t.Fatal(err)
	}
	got, _ := w.load()
	c, err := w.st.CaseByID(w.ctx, w.c.ID)
	if err != nil || got.State != Landed || got.Generation != p.Generation || len(got.Landed) == 0 || got.Landed[0] != p.Head || c.Status == store.CaseTesting {
		t.Fatalf("human landing was not deployed for its original plan: %+v case=%s, err=%v", got, c.Status, err)
	}
	notes, err := w.st.Notes(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notes {
		if strings.HasPrefix(n.ID, holdNotePrefix(c.ID)) && n.Done.IsZero() {
			t.Fatalf("deployed outgoing package still reports an unfinished hold: %s", n.Detail)
		}
	}
}

func TestAStagedReplacementFailsWithoutRemovingOrWithdrawingTheOutgoingPackage(t *testing.T) {
	w := newLifeWorld(t)
	if err := w.event("owner prepare"); err != nil {
		t.Fatal(err)
	}
	old, _ := w.load()
	if err := w.event("new episode, another repository"); err != nil {
		t.Fatal(err)
	}
	// The fixture removes the synthetic mirror's object directory after reading its tip.
	if err := w.event("a failed preparation"); err == nil {
		t.Fatalf("preparation failure: %v", err)
	}
	live, _ := w.load()
	if live.Generation != old.Generation || live.State != old.State {
		t.Fatalf("failed preparation withdrew old package: %+v", live)
	}
	if _, err := os.Stat(filepath.Join(old.Host, ".git")); err != nil {
		t.Fatal("outgoing host went away", err)
	}
	if _, err := os.Stat(w.s.transitionPath(w.c.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed preparation committed a transition", err)
	}
	if err := w.event("pass prepare"); err != nil {
		t.Fatal(err)
	}
}

func TestClosedOrdinaryProposalLandedByContentPreventsReplacement(t *testing.T) {
	for _, path := range []string{"selection", "preparation"} {
		t.Run(path, func(t *testing.T) {
			w := newLifeWorld(t)
			for _, step := range []string{"owner prepare", "check", "propose", "new episode, another repository", "a person closes the request"} {
				if err := w.event(step); err != nil {
					t.Fatal(err)
				}
			}
			old, _ := w.load()
			gitDir := "--git-dir=" + w.f.origin
			tree := strings.TrimSpace(run(t, w.f.dir, "git", gitDir, "rev-parse", old.Head+"^{tree}"))
			human := strings.TrimSpace(run(t, w.f.dir, "git", gitDir, "commit-tree", tree, "-p", old.BaseCommit, "-m", "independent synthetic landing"))
			if human == old.Head {
				t.Fatal("the test requires a distinct commit")
			}
			run(t, w.f.dir, "git", gitDir, "update-ref", "refs/heads/main", human)
			if path == "selection" {
				if _, _, _, err := w.r.pick(w.ctx, "failures", w.c.ID, false); err != nil {
					t.Fatal(err)
				}
			} else if err := w.event("pass prepare"); !held(err) {
				t.Fatalf("preparing over a human landing: %v", err)
			}
			now, _ := w.load()
			c, err := w.st.CaseByID(w.ctx, w.c.ID)
			if err != nil || now.Generation != old.Generation || now.State != Landed || len(now.Landed) != 1 || now.Landed[0] != human || c.Status == store.CaseTesting {
				t.Fatalf("independent landing lost its deployment: package %+v, case %s", now, c.Status)
			}
		})
	}
}

func TestSameRepositoryComebackAfterEndingARequestGetsASuccessor(t *testing.T) {
	for _, withdraw := range []bool{false, true} {
		t.Run(map[bool]string{false: "closed by person", true: "already withdrawn"}[withdraw], func(t *testing.T) {
			w := newLifeWorld(t)
			for _, step := range []string{"owner prepare", "check", "propose", "a person closes the request"} {
				if err := w.event(step); err != nil {
					t.Fatal(err)
				}
			}
			if withdraw {
				if err := w.event("the owner withdraws the package"); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.event("new episode, the same repository"); err != nil {
				t.Fatal(err)
			}
			old, _ := w.load()
			for range 3 {
				if err := w.event("pass prepare"); err != nil {
					t.Fatal(err)
				}
			}
			next, _ := w.load()
			if next.Generation != old.Generation+1 || next.State != Prepared || next.Branch == old.Branch {
				t.Fatalf("ended package still owns the comeback: %+v", next)
			}
		})
	}
}

func TestUnpublishedLocalCommitDoesNotHoldMovedTargetOrReadTheForge(t *testing.T) {
	w := newLifeWorld(t)
	if err := w.event("owner prepare"); err != nil {
		t.Fatal(err)
	}
	old, _ := w.load()
	old.Head = old.BaseCommit
	if err := w.s.save(&old); err != nil {
		t.Fatal(err)
	}
	if err := w.event("new episode, another repository"); err != nil {
		t.Fatal(err)
	}
	if err := w.event("gh fails"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(w.ghState, "calls")
	before, _ := os.ReadFile(path)
	for _, dry := range []bool{true, false} {
		picked, step, why, err := w.r.pick(w.ctx, "failures", w.c.ID, dry)
		if err != nil || picked.ID != w.c.ID || step != StepBuild {
			t.Fatalf("dry %t: %s %s %s %v", dry, picked.ID, step, why, err)
		}
	}
	if err := w.event("pass prepare"); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatalf("local-only commit triggered forge lookup: %s", after[len(before):])
	}
}

func TestAStagedTransitionRaisesItsHoldAndClearsItOnRecovery(t *testing.T) {
	w := newLifeWorld(t)
	if err := w.event("owner prepare"); err != nil {
		t.Fatal(err)
	}
	if err := w.event("new episode, another repository"); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("synthetic receipt outage")
	w.s.Crash = func(point string) error {
		if point == "replacement: staged" || point == "replacement: withdrawal recorded" {
			return stop
		}
		return nil
	}
	if err := w.event("pass prepare"); !errors.Is(err, stop) {
		t.Fatalf("did not stage interrupted transition: %v", err)
	}
	choose := func() {
		t.Helper()
		if _, _, _, err := w.r.pick(w.ctx, "failures", w.c.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	choose()
	var held store.Note
	ns, err := w.st.Notes(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range ns {
		if strings.HasPrefix(n.ID, holdNotePrefix(w.c.ID)) {
			held = n
		}
	}
	if held.ID == "" || held.Importance != store.ImportanceLow || !held.Done.IsZero() || !strings.Contains(held.Detail, "outgoing receipt") {
		t.Fatalf("initial transition hold: %+v", held)
	}
	if _, _, err := w.st.DoneNote(w.ctx, held.ID, w.r.now()); err != nil {
		t.Fatal(err)
	}
	w.ahead += 8 * 24 * time.Hour
	choose()
	raised, ok, err := w.st.Note(w.ctx, held.ID)
	if err != nil || !ok || raised.Importance != store.ImportanceNormal || !raised.Done.IsZero() {
		t.Fatalf("staged hold did not reopen at one week: %+v %v", raised, err)
	}
	w.s.Crash = nil
	choose()
	done, ok, err := w.st.Note(w.ctx, held.ID)
	if err != nil || !ok || done.Done.IsZero() {
		t.Fatalf("reconciled transition kept a standing note: %+v, %v", done, err)
	}
}
