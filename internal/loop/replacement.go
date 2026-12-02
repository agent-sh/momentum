package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/agent-sh/momentum/internal/store"
)

// A generation has its own local trees and remote ref. A legacy package occupies generation zero.
// A failed preparation can rebuild the next generation without ever deleting the outgoing host.
func (s *Ship) packageLayout(c string, old Package) (uint64, string, string, string) {
	generation := old.Generation + 1
	name := fmt.Sprintf("%s-p%d", c, generation)
	return generation, "momentum/" + name, filepath.Join(s.Dir, "host", name), filepath.Join(s.Dir, "work", name)
}

func (s *Ship) packageWork(p Package) string {
	if p.Generation == 0 {
		return filepath.Join(s.Dir, "work", p.Case)
	}
	return filepath.Join(s.Dir, "work", fmt.Sprintf("%s-p%d", p.Case, p.Generation))
}

type packageTransition struct {
	Old      Package `json:"old"`
	Next     Package `json:"next"`
	Prepared string  `json:"prepared"`
}

type outgoingRequest struct {
	URL   string `json:"url"`
	State string `json:"state"`
	Head  string `json:"headRefOid"`
	Base  string `json:"baseRefName"`
}

// Head is the local proposal commit. Only a push journal, publication receipt
// or request URL records a possible outward action.
func (p Package) hasPublication() bool {
	return p.PR != "" || p.PublishedHead != "" || p.PendingHead != ""
}

// Identify a lost create by the saved candidate and package ref. On a generation-
// specific ref a changed head is a person's work and keeps the package pending.
func (s *Ship) outgoingRequest(ctx context.Context, p Package) (outgoingRequest, error) {
	if p.Kind != KindRepo || !p.hasPublication() {
		return outgoingRequest{}, nil
	}
	ctx = s.gitContext(shipContext(ctx, p.Case))
	target, err := s.Gate.Repository(ctx, p.Dir)
	if err != nil {
		return outgoingRequest{}, err
	}
	if !strings.EqualFold(target.Repo, p.Repo) {
		return outgoingRequest{}, refused("the outgoing checkout no longer names %s", p.Repo)
	}
	const fields = "url,state,headRefOid,baseRefName"
	var matches []outgoingRequest
	if p.PR != "" {
		raw, err := s.gh(ctx, p.Host, "pr", "view", p.PR, "--repo", p.Repo, "--json", fields)
		if err != nil {
			return outgoingRequest{}, err
		}
		var pr outgoingRequest
		if err = json.Unmarshal([]byte(raw), &pr); err != nil {
			return pr, err
		}
		pr.URL = p.PR
		matches = []outgoingRequest{pr}
	} else {
		raw, err := s.gh(ctx, p.Host, "pr", "list", "--repo", p.Repo, "--head", p.Branch, "--state", "all", "--json", fields)
		if err != nil {
			return outgoingRequest{}, err
		}
		if err = json.Unmarshal([]byte(raw), &matches); err != nil {
			return outgoingRequest{}, err
		}
	}
	var selected outgoingRequest
	for _, pr := range matches {
		if pr.URL == "" || pr.State != "OPEN" && pr.State != "CLOSED" && pr.State != "MERGED" {
			return pr, refused("unrecognized pull request receipt")
		}
		if p.PR == "" && pr.Head != p.Head && pr.Head != p.PublishedHead {
			if pr.State == "OPEN" || p.Generation != 0 {
				return outgoingRequest{URL: pr.URL, State: "FOREIGN"}, nil
			}
			continue
		}
		if pr.State == "OPEN" {
			return pr, nil
		}
		if selected.URL != "" && selected.URL != pr.URL {
			return outgoingRequest{}, refused("the remote returned more than one package pull request")
		}
		selected = pr
	}
	return selected, nil
}

