package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// publish leases against the last receipt we saved, never a mutable tracking ref.
// A lost response is adopted only when the remote holds the exact candidate.
// errPublicationUncertain marks a push that failed when the remote could not be read to tell whether it was accepted:
// the caller keeps the candidate it journaled and reconciles it before doing anything else.
var errPublicationUncertain = errors.New("publication uncertain")

func (s *Ship) remoteBranch(ctx context.Context, p Package) (string, error) {
	out, err := s.git(ctx, p.Host, "ls-remote", "--refs", "origin", "refs/heads/"+p.Branch)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return "", nil
	}
	if len(fields) != 2 || fields[1] != "refs/heads/"+p.Branch {
		return "", refused("unreadable proposal branch")
	}
	return fields[0], nil
}

func (s *Ship) publish(ctx context.Context, p *Package, candidate string) error {
	if p.Generation != 0 {
		remote, err := s.remoteBranch(ctx, *p)
		if err != nil {
			return fmt.Errorf("%w: the proposal ref could not be read", errPublicationUncertain)
		}
		if p.PendingHead != "" && remote == p.PendingHead {
			p.PublishedHead, p.PendingHead = remote, ""
			if err := s.saveAuthorized(ctx, p); err != nil {
				return err
			}
		}
		if remote != p.PublishedHead {
			return &shipHold{err: refused("the proposal branch %s changed outside this package", p.Branch)}
		}
		if candidate == p.PublishedHead {
			return nil
		}
		// Record the attempted candidate only after observing the expected lease. A branch
		// already at the same commit before our first attempt is still somebody else's.
		p.PendingHead = candidate
		if err := s.saveAuthorized(ctx, p); err != nil {
			return err
		}
		if err := s.wrote("publish: intent"); err != nil {
			return err
		}
	}
	args := []string{"--no-verify", "--force-with-lease=refs/heads/" + p.Branch + ":" + p.PublishedHead}
	args = append(args, "origin", candidate+":refs/heads/"+p.Branch)
	_, pushErr := s.push(ctx, *p, p.Host, args...)
	if pushErr != nil {
		out, err := s.git(ctx, p.Host, "ls-remote", "--refs", "origin", "refs/heads/"+p.Branch)
		if err != nil {
			return fmt.Errorf("%w: the push failed (%v) and the remote could not be read (%v)", errPublicationUncertain, pushErr, err)
		}
		if fields := strings.Fields(out); len(fields) != 2 || fields[0] != candidate || fields[1] != "refs/heads/"+p.Branch {
			return pushErr // the remote was read and does not hold the candidate: the push was not accepted
		}
	}
	if err := s.wrote("publish: remote"); err != nil {
		return err
	}
	p.PublishedHead, p.PendingHead = candidate, ""
	return s.saveAuthorized(ctx, p)
}
