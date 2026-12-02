package loop

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/agent-sh/momentum/internal/measure"
	"github.com/agent-sh/momentum/internal/store"
)

// An instant is in milliseconds because that is the precision of a stored event.
type guardTimes struct {
	count, reached, watch, end time.Time
	away                       [][2]time.Time
}

func (t guardTimes) cut() time.Time {
	if !t.reached.IsZero() {
		return t.reached
	}
	return t.count // the provisional proposal, before the change reaches its base
}

func guardTimesOf(c store.Case, p *Package) guardTimes {
	reached := p.ReachedAt
	if reached.IsZero() {
		reached = c.GuardReached
	}
	watch := p.GuardFrom
	if watch.IsZero() && (c.Status == store.CaseMeasuring || c.Status == store.CaseClosed) {
		watch = c.Deployed
	}
	if reached.IsZero() {
		// Older loop packages identify a direct push. An older hand package cannot
		// prove whether a merge into another branch reached this base at merge time.
		if len(p.Hand) == 0 && !p.LandedAt.IsZero() {
			reached = p.LandedAt
		} else {
			reached = watch
		}
	}
	if !watch.IsZero() && watch.Before(reached) {
		watch = reached
	}
	t := guardTimes{reached: reached.Truncate(time.Millisecond), watch: watch.Truncate(time.Millisecond), away: p.GuardAway}
	if !watch.IsZero() {
		t.end = t.watch.Add(guardRetention)
	}
	if !p.OutOfEffect.IsZero() {
		t.away = append(slices.Clone(t.away), [2]time.Time{guardAwayFrom(p), {}})
	}
	return t
}

type guardTimeline struct {
	history, recurrences []store.Event
	own                  string
	missing              int
	rows                 map[string]guardRule
}

type guardRule string

const (
	guardHistoryRule guardRule = "history before the cut"
	guardRecurRule   guardRule = "recurrence from the base cut"
	guardLostRule    guardRule = "unreadable post-base evidence"
	guardPendingRule guardRule = "outside a provisional count"
)

// sortGuard is the time model. Each identity is judged once. Case filing fixes
// the date for both readers even if re-ingestion subsequently moves the signal.
// Filing order determines which identities a pass can see, never their side of
// the cut. Signal-only rows use their current event date. A lost post-base row
// cannot establish a recurrence; a lost history row retains its filed tool.
func sortGuard(t guardTimes, evidence []caseEvent, signals []store.Event, own string) guardTimeline {
	out := guardTimeline{own: own, rows: make(map[string]guardRule, len(evidence)+len(signals))}
	cut := t.cut()
	matched := make(map[string]bool, len(signals))
	for _, e := range signals {
		matched[e.ID()] = true
	}
	place := func(id string, e store.Event, found, signal bool, tool string, filed bool) {
		switch {
		case cut.IsZero():
			out.rows[id] = guardPendingRule
		case e.TS.Before(cut):
			out.rows[id] = guardHistoryRule
			if filed && tool != own {
				out.own = ""
			}
			if found && signal {
				out.history = append(out.history, e)
			}
		case t.reached.IsZero():
			out.rows[id] = guardPendingRule
		case !found:
			out.rows[id] = guardLostRule
			out.missing++
		default:
			out.rows[id] = guardRecurRule
			out.recurrences = append(out.recurrences, e)
		}
	}
	for _, ref := range evidence {
		id, ok := strings.CutPrefix(ref.Evidence.Ref, "ev:")
		if !ok || out.rows[id] != "" {
			continue
		}
		e := ref.Event
		e.TS = ref.Evidence.At
		place(id, e, ref.Found, matched[id], ref.tool(), true)
	}
	for _, e := range signals {
		id := e.ID()
		if out.rows[id] != "" {
			continue
		}
		place(id, e, true, true, e.Tool, false)
	}
	return out
}

func (t guardTimes) watches(e store.Event) bool {
	if t.watch.IsZero() || e.TS.Before(t.watch) || !e.TS.Before(t.end) {
		return false
	}
	return t.watchesHour(store.UnitOf(e, false).Hour)
}

func (t guardTimes) watchesHour(hour int64) bool {
	start := time.UnixMilli(hour * 3_600_000)
	for _, span := range t.away {
		if (span[1].IsZero() || start.Before(span[1])) && start.Add(time.Hour).After(span[0]) {
			return false
		}
	}
	return true
}