// Inspect remote state only on a live pass. No model or family slot is spent on a
// human request or an outage. All retries produce the same public hold reason.
func (r *Runner) movedPackage(ctx context.Context, c store.Case, p Package, dry bool) (moved bool, why string, err error) {
	if ended(p) || p.State == Landing || p.State == Landed || p.State == RollingBack {
		return false, "", nil
	}
	repo, target, err := r.caseTarget(ctx, c)
	if err != nil {
		return false, "", err
	}
	if repo == "" && target == "" {
		return false, "", nil
	}
	kind, place := KindConfig, target
	if repo != "" {
		kind = KindRepo
		if hold, known := r.heldBuild(ctx, repo); hold != "" || !known {
			return false, "", nil
		}
		place, err = r.repoIdentity(ctx, repo)
		if err != nil {
			return false, "", err
		}
		if p.Kind == KindRepo && !strings.EqualFold(p.Repo, place) && r.samePackageCheckout(ctx, repo, p) {
			return false, "", nil
		}
	}
	if samePlace(p, kind, place) {
		if p.Kind == KindRepo && p.Generation != 0 && p.PR == "" && p.hasPublication() && !dry {
			ctx = r.Ship.gitContext(shipContext(ctx, c.ID))
			remote, err := r.Ship.remoteBranch(ctx, p)
			if err != nil || remote != p.PublishedHead && (p.PendingHead == "" || remote != p.PendingHead) {
				return false, unfinishedPrefix + p.Repo + " waits for the proposal branch's saved publication lease", nil
			}
		}
		if !oldEpisode(c, p) {
			return false, "", nil
		}
		if p.Kind == KindConfig || !p.hasPublication() {
			return true, "", nil
		}
		if dry {
			return false, "", nil
		}
		pr, err := r.Ship.outgoingRequest(ctx, p)
		if err != nil || pr.State == "FOREIGN" || pr.State == "OPEN" && (pr.Head != p.PublishedHead || pr.Base != "" && pr.Base != p.Base) {
			return false, unfinishedPrefix + p.Repo + " waits for its existing pull request and branch receipt", nil
		}
		return false, "", nil
	}
	hold := unfinishedHold(c, p, kind, place)
	if p.Kind == KindRepo && p.hasPublication() {
		if dry {
			return true, hold, nil
		}
		pr, err := r.Ship.outgoingRequest(ctx, p)
		if err != nil {
			return true, hold, nil
		}
		switch pr.State {
		case "OPEN", "FOREIGN":
			if pr.State == "OPEN" && p.PR == "" {
				if err := r.Ship.observeOutgoing(ctx, c, p, pr); err != nil {
					return true, hold, nil
				}
			}
			return true, hold, nil
		case "MERGED", "CLOSED":
			if err := r.Ship.observeOutgoing(ctx, c, p, pr); err != nil {
				return true, hold, nil
			}
			p, _, err = r.Ship.Load(c.ID)
			if err != nil {
				return true, hold, nil
			}
		}
	}
	return true, "", nil
}

func (s *Ship) observeOutgoing(ctx context.Context, c store.Case, p Package, pr outgoingRequest) error {
	ctx = s.gitContext(shipContext(ctx, c.ID))
	unlock, err := s.lock(ctx, c.ID)
	if err != nil {
		return err
	}
	defer unlock()
	cur, ok, err := s.Load(c.ID)
	if err != nil {
		return err
	}
	if !ok || cur.Generation != p.Generation || cur.Branch != p.Branch || cur.Head != p.Head {
		return refused("the outgoing package changed")
	}
	if cur.PR == "" {
		cur.PR = pr.URL
		if err = s.saveAuthorized(ctx, &cur); err != nil {
			return err
		}
	}
	if pr.State == "CLOSED" && len(cur.Hand) == 0 {
		_, err = s.recordClosedLanding(ctx, c, &cur, pr.Head)
		return err
	}
	if pr.State == "MERGED" || pr.State == "CLOSED" {
		_, err = s.reconcileRequestLocked(ctx, c, cur)
		return err
	}
	return nil
}

func (s *Ship) transitionPath(id string) string {
	return filepath.Join(s.pkgDir(id), "replacement.json")
}

// A first push is conditional on an absent remote ref. If the proposed name was
// occupied before preparation, choose another name rather than adopting the ref
// or repeatedly charging the family for the same collision.
func (s *Ship) freeProposalBranch(ctx context.Context, repo string, tip repoTip, branch string) (string, error) {
	for suffix := 0; ; suffix++ {
		name := branch
		if suffix > 0 {
			name = fmt.Sprintf("%s-%d", branch, suffix)
		}
		remote, err := s.proposalHead(ctx, repo, tip, name)
		if err != nil {
			return "", err
		}
		if remote == "" {
			return name, nil
		}
	}
}