func (r *Runner) guardTimeline(ctx context.Context, c store.Case, p *Package, plan *Plan, after, through int64) (guardTimeline, error) {
	t := guardTimesOf(c, p)
	evidence, err := caseEvents(ctx, r.Store, c.ID, r.Dir)
	if err != nil {
		return guardTimeline{}, err
	}
	var own string
	var hits []store.Event
	if plan != nil && !t.reached.IsZero() {
		own = plan.Signal.Tool
		hits, err = recurrencesWritten(ctx, r.Store, *plan, t.reached, time.Time{}, r.Dir, after, through)
		if err != nil {
			return guardTimeline{}, err
		}
	}
	return sortGuard(t, evidence, hits, own), nil
}

// A filed event can have moved to either side of the database date query. Expand the
// fetch just enough to recover it; the model still uses the date at its first filing.
func (r *Runner) historySignals(ctx context.Context, plan Plan, times guardTimes, from, until time.Time, evidence []caseEvent) ([]store.Event, error) {
	lo, hi := from, until
	for _, e := range evidence {
		if e.Found && !e.Evidence.At.Before(from) && e.Evidence.At.Before(until) {
			if e.Event.TS.Before(lo) {
				lo = e.Event.TS
			}
			if !e.Event.TS.Before(hi) {
				hi = e.Event.TS.Add(time.Millisecond)
			}
		}
	}
	hits, err := recurrences(ctx, r.Store, plan, lo, hi, r.Dir)
	if err != nil {
		return nil, err
	}
	history := sortGuard(times, evidence, hits, plan.Signal.Tool).history
	return slices.DeleteFunc(history, func(e store.Event) bool { return e.TS.Before(from) || !e.TS.Before(until) }), nil
}

// A disqualified own-tool exemption can still leave a two-incident tool,
// a directory or an MCP server. Use the proposal's actual admission rules.
// A refusal qualifies the history without disabling the recurrence reader.
func (r *Runner) guardAdmission(ctx context.Context, c store.Case, p *Package, own string) (string, error) {
	plan := p.Plan
	g := plan.Guard
	if plan.Signal.Tool == "" || own != "" || !slices.Equal(g.Tools, []string{plan.Signal.Tool}) {
		return "", nil
	}
	times := guardTimesOf(c, p)
	from := g.Begun
	if from.IsZero() {
		from = g.Since
	}
	evidence, err := caseEvents(ctx, r.Store, c.ID, r.Dir)
	if err != nil {
		return "", err
	}
	hits, err := r.historySignals(ctx, *plan, times, from, times.cut(), evidence)
	if err != nil {
		return "", err
	}
	dates := make([]time.Time, len(hits))
	for i, e := range hits {
		dates[i] = e.TS
	}
	anchor := measure.GuardCount(measure.Incidents(dates, g.Gap), nil, from, g.Gap, g.Anchored).Since
	draws := slices.DeleteFunc(slices.Clone(hits), func(e store.Event) bool { return e.TS.Before(anchor) })
	if len(draws) == 0 {
		draws = hits
	}
	choices, why := guardCandidates(plan.Units, "", draws)
	for _, choice := range choices {
		if choice.server == g.Server && slices.Equal(choice.tools, g.Tools) && slices.Equal(choice.cwds, g.Cwds) {
			return "", nil
		}
	}
	if len(choices) > 0 {
		alt, err := r.Ship.chooseGuard(ctx, *plan, hits, choices, from, times.cut(), g.Anchored, g.Instead)
		if err != nil {
			return "", err
		}
		if alt != nil {
			plan.Guard = alt
			return "", nil
		}
		why = "its history has no exposure in an admitted unit"
	}
	return measure.GuardManual + ": " + why, nil
}

// A landing keeps the hypothesis even when historical evidence disqualifies its
// unit. A later recurrence is still actionable and must precede manual measurement.
func (s *Ship) judgeGuardLanding(ctx context.Context, c store.Case, p *Package) error {
	if p.Plan == nil || p.Plan.Guard == nil {
		return nil
	}
	evidence, err := caseEvents(ctx, s.Store, c.ID, s.Dir)
	if err != nil {
		return err
	}
	result := sortGuard(guardTimesOf(c, p), evidence, nil, p.Plan.Signal.Tool)
	why, err := s.runner().guardAdmission(ctx, c, p, result.own)
	if err != nil || why == "" {
		return err
	}
	return s.caseNoteOnce(ctx, c.ID, measure.GuardManual, why)
}