func (s *Ship) commitPreparation(ctx context.Context, c store.Case, old Package, had bool, next Package, note string) (Package, error) {
	note = fmt.Sprintf("%s; package %d", note, next.Generation)
	if !had {
		if err := s.endProposalNotes(ctx, c.ID); err != nil {
			s.logf("proposal notes of %s: %v", c.ID, err)
		}
		if err := s.saveAuthorized(ctx, &next); err != nil {
			return next, err
		}
		return next, s.caseNoteOnce(ctx, c.ID, actionPrepared, note)
	}
	if !ended(old) && old.Kind == KindRepo {
		pr, err := s.outgoingRequest(ctx, old)
		if err != nil || pr.State == "OPEN" || pr.State == "FOREIGN" {
			place := next.Repo
			if next.Kind == KindConfig {
				place = next.Target
			}
			return old, &shipHold{err: refused("%s", unfinishedHold(c, old, next.Kind, place))}
		}
	}
	pending := packageTransition{Old: old, Next: next, Prepared: note}
	raw, err := json.Marshal(pending)
	if err != nil {
		return old, err
	}
	if err := writeFileSafe(s.transitionPath(c.ID), raw); err != nil {
		return old, err
	}
	if err := s.wrote("replacement: staged"); err != nil {
		return old, err
	}
	return s.finishReplacement(ctx, c, pending)
}

func (s *Ship) resumeReplacement(ctx context.Context, c store.Case) (Package, bool, error) {
	raw, err := os.ReadFile(s.transitionPath(c.ID))
	if errors.Is(err, os.ErrNotExist) {
		return Package{}, false, nil
	}
	if err != nil {
		return Package{}, true, err
	}
	var pending packageTransition
	if err = json.Unmarshal(raw, &pending); err != nil {
		return Package{}, true, err
	}
	if pending.Old.Case != c.ID || pending.Next.Case != c.ID || pending.Next.Generation != pending.Old.Generation+1 {
		return Package{}, true, refused("invalid package replacement receipt for %s", c.ID)
	}
	if current, ok, err := s.Load(c.ID); err != nil {
		return current, true, err
	} else if ok && current.Generation == pending.Old.Generation {
		if current.State == Landing || current.State == Landed || current.State == RollingBack {
			if err := os.Remove(s.transitionPath(c.ID)); err != nil {
				return current, true, err
			}
			return current, false, nil // its own landing or rollback now takes precedence
		}
		if err := s.currentProposal(ctx, c, pending.Next); err != nil {
			if !errors.Is(err, ErrRefused) {
				return current, true, err
			}
			if removeErr := os.Remove(s.transitionPath(c.ID)); removeErr != nil {
				return current, true, removeErr
			}
			return current, false, nil // the caller prepares the newly selected target in the same uninstalled generation
		}
	}
	p, err := s.finishReplacement(ctx, c, pending)
	return p, true, err
}

func (s *Ship) recoverTransition(ctx context.Context, c store.Case) error {
	if _, err := os.Stat(s.transitionPath(c.ID)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	ctx = s.gitContext(shipContext(ctx, c.ID))
	unlock, err := s.lock(ctx, c.ID)
	if err != nil {
		return err
	}
	defer unlock()
	_, _, err = s.resumeReplacement(ctx, c)
	return err
}

// The case lock covers every step. The staged generation survives interruptions. The old
// clone remains available through the last request lookup, even if building the successor failed.
func (s *Ship) finishReplacement(ctx context.Context, c store.Case, t packageTransition) (Package, error) {
	p, ok, err := s.Load(c.ID)
	if err != nil {
		return p, err
	}
	if !ok {
		return p, refused("the outgoing package record is missing during replacement")
	}
	if p.Generation == t.Old.Generation {
		if err = s.authority(ctx, c.ID); err != nil {
			return p, err
		}
		if p.Kind != t.Old.Kind || p.Repo != t.Old.Repo || p.Target != t.Old.Target || p.Branch != t.Old.Branch {
			return p, refused("outgoing package identity changed")
		}
		if !ended(p) && !oldEpisode(c, p) {
			t.Next.ClosedProposals = p.ClosedProposals
			if p.Kind == KindConfig && t.Next.Kind == KindConfig {
				t.Next.Withdrawals = p.Withdrawals
			}
		}
		why := fmt.Sprintf("replaced by %s package %d for %s", t.Next.Kind, t.Next.Generation, placeName(t.Next))
		if !ended(p) {
			if p.Kind == KindConfig {
				p, err = s.withdrawConfig(ctx, c, p, why, false)
			} else {
				p, err = s.retireRepository(ctx, c, p, why)
			}
			if err != nil {
				return p, err
			}
			if !oldEpisode(c, p) {
				t.Next.ClosedProposals = p.ClosedProposals
			}
		}
		if err = s.archive(p); err != nil {
			return p, err
		}
		if err = s.wrote("replacement: archived"); err != nil {
			return p, err
		}
		if err = s.endProposalNotes(ctx, c.ID); err != nil {
			return p, err
		}
		if err = s.saveAuthorized(ctx, &t.Next); err != nil {
			return p, err
		}
		p = t.Next
		if err = s.wrote("replacement: installed"); err != nil {
			return p, err
		}
	} else if p.Generation != t.Next.Generation {
		return p, refused("the package changed during its replacement")
	}
	if err = s.caseNoteOnce(ctx, c.ID, actionPrepared, t.Prepared); err != nil {
		return p, err
	}
	if err = s.wrote("replacement: recorded"); err != nil {
		return p, err
	}
	// Only the generation-specific trees the loop created are disposable here.
	// A prior work tree in an active run directory remains owned by that run.
	if t.Old.Host != "" && t.Old.Host != p.Host && under(filepath.Clean(t.Old.Host), filepath.Join(s.Dir, "host")) {
		if err = removeAll(t.Old.Host); err != nil {
			return p, err
		}
	}
	if t.Old.Work != "" && t.Old.Work != p.Work && under(filepath.Clean(t.Old.Work), filepath.Join(s.Dir, "work")) {
		if err = removeAll(t.Old.Work); err != nil {
			return p, err
		}
	}
	return p, os.Remove(s.transitionPath(c.ID))
}

// A live request remains a person's to merge, retarget or close. Its package, plan and
// lease stay authoritative. No branch is removed to make a replacement possible.
func (s *Ship) retireRepository(ctx context.Context, c store.Case, p Package, why string) (Package, error) {
	pr, err := s.outgoingRequest(ctx, p)
	if err != nil || pr.State == "OPEN" || pr.State == "FOREIGN" {
		return p, &shipHold{err: refused("%s%s waits for its pull request or a readable publication receipt", unfinishedPrefix, p.Repo)}
	}
	if pr.State == "CLOSED" && len(p.Hand) == 0 {
		p.PR = pr.URL
		landed, err := s.recordClosedLanding(ctx, c, &p, pr.Head)
		if err != nil {
			return p, &shipHold{err: refused("%s%s waits to verify the closed request on its base", unfinishedPrefix, p.Repo)}
		}
		if landed {
			if err = os.Remove(s.transitionPath(c.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return p, err
			}
			return p, &shipHold{err: refused("the outgoing change landed by content; its original measurement comes next")}
		}
	}
	if pr.State == "MERGED" || pr.State == "CLOSED" && len(p.Hand) > 0 {
		// A person landed this package. The normal hand-landing watcher records the deployed
		// commit and starts measurement; it must run before a successor can replace the receipt.
		p.PR = pr.URL
		if p.Plan == nil {
			return p, &shipHold{err: refused("%s%s has a merged request without a measurement plan", unfinishedPrefix, p.Repo)}
		}
		if err = s.saveAuthorized(ctx, &p); err != nil {
			return p, err
		}
		landed, err := s.reconcileRequestLocked(ctx, c, p)
		if err != nil {
			return landed, err
		}
		if landed.State == Landed || landed.State == Withdrawn {
			if err = os.Remove(s.transitionPath(c.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return landed, err
			}
			return landed, &shipHold{err: refused("the outgoing hand landing has ended; refresh the case before preparing its new package")}
		}
		return landed, &shipHold{err: refused("%s%s waits for the merged change on its base", unfinishedPrefix, p.Repo)}
	}
	if pr.URL != "" {
		why += "; closed pull request " + pr.URL
	}
	if err = s.caseNoteOnce(ctx, c.ID, ActionWithdrawn, fmt.Sprintf("package %s (%s): %s", p.Branch, p.Repo, why)); err != nil {
		return p, err
	}
	if err = s.wrote("replacement: withdrawal recorded"); err != nil {
		return p, err
	}
	if err = s.doneHandNotes(ctx, c.ID); err != nil {
		return p, err
	}
	p.Withdrew, p.PR, p.State = pr.URL, "", Withdrawn
	if pr.URL != "" {
		p.ClosedProposals++
	}
	return p, s.saveAuthorized(ctx, &p)
}

func oldEpisode(c store.Case, p Package) bool {
	if p.Episode != 0 {
		return c.Episode != p.Episode
	}
	return !c.Back.IsZero() && p.Created.Before(c.Back)
}

func (s *Ship) continueRepository(ctx context.Context, c store.Case, p Package) (Package, error) {
	ctx = s.gitContext(shipContext(ctx, c.ID))
	unlock, err := s.lock(ctx, c.ID)
	if err != nil {
		return p, err
	}
	defer unlock()
	cur, ok, err := s.Load(c.ID)
	if err != nil {
		return p, err
	}
	if !ok || cur.Generation != p.Generation || cur.Branch != p.Branch {
		return cur, refused("the package changed while its episode continued")
	}
	pr, err := s.outgoingRequest(ctx, cur)
	if err != nil {
		return cur, err
	}
	if pr.State == "FOREIGN" || pr.State == "OPEN" && (pr.Head != cur.PublishedHead || pr.Base != "" && pr.Base != cur.Base) {
		return cur, &shipHold{err: refused("the case's pull request belongs to a person at its current head or base")}
	}
	if pr.State == "MERGED" || pr.State == "CLOSED" {
		cur.PR = pr.URL
		if err = s.saveAuthorized(ctx, &cur); err != nil {
			return cur, err
		}
		return s.reconcileRequestLocked(ctx, c, cur)
	}
	remote, err := s.remoteBranch(ctx, cur)
	if err != nil {
		return cur, err
	}
	if remote != cur.PublishedHead {
		return cur, &shipHold{err: refused("the case's proposal branch changed outside its package")}
	}
	if pr.URL != "" {
		cur.PR = pr.URL
	}
	cur.Episode = c.Episode
	cur.Check = nil
	if cur.State == Checked {
		cur.State = Prepared
	}
	return cur, s.saveAuthorized(ctx, &cur)
}

// Validate the investigation again at propose, including after a case changed episode
// while its prepared or checked package remained on disk. A compatibility-era repository
// package has no episode; its creation relative to the case's last comeback disambiguates it.
func (s *Ship) currentProposal(ctx context.Context, c store.Case, p Package) error {
	if oldEpisode(c, p) {
		return refused("the checked package belongs to an earlier case episode; prepare and check its current target")
	}
	r := Runner{Store: s.Store, Ship: s, Inputs: InputOptions{ReadDirs: s.InstalledRoots}}
	repo, config, place, err := r.caseFixPlace(ctx, c)
	if err != nil {
		return err
	}
	if place != "" || config != "" && (p.Kind != KindConfig || p.Target != config) || repo != "" && p.Kind != KindRepo {
		return refused("the investigation no longer names the checked package's target")
	}
	if repo != "" && p.Kind == KindRepo {
		if r.readDirSource(repo) != "" {
			full, err := r.repoIdentity(ctx, repo)
			if err != nil {
				return err
			}
			if !strings.EqualFold(full, p.Repo) {
				return refused("the investigation no longer names repository %s", p.Repo)
			}
		} else if len(s.InstalledRoots) > 0 || !strings.EqualFold(filepath.Base(p.Dir), repo) && !strings.EqualFold(filepath.Base(p.Repo), repo) {
			return refused("the investigation's repository %s does not identify the checked package", repo)
		}
	}
	return nil
}
