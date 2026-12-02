package supervise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-sh/momentum/internal/store"
	"github.com/agent-sh/momentum/sessions"
	"github.com/agent-sh/momentum/sessions/act"
	"github.com/agent-sh/momentum/sessions/claude"
	"github.com/agent-sh/momentum/sessions/pi"
)

// Dry is the experiment tag of what a rule that runs dry would have sent: recorded, never typed.
const Dry = "supervise-dry"

// Kinds of the events a supervise run writes, source store.Supervise.
const (
	KindAct     = "act"     // a message being sent, sent, refused by the terminal, or (dry) one that would have been sent
	KindWait    = "wait"    // a rule applies and acts later, or waits for access to come back
	KindHold    = "hold"    // a rule applies, and the owner was at the session recently
	KindSkip    = "skip"    // a rule would apply, but the session is not momentum's to act on, or the stop is stale
	KindOutcome = "outcome" // what came of a message
	KindCase    = "case"    // a rule used up its tries or its waits, or a message could not land: a case for the loop
	KindPresent = "present" // its owner seen at the session's pane: a draft on its input line, a tmux mode, a line he cleared
)

// Outcomes of a message.
const (
	Delivered    = "delivered"         // a scan showed the message as a user turn of the session
	NotDelivered = "not delivered"     // it did not show within DeliveryWait
	Worked       = "worked"            // the turn it opened did work, tool calls, and stopped without an error
	FailedAgain  = "failed again"      // the turn it opened stopped the same way, without work
	Otherwise    = "stopped otherwise" // the turn it opened stopped another way, without work
	// WorkedThenFailed: the turn a transient message opened did work, then ended on a transient error again. The
	// message moved the session, so the rule's tries start again as after Worked; the error is a new stop.
	WorkedThenFailed = "worked, then failed again"
)

// DeliveryWait is how long a message has to show up as the session's user turn, two scans of the sessions timer
// and some, before it counts as not delivered.
const DeliveryWait = 3 * time.Minute

// historyDays is how far back a session's supervise events are read when its owner never wrote in it.
const historyDays = 30

// Sender types a message into a session: act.Sender, or a test's.
type Sender interface {
	Check(ctx context.Context, t act.Target) (act.Path, error)
	Send(ctx context.Context, t act.Target, text string) (act.Path, error)
	// CheckInterrupt is the checks Interrupt makes before it types anything: act.ErrIdle when no turn runs on the
	// screen.
	CheckInterrupt(ctx context.Context, t act.Target) (act.Path, error)
	// Interrupt types the message into a turn that runs, which holds it in its queue, and ends the turn, which
	// sends it: a turn stalled on a request with no reply. still is asked before the paste and before the Escape.
	Interrupt(ctx context.Context, t act.Target, text string, still func() error) (act.Path, error)
	// Leftover sends on, or clears, a message an Interrupt may have left on the input line: act.ErrNotLeft when the
	// line does not hold it, act.ErrCleared when it cleared it.
	Leftover(ctx context.Context, t act.Target, text string, still func() error) (act.Path, error)
}

// errAnswered is a stalled request that something answered since the scan: the turn went on by itself.
var errAnswered = errors.New("its transcript shows the request answered since the scan")

// errUnsure is a stalled turn's screen that neither check reads plainly: the interrupt check cannot tell that a
// turn runs there, and the plain one sees a running row (one with no time or key, as on a narrow pane).
var errUnsure = errors.New("its screen does not show whether the turn runs")

// idleFirst is why the first look, for a request, that finds a stalled turn's screen showing no turn running types
// nothing: an Escape with nothing queued takes a turn back without a record, so its owner may be at the session,
// and the rule's time moves to the owner window after this look (Stop.ScreenIdle).
const idleFirst = "its screen shows no turn running, which may be its owner's Escape: the message waits the owner window"

// requestKey is the key suffix of a stalled turn's mark for the request it waits on: what, @, the request's ms.
func requestKey(what string, stop Stop) string {
	return fmt.Sprintf("%s@%d", what, stop.RequestAt.UnixMilli())
}

// errNoPlace is a stalled session whose transcript place the scan does not know: nothing could tell that the
// message went in.
var errNoPlace = errors.New("the scan read no place in its transcript")

// Supervisor runs the rules over the sessions one scan found, sends what the live rules decide, and records
// every decision, every message and what came of it as an event.
type Supervisor struct {
	Store  *store.Store
	Sender Sender
	Params Params
	Live   map[string]bool // the rules that send; the others record what they would have sent (Dry)
	// Probe tells when access came back after an access error; nil reads the store and Claude Code's
	// credentials (ClaudeDir) when a session is on an access stop.
	Probe     Probe
	ClaudeDir string
	// Notice, when set, is a command run once for each case opened, with a line about the session as its last
	// argument: a passive notice for its owner. It must not be a path that wakes him.
	Notice []string
	Now    func() time.Time
	// Sleep tells when the machine's last suspend began and ended: a rule's wait counts from its end when it began
	// before the wait ended. nil asks systemd (lastSleep).
	Sleep func(ctx context.Context) (slept, woke time.Time)
	// Prompted tells whether the session's transcript shows the message as the prompt of a turn since the scan,
	// after the stalled rule typed it, either way; nil reads the transcript (claude.Prompted), a few seconds at most.
	Prompted func(ctx context.Context, s *sessions.Session, text string) (found bool, interrupted time.Time, err error)
	// Answered tells whether the session's transcript shows, since the scan, a record that answers a request sent
	// at sent; nil reads the transcript (claude.Answered).
	Answered func(s *sessions.Session, sent time.Time) (bool, error)
	// Harnesses are the harnesses a run decides for, those of the scan's sources; nil takes those of the sessions the
	// run is given. Each is read or not by itself (markRun).
	Harnesses []string
}

// Line is one decision of a run, for the command's output.
type Line struct {
	Session, Name, Rule, Verdict, Text, Why string
	Sent                                    bool
	Err                                     string
	refused                                 *refusal // this run's look at a stalled turn, refused or let through
}

func (sv *Supervisor) now() time.Time {
	if sv.Now != nil {
		return sv.Now()
	}
	return time.Now()
}

// Run decides for each session and acts. starts maps a session's pid to its process's start ticks, from the
// scan's snapshot, and ss must be the whole of a scan that worked: a session missing from it has ended. A
// session the scan read only in part is left alone. Then it keeps the report's notes about the sessions in step
// (notes). It returns the run's decisions, and records what it read (markRun).
func (sv *Supervisor) Run(ctx context.Context, ss []*sessions.Session, starts map[int]uint64) (lines []Line, err error) {
	readAt := sv.now()
	partial := map[string]bool{} // the harnesses of the sessions the scan read in part
	defer func() {
		err = errors.Join(err, sv.markRun(context.WithoutCancel(ctx), readAt, ss, partial, err != nil))
	}()
	probe := sv.Probe
	seen := map[string]*seenSession{}
	peerNames := make(map[string][]string, len(ss))
	for _, peer := range ss {
		if name := strings.ToLower(fold(peer.Name)); peer.Named && name != "" {
			peerNames[name] = append(peerNames[name], peer.Key)
		}
	}
	var sleep *[2]time.Time // asked once per run, and only when a session waits on a request or a run of its own
	for _, s := range ss {
		now := sv.now()
		if s.Partial {
			partial[s.Tool] = true
			seen[s.Key] = nil // its facts may be short: decide on the next scan, and keep its notes as they are
			if err := sv.put(ctx, []store.Event{sv.note(s, KindSkip, "partial", now, "the scan read it only in part: decided on the next scan")}); err != nil {
				return lines, err
			}
			continue
		}
		marks, err := sv.Store.OwnerTurns(ctx, StoreSession(s), beforeTurns)
		if err != nil {
			return lines, err
		}
		// From the owner's last turn on is what the tries and the cases count; read at least the last 30 days.
		since := now.AddDate(0, 0, -historyDays)
		switch {
		case len(marks) == 0:
			since = time.Time{}
		case marks[0].At.Before(since):
			since = marks[0].At.Add(-time.Minute)
		}
		evs, err := sv.Store.SuperviseEvents(ctx, s.Key, since)
		if err != nil {
			return lines, err
		}
		h := history(evs)
		ownerAt := h.ownerTurn(marks)
		answered, err := sv.Store.AskAnswered(ctx, s.Key)
		if err != nil {
			return lines, err
		}
		presence := h.presence(s, ownerAt, answered)
		stop := StopOf(s, presence)
		stop.WaitingForPeer = waitsForPeer(stop.Words, peerNames, s.Key)
		stop.TurnFor, stop.Before = h.turnFor(s, marks)
		if !stop.RequestAt.IsZero() {
			stop.ScreenIdle = h.idleAt[stop.RequestAt.UnixMilli()]
		}
		if h.left != nil { // its last message may sit on its input line: that comes first
			line, err := sv.leftover(ctx, s, stop, *h.left, starts)
			if err != nil {
				return lines, err
			}
			lines = append(lines, line)
			seen[s.Key] = nil
			continue
		}
		if !stop.RequestAt.IsZero() || len(stop.Runs) > 0 && stop.Runs[0].Due.Before(now) {
			if sleep == nil {
				a, b := sv.sleep(ctx)
				sleep = &[2]time.Time{a, b}
			}
			stop.Slept, stop.Woke = sleep[0], sleep[1]
		}
		dryOverdue := !sv.Live[RuleOverdue]
		stop.Choose(func(k string) bool { return h.wakes[k] || dryOverdue && h.dryWakes[k] }, now, sv.Params)
		var put []store.Event
		resolved := sv.outcome(ctx, s, stop, &h, now, &put)
		if !resolved {
			put = append(put, sv.note(s, KindWait, "in-flight@"+h.last().key, now, "its last message has not shown up yet"))
		}
		if err := sv.put(ctx, put); err != nil {
			return lines, err
		}
		if !resolved {
			seen[s.Key] = nil
			continue
		}
		if probe == nil && isAccess(stop.Error) {
			p, err := StoreProbe(ctx, sv.Store, now.Add(-48*time.Hour), now.Add(time.Minute))
			if err != nil {
				return lines, err
			}
			probe = credentials{inner: p, path: filepath.Join(sv.ClaudeDir, ".credentials.json"), hold: sv.Params.OwnerWindow}
		}
		reopened := h.reopened(ownerAt, h.began(s))
		tries := h.tries(ownerAt, reopened)
		tries[RuleOverdue] = h.overdueTries(stop, ownerAt)
		d := Decide(stop, tries, sv.Params, probe, now)
		// A new transient stop after the rule's messages, in a row, each moved the session and met the same kind of
		// error again, as many times as the rule has waits, with no owner turn between: each message only starts the
		// next stop. One case, and the rule holds until he comes back (reasonRepeat).
		if d.Rule == RuleTransient && d.Verdict == Act && tries[d.Rule] == 0 && !h.closed(d.Rule, ownerAt, reopened) {
			if n := h.repeats(ownerAt); len(sv.Params.Backoff) > 0 && n >= len(sv.Params.Backoff) {
				d.Verdict, d.Try = Case, 0
				d.Why = fmt.Sprintf("%s: %d of its messages in a row each moved the session, which then stopped on a transient error again, since its owner's last turn", reasonRepeat, n)
			}
		}
		shut := false // the rule would have acted, and a case of this stop keeps it from sending
		until := "the session moves on or its owner comes back"
		if d.Rule != "" && d.Verdict != Case && d.Verdict != Skip && h.closed(d.Rule, ownerAt, reopened) {
			shut = d.Verdict == Act
			d.Verdict, d.Why = Case, "a case is open since the owner's last turn"
			if i, _ := h.closedBy(d.Rule, ownerAt, reopened); !h.lifts(i, ownerAt) {
				until = "its owner comes back"
			}
		}
		if d.Verdict == Skip && d.Rule == "" {
			d.Rule = planRules(stop, Tries{}, sv.Params, probe).Rule // the rule a guard keeps from acting, if any
		}
		entry := &seenSession{s: s, stop: stop, presence: presence, ownerHold: h.heldForOwner(ownerAt)}
		entry.ask, entry.asks = waitsOnOwner(s, stop, d, presence, sv.Params)
		seen[s.Key] = entry
		if d.Rule == "" {
			continue // no rule applies, or a guard and no rule would apply anyway: nothing was decided
		}
		// Past its waits the rule counts from the stop, which a message that opened no turn does not move: it waits
		// the last wait from that message, not one scan.
		if l := h.last(); d.Used && d.Verdict == Act && l != nil && l.rule == d.Rule {
			if next := l.at.Add(sv.Params.Backoff[len(sv.Params.Backoff)-1]); next.After(now) {
				d.Verdict, d.At = Wait, next
			}
		}
		// A try whose turn did work and then failed again starts the tries over, so nothing above bounds a provider
		// that lets one call through per try: the next try goes no sooner than the second wait after that message.
		if l := h.last(); d.Rule == RuleTransient && d.Verdict == Act && l != nil && l.rule == RuleTransient && l.result[WorkedThenFailed] && len(sv.Params.Backoff) > 1 {
			if next := l.at.Add(sv.Params.Backoff[1]); next.After(now) {
				d.Verdict, d.At = Wait, next
			}
		}
		// The waits ran out: one case for the owner, while the rule keeps trying. A rule that is closed or stale
		// sends nothing more, so it records none.
		if d.Used && d.Verdict != Case && d.Verdict != Skip && !h.noted(d.Rule, ownerAt, reopened) {
			why := used(d.Rule, d.Try-1).Why + "; it keeps trying"
			if err := sv.put(ctx, []store.Event{sv.caseEvent(ctx, s, stop, d.Rule, why, d.Try-1, now, true)}); err != nil {
				return lines, err
			}
		}
		if d.Verdict == Act {
			d.Text = act.SafeText(d.Text) // as it will be typed, and so as the session will record it
		}
		line := Line{Session: s.Key, Name: s.Name, Rule: d.Rule, Verdict: d.Verdict, Text: d.Text, Why: d.Why}
		switch d.Verdict {
		case Act:
			if !sv.Live[d.Rule] {
				e := sv.event(s, stop, d, KindAct, now, "")
				e.Experiment = Dry
				e.Summary = oneLine(fmt.Sprintf("%s: would send %q (try %d)", d.Rule, d.Text, d.Try))
				m := map[string]any{"rule": d.Rule, "try": d.Try, "text": d.Text, "why": d.Why, "stop_at": stop.At.UnixMilli(),
					"error": stop.Error, "dry": true}
				if !stop.RequestAt.IsZero() {
					m["request_at"] = stop.RequestAt.UnixMilli() // the request a stalled turn waited on
				}
				if d.Rule == RuleOverdue {
					m["wake_key"] = stop.WakeKey // one resync per wakeup or run, dry too
				}
				e.Meta = meta(m)
				if err := sv.put(ctx, []store.Event{e}); err != nil {
					return lines, err
				}
				break
			}
			if err := sv.send(ctx, s, stop, d, h, starts, &line); err != nil {
				return lines, err
			}
		case Case:
			if !h.closed(d.Rule, ownerAt, reopened) { // one case per rule until the owner comes back or the session moves on
				if err := sv.put(ctx, []store.Event{sv.openCase(ctx, s, stop, d.Rule, d.Why, d.Try, now)}); err != nil {
					return lines, err
				}
			} else if shut {
				// said once for the stop, dated at it, so a rule a case keeps shut is not silent
				e := sv.note(s, KindSkip, "shut:"+d.Rule, s.Since, d.Rule+": a case is open for this stop, so nothing is sent until "+until)
				if err := sv.put(ctx, []store.Event{e}); err != nil {
					return lines, err
				}
			}
		default:
			kind := map[string]string{Wait: KindWait, Hold: KindHold, Skip: KindSkip}[d.Verdict]
			e := sv.event(s, stop, d, kind, now, "")
			m := map[string]any{"rule": d.Rule, "try": d.Try, "why": d.Why, "stop_at": stop.At.UnixMilli(), "error": stop.Error}
			when := ""
			if !d.At.IsZero() {
				m["at"], when = d.At.UnixMilli(), " until "+d.At.Local().Format("15:04")
			}
			e.Meta = meta(m)
			e.Summary = oneLine(fmt.Sprintf("%s: %s%s: %s", d.Rule, d.Verdict, when, d.Why))
			if err := sv.put(ctx, []store.Event{e}); err != nil {
				return lines, err
			}
		}
		// A stalled turn momentum cannot resume waits on its owner: a look found no path to it, or its stale hour came
		// and the last look before it was refused (a dialog, a draft that stayed, a screen neither check reads
		// plainly). It is decided from the record of the request's last look, not from one run's, so it stands while
		// the rule holds and past its stale hour. A look that goes through ends it, and so it never stands beside a
		// case or a message sent: each comes after one. Claude Code's own retry starts the wait again.
		if d.Rule == RuleStalled {
			r, ok := h.refused[sv.event(s, stop, d, KindAct, now, requestKey("#refused", stop)).SourceKey]
			if line.refused != nil {
				r, ok = *line.refused, true
			}
			if ok && !r.passed && (r.noPath || d.Stale) {
				entry.ask, entry.asks = cannotResume(s, stop, r.why, presence, sv.Params)
			}
		}
		lines = append(lines, line)
	}
	return lines, sv.notes(ctx, seen)
}

// markRun records what a run read, for the measurement's read checks. A harness is read when the run decided for all
// its sessions; a session the scan read in part is left for the next scan, which leaves its harness's run incomplete,
// and so does a run that stopped on an error, for every harness. What a run that decided nothing should have decided
// is not in the store, and no later run decides it: nor one a stopped timer never started, so a run that starts more
// than store.RunGap after the harness's last complete one also records the stretch between them as incomplete. The
// source as a whole is read when every harness was.
func (sv *Supervisor) markRun(ctx context.Context, at time.Time, ss []*sessions.Session, partial map[string]bool, failed bool) error {
	harnesses := slices.Clone(sv.Harnesses)
	if harnesses == nil {
		for _, s := range ss {
			harnesses = append(harnesses, s.Tool)
		}
		slices.Sort(harnesses)
		harnesses = slices.Compact(harnesses)
	}
	var errs []error
	for _, h := range harnesses {
		if failed || partial[h] {
			errs = append(errs, sv.Store.MarkIncomplete(ctx, store.Supervise, h, at))
		} else {
			errs = append(errs, sv.Store.MarkRunRead(ctx, store.Supervise, h, at, 0))
		}
	}
	unnamed := failed && len(harnesses) == 0
	for h := range partial {
		unnamed = unnamed || !slices.Contains(harnesses, h)
	}
	switch {
	case !failed && len(partial) == 0:
		errs = append(errs, sv.Store.MarkRead(ctx, store.Supervise, at))
	case unnamed: // a run that read less, with no harness of the run's to name
		errs = append(errs, sv.Store.MarkIncomplete(ctx, store.Supervise, "", at))
	}
	return errors.Join(errs...)
}

// note is a supervise event about a session that is no rule's decision: a session left for the next scan, a
// message still in flight. what keys it, so the same note on the next run is the same event.
func (sv *Supervisor) note(s *sessions.Session, kind, what string, now time.Time, why string) store.Event {
	return store.Event{Source: store.Supervise, TS: now, Session: s.Key, Harness: s.Tool, Model: s.Model, Cwd: s.Cwd, Actor: store.ActorDetector,
		Kind: kind, SourceKey: fmt.Sprintf("%s@%d#%s", s.Key, s.Since.UnixMilli(), what), Summary: oneLine(why),
		Meta: meta(map[string]any{"why": why, "stop_at": s.Since.UnixMilli()})}
}

func (sv *Supervisor) put(ctx context.Context, evs []store.Event) error {
	if len(evs) == 0 {
		return nil
	}
	_, err := sv.Store.Put(ctx, evs)
	return err
}

// send types a live rule's message. It checks the message and the terminal first: a refusal there is recorded
// once per stop and try, the first time, and the next run checks again; a stalled turn's once per request, kept as
// its last look, refused or let through, for its needs note. Then it records the message as being sent
// before it types it, so a run that dies after the Enter leaves a record that stops the next run from typing it
// again, and records the result.
func (sv *Supervisor) send(ctx context.Context, s *sessions.Session, stop Stop, d Decision, h past, starts map[int]uint64, line *Line) error {
	t := act.TargetOf(s, starts[s.PID])
	m := map[string]any{"rule": d.Rule, "try": d.Try, "text": d.Text, "why": d.Why, "stop_at": stop.At.UnixMilli(), "error": stop.Error, "seq": s.Seq}
	if d.Rule == RuleOverdue {
		m["wake_key"] = stop.WakeKey // one resync per wakeup or run
	}
	// A stalled turn takes the message through its queue while it runs on its screen, and Escape ends it. A screen
	// that shows no turn running while the transcript still waits on the request takes it the plain way, as the
	// next prompt, once the transcript still shows no reply. An Escape with nothing queued takes a turn back without
	// a record, so the first look that finds that screen, for a request, moves the rule's time to the owner window
	// after it; a look that finds the line its owner cleared there counts as that first look when none came before.
	isStalled := d.Rule == RuleStalled
	interrupt := isStalled
	refusedKey := "#refused"
	if isStalled {
		m["request_at"] = stop.RequestAt.UnixMilli()
		refusedKey = requestKey("#refused", stop) // once per request, its last reason on record
	}
	path, err := act.Path(""), act.CheckText(d.Text)
	switch {
	case err != nil:
	case isStalled && (s.Transcript == "" || s.Size < 0):
		err = errNoPlace // the transcript tells whether the message went in, read from where the scan stopped
	case isStalled:
		path, err = sv.Sender.CheckInterrupt(ctx, t)
		if errors.Is(err, act.ErrIdle) {
			interrupt = false
			switch path, err = sv.Sender.Check(ctx, t); {
			case errors.Is(err, act.ErrBusy):
				err = errUnsure // no turn running by the interrupt check, a running row by the plain one
			case err == nil:
				err = sv.unanswered(s, stop.RequestAt)
			}
		}
	default:
		path, err = sv.Sender.Check(ctx, t)
	}
	var evs []store.Event
	refused := sv.event(s, stop, d, KindAct, sv.now(), refusedKey)
	last, had := h.refused[refused.SourceKey]
	if isStalled && err == nil && had && !last.passed {
		// a look that goes through: the refusals before it no longer stand in the way, for the needs note
		line.refused = &refusal{why: last.why, passed: true}
		refused.Meta = meta(map[string]any{"rule": d.Rule, "try": d.Try, "stop_at": stop.At.UnixMilli(), "request_at": stop.RequestAt.UnixMilli(),
			"refused": last.why, "passed": true})
		refused.Summary = oneLine(fmt.Sprintf("%s: a look went through after: %s", d.Rule, last.why))
		evs = append(evs, refused)
	}
	// The first look, for the request, that finds a stalled turn's screen showing no turn running: its owner may
	// have just taken the turn back, so the rule's time moves to the owner window after it (Stop.ScreenIdle).
	firstIdle := err == nil && isStalled && !interrupt && stop.ScreenIdle.IsZero()
	idleMark := func() store.Event {
		mark := sv.event(s, stop, d, KindAct, sv.now(), requestKey("#idle", stop))
		mark.Kind, mark.Actor = KindWait, store.ActorDetector
		mark.Summary = oneLine(d.Rule + ": " + idleFirst)
		mark.Meta = meta(map[string]any{"rule": d.Rule, "try": d.Try, "why": idleFirst, "stop_at": stop.At.UnixMilli(),
			"request_at": stop.RequestAt.UnixMilli()})
		return mark
	}
	switch {
	case errors.Is(err, act.ErrDraft):
		evs = append(evs, sv.present(s, stop, "draft")) // every sighting: its owner is at the pane
	case errors.Is(err, act.ErrMode):
		evs = append(evs, sv.present(s, stop, "mode"))
	case err == nil && h.atPane[stop.At.UnixMilli()]:
		// the draft or the mode the last check met is gone: its owner cleared it just now, and is there; on an idle
		// screen, with no idle look before it for the request, it is the first idle look too, and its wait ends
		// with the hold
		line.Err = "its owner cleared the input line since the last check"
		evs = append(evs, sv.present(s, stop, "cleared"))
		if firstIdle {
			evs = append(evs, idleMark())
		}
		return sv.put(ctx, evs)
	case firstIdle:
		line.Verdict, line.Why = Wait, idleFirst
		return sv.put(ctx, append(evs, idleMark()))
	}
	if err != nil {
		line.Err = err.Error()
		if isStalled {
			// once per request, its last look: a no path stays until a look goes through
			line.refused = &refusal{why: err.Error(), noPath: errors.Is(err, act.ErrNoPath) || had && !last.passed && last.noPath}
		}
		if !h.keys[refused.SourceKey] || isStalled && (last.passed || last.why != err.Error()) {
			m["path"], m["refused"] = string(path), err.Error()
			if isStalled && line.refused.noPath {
				m["no_path"] = true
			}
			refused.Meta = meta(m)
			refused.Summary = oneLine(fmt.Sprintf("%s: not sent (%v): %q", d.Rule, err, d.Text))
			evs = append(evs, refused)
		}
		return sv.put(ctx, append(evs, sv.cannot(ctx, s, stop, d, err)...))
	}
	at := sv.now()
	e := sv.event(s, stop, d, KindAct, at, fmt.Sprintf("@%d", at.UnixMilli()))
	m["sending"] = true
	if interrupt {
		m["interrupt"] = true // Escape, after the message went in its queue
	}
	e.Meta = meta(m)
	e.Summary = oneLine(fmt.Sprintf("%s: sending %q (try %d)", d.Rule, d.Text, d.Try))
	if err := sv.put(ctx, append(evs, e)); err != nil {
		return err // nothing typed
	}
	evs = nil
	left := false
	if interrupt {
		path, err = sv.Sender.Interrupt(ctx, t, d.Text, func() error { return sv.unanswered(s, stop.RequestAt) })
		// the interface may draw the paste after act stopped reading for it: the next run looks again (leftover)
		left = errors.Is(err, act.ErrUnstable)
	} else {
		path, err = sv.Sender.Send(ctx, t, d.Text)
	}
	if err == nil && isStalled {
		// the transcript tells whether it went in as a prompt: a turn that runs unseen would hold it in its queue
		err = sv.prompted(ctx, s, d.Text, m, interrupt)
	}
	delete(m, "sending")
	m["path"] = string(path)
	if err != nil {
		m["refused"], line.Err = err.Error(), err.Error()
		e.Summary = oneLine(fmt.Sprintf("%s: not sent (%v): %q", d.Rule, err, d.Text))
		if errors.Is(err, act.ErrUnstable) {
			// the paste may sit on the input line, or have gone in: type nothing more at this stop
			m["unstable"] = true
		}
		if left {
			m["left"] = true // its case waits for the next run's look
		} else {
			evs = sv.cannot(ctx, s, stop, d, err)
		}
	} else {
		m["sent"], line.Sent = true, true
		e.Summary = oneLine(fmt.Sprintf("%s: sent %q (try %d) by %s", d.Rule, d.Text, d.Try, path))
		if isStalled { // what it did, for its owner to read and undo: a decided note
			if _, err := sv.Store.PutNote(ctx, resumed(s, stop, d.Text, interrupt, sv.now())); err != nil {
				m["note"] = err.Error()
			}
		}
	}
	e.Meta = meta(m)
	return sv.put(ctx, append([]store.Event{e}, evs...))
}

// leftover is the next run's look at a stalled turn whose Interrupt may have left its message on the input line
// (act.ErrUnstable): an interface slow to redraw can draw the paste after act stopped reading for it, and the message
// sits there unsent until its owner's next keys join it. act's Leftover sends it on while the turn runs and the
// request it was for is still unanswered, or clears the line once the request was answered. Only when this look
// fails too does the case open. e is the send's event, which takes what came of it.
func (sv *Supervisor) leftover(ctx context.Context, s *sessions.Session, stop Stop, e store.Event, starts map[int]uint64) (Line, error) {
	var m map[string]any
	json.Unmarshal([]byte(e.Meta), &m)
	delete(m, "left")
	text, asked := str(m["text"]), int64(num(m["request_at"]))
	line := Line{Session: s.Key, Name: s.Name, Rule: RuleStalled, Verdict: Act, Text: text, Why: "its last message may sit on its input line"}
	still := func() error {
		if stop.RequestAt.UnixMilli() != asked {
			return errAnswered // the scan no longer shows the turn waiting on that request
		}
		return sv.unanswered(s, stop.RequestAt)
	}
	path, err := sv.Sender.Leftover(ctx, act.TargetOf(s, starts[s.PID]), text, still)
	if err == nil {
		err = sv.prompted(ctx, s, text, m, true)
	}
	first := str(m["refused"])
	m["path"], e.TS = string(path), sv.now()
	var evs []store.Event
	switch {
	case err == nil:
		delete(m, "unstable")
		delete(m, "refused")
		m["sent"], m["late"], line.Sent = true, "sent", true
		e.Summary = oneLine(fmt.Sprintf("%s: sent %q (try %d) by %s, drawn late", RuleStalled, text, num(m["try"]), path))
		if _, err := sv.Store.PutNote(ctx, resumed(s, stop, text, true, sv.now())); err != nil {
			m["note"] = err.Error()
		}
	case errors.Is(err, act.ErrCleared) && errors.Is(err, errAnswered):
		m["late"], line.Err = "cleared", err.Error()
		e.Summary = oneLine(fmt.Sprintf("%s: cleared %q off its input line: %v", RuleStalled, text, err))
	default:
		m["late"], line.Err = err.Error(), err.Error()
		e.Summary = oneLine(fmt.Sprintf("%s: not sent (%s; then %v): %q", RuleStalled, first, err, text))
		c := Stop{At: time.UnixMilli(int64(num(m["stop_at"]))), Error: str(m["error"])}
		evs = append(evs, sv.openCase(ctx, s, c, RuleStalled, reasonPasted+": "+first+"; then: "+err.Error(), num(m["try"]), sv.now()))
	}
	e.Meta = meta(m)
	return line, sv.put(ctx, append([]store.Event{e}, evs...))
}

// cannot is the case a refusal opens, if it is one that will not pass by itself: a paste that may sit on the input
// line, a session nothing can type into, a harness whose input line act does not know, or a message act will not
// type. A dialog, a draft or a busy turn passes, and the next run checks again. A stalled turn no path reaches
// opens none: its needs note says what momentum could not do (Run).
func (sv *Supervisor) cannot(ctx context.Context, s *sessions.Session, stop Stop, d Decision, err error) []store.Event {
	switch {
	case d.Rule == RuleStalled && errors.Is(err, act.ErrNoPath):
		return nil
	case errors.Is(err, act.ErrUnstable):
		return []store.Event{sv.openCase(ctx, s, stop, d.Rule, reasonPasted+": "+err.Error(), d.Try, sv.now())}
	case errors.Is(err, act.ErrNoPath), errors.Is(err, act.ErrNoInput) && s.Tool != "claude" && s.Tool != "codex":
		return []store.Event{sv.openCase(ctx, s, stop, d.Rule, reasonNoWay+": "+err.Error(), d.Try, sv.now())}
	case errors.Is(err, act.ErrMessage), errors.Is(err, act.ErrCommand), errors.Is(err, act.ErrNoMessage):
		return []store.Event{sv.openCase(ctx, s, stop, d.Rule, "the message cannot be typed: "+err.Error(), d.Try, sv.now())}
	}
	return nil
}

// present records its owner seen at the session's pane at a stop: state is draft or mode while the check met one,
// and cleared once a check found the line empty after it. Each sighting moves its time.
func (sv *Supervisor) present(s *sessions.Session, stop Stop, state string) store.Event {
	why := map[string]string{"draft": "a draft on its input line: its owner is at the pane",
		"mode": "a tmux mode owns its keyboard: its owner is at the pane", "cleared": "its owner cleared the input line"}[state]
	return store.Event{Source: store.Supervise, TS: sv.now(), Session: s.Key, Harness: s.Tool, Model: s.Model, Cwd: s.Cwd,
		Actor: store.ActorDetector, Kind: KindPresent, SourceKey: fmt.Sprintf("%s@%d#present", s.Key, stop.At.UnixMilli()), Summary: why,
		Meta: meta(map[string]any{"state": state, "why": why, "stop_at": stop.At.UnixMilli()})}
}

// event is a supervise event about one session and one stop, keyed so that the same decision about the same
// stop, made again on the next run, is the same event; a message's key adds when it was sent.
func (sv *Supervisor) event(s *sessions.Session, stop Stop, d Decision, kind string, now time.Time, suffix string) store.Event {
	actor := store.ActorDetector
	if kind == KindAct {
		actor = store.ActorAgent
	}
	e := store.Event{Source: store.Supervise, TS: now, Session: s.Key, Harness: s.Tool, Model: s.Model, Cwd: s.Cwd, Actor: actor, Kind: kind,
		SourceKey: fmt.Sprintf("%s@%d#%s#%s#%d%s", s.Key, stop.At.UnixMilli(), d.Rule, kind, d.Try, suffix)}
	if s.Transcript != "" && s.Size >= 0 {
		e.Ref = fmt.Sprintf("%s@%d", s.Transcript, s.Size)
	}
	return e
}

// openCase is a case about one stop of one rule, for one reason; its notice goes out once.
func (sv *Supervisor) openCase(ctx context.Context, s *sessions.Session, stop Stop, rule, why string, tries int, now time.Time) store.Event {
	return sv.caseEvent(ctx, s, stop, rule, why, tries, now, false)
}

// caseEvent is openCase; a going case is on record for the owner while its rule keeps sending (closed, noted).
func (sv *Supervisor) caseEvent(ctx context.Context, s *sessions.Session, stop Stop, rule, why string, tries int, now time.Time, going bool) store.Event {
	reason := strings.SplitN(why, ":", 2)[0]
	e := store.Event{Source: store.Supervise, TS: now, Session: s.Key, Harness: s.Tool, Model: s.Model, Cwd: s.Cwd, Actor: store.ActorDetector,
		Kind: KindCase, SourceKey: fmt.Sprintf("case:%s:%s:%d:%s", s.Key, rule, stop.At.UnixMilli(), reason)}
	e.Summary = oneLine(fmt.Sprintf("%s: case: %s: %s", rule, firstNonEmpty(s.Name, s.Key), why))
	m := map[string]any{"family": "sessions", "rule": rule, "why": why, "tries": tries, "stop_at": stop.At.UnixMilli(), "error": stop.Error}
	if going {
		m["going"] = true
	}
	if !sv.seen(ctx, e) { // a new case: one problem note, and the notice, once
		title := fmt.Sprintf("momentum could not continue %s (%s)", sessionName(s), rule)
		if going {
			title = fmt.Sprintf("momentum keeps trying to continue %s (%s)", sessionName(s), rule)
		} else if reason == reasonRepeat {
			title = fmt.Sprintf("momentum stopped continuing %s (%s): it keeps stopping the same way", sessionName(s), rule)
		}
		detail := why + "."
		if last := firstNonEmpty(stop.Error, Asked(stop.Words), stop.Words); last != "" {
			detail += " It stopped on: " + clip(last, 160)
		}
		if _, err := sv.Store.PutNote(ctx, store.SessionProblem(s.Key, title, detail, now)); err != nil {
			m["note"] = err.Error()
		}
		if len(sv.Notice) > 0 {
			args := append(append([]string{}, sv.Notice[1:]...), title)
			nctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if err := exec.CommandContext(nctx, sv.Notice[0], args...).Run(); err != nil {
				m["notice"] = err.Error()
			}
			cancel()
		}
	}
	e.Meta = meta(m)
	return e
}

// seen reports whether the store already holds the event: a case's notice goes out once.
func (sv *Supervisor) seen(ctx context.Context, e store.Event) bool {
	evs, err := sv.Store.SuperviseEvents(ctx, e.Session, time.Time{})
	if err != nil {
		return true
	}
	for _, x := range evs {
		if x.SourceKey == e.SourceKey {
			return true
		}
	}
	return false
}

// sent is one message momentum typed, or began to type, into a session, from its event.
type sent struct {
	at     time.Time
	rule   string
	try    int
	seq    int
	stopAt time.Time
	key    string
	text   string
	wake   string          // the run an overdue resync was for (its key)
	result map[string]bool // its outcomes so far
}

type past struct {
	sends     []sent         // sent or being sent, oldest first
	cases     []caseRec      // cases opened, oldest first
	texts     []string       // every text momentum typed, or may have typed, into the session, folded
	presentAt time.Time      // when its owner was last seen at the pane: a draft, a tmux mode, a line he cleared
	atPane    map[int64]bool // the stops (their ms) whose last check met a draft or a mode
	keys      map[string]bool
	escapes   []time.Time         // the interruptions momentum's own Escapes left in the transcript
	wakes     map[string]bool     // the wakeups and runs (their keys) a resync was typed for
	dryWakes  map[string]bool     // the wakeups and runs the overdue rule, dry, recorded a resync for
	refused   map[string]refusal  // a stalled turn's last look, by key: one per stop, try and request
	idleAt    map[int64]time.Time // by request (ms), the first look that found a stalled turn's screen idle
	left      *store.Event        // a stalled turn's interrupt that may have left its message on the input line, unlooked at
}

// refusal is the last look at a stalled turn for the request it waits on: refused, and why, or let through.
type refusal struct {
	why    string
	noPath bool // a look since the last that went through found no terminal or queue reaching it
	passed bool // the last look went through
}

type caseRec struct {
	at     time.Time
	rule   string
	stopAt time.Time
	reason string // why, up to its first colon
	going  bool   // its rule keeps sending: the case is on record, and does not close the rule
}

// The cases about the session's input line, not about one stop: a turn of the session's own changes neither. And
// the case of a message that did not show up, which is about the stop unless the one before it was the same.
const (
	reasonPasted       = "pasted, not known to be submitted" // the paste may still sit on the line
	reasonNoWay        = "no way to type into it"
	reasonNotDelivered = "not delivered"
	// reasonRepeat is a session the transient rule's messages kept moving on to another transient stop, as many in a
	// row as the rule has waits, since its owner's last turn: no turn of the session's own lifts it, only his.
	reasonRepeat = "keeps stopping"
)

func history(evs []store.Event) past {
	h := past{keys: map[string]bool{}, atPane: map[int64]bool{}, wakes: map[string]bool{}, dryWakes: map[string]bool{},
		refused: map[string]refusal{}, idleAt: map[int64]time.Time{}}
	outcomes := map[string]map[string]bool{}
	for _, e := range evs {
		h.keys[e.SourceKey] = true
		var m map[string]any
		json.Unmarshal([]byte(e.Meta), &m)
		switch e.Kind {
		case KindWait:
			if strings.Contains(e.SourceKey, "#idle@") {
				h.idleAt[int64(num(m["request_at"]))] = e.TS
			}
		case KindAct:
			if strings.Contains(e.SourceKey, "#refused@") {
				h.refused[e.SourceKey] = refusal{why: str(m["refused"]), noPath: m["no_path"] == true, passed: m["passed"] == true}
			}
			if m["left"] == true {
				h.left = &e
			}
			if e.Experiment != "" {
				if k := str(m["wake_key"]); k != "" {
					h.dryWakes[k] = true
				}
				continue // what a dry rule would have sent
			}
			sending, _ := m["sending"].(bool) // a run that died after it began to type
			ok, _ := m["sent"].(bool)
			if unstable, _ := m["unstable"].(bool); ok || sending || unstable {
				h.texts = append(h.texts, fold(str(m["text"])))
				if at := num(m["interrupted_at"]); at > 0 {
					h.escapes = append(h.escapes, time.UnixMilli(int64(at)))
				}
			}
			if !ok && !sending {
				continue
			}
			if k := str(m["wake_key"]); k != "" {
				h.wakes[k] = true
			}
			h.sends = append(h.sends, sent{at: e.TS, rule: str(m["rule"]), try: num(m["try"]), seq: num(m["seq"]), key: e.SourceKey,
				stopAt: time.UnixMilli(int64(num(m["stop_at"]))), text: fold(str(m["text"])), wake: str(m["wake_key"])})
		case KindPresent:
			if e.TS.After(h.presentAt) {
				h.presentAt = e.TS
			}
			state := str(m["state"])
			h.atPane[int64(num(m["stop_at"]))] = state == "draft" || state == "mode"
		case KindOutcome:
			of := str(m["of"])
			if outcomes[of] == nil {
				outcomes[of] = map[string]bool{}
			}
			outcomes[of][str(m["result"])] = true
		case KindCase:
			h.cases = append(h.cases, caseRec{at: e.TS, rule: str(m["rule"]), stopAt: time.UnixMilli(int64(num(m["stop_at"]))),
				reason: strings.SplitN(str(m["why"]), ":", 2)[0], going: m["going"] == true})
		}
	}
	for i := range h.sends {
		h.sends[i].result = outcomes[h.sends[i].key]
		if h.sends[i].result == nil {
			h.sends[i].result = map[string]bool{}
		}
	}
	return h
}

// moved reports a message whose turn did work, however that turn ended: the episode it was sent in is over.
func (s sent) moved() bool { return s.result[Worked] || s.result[WorkedThenFailed] }

func (h past) last() *sent {
	if len(h.sends) == 0 {
		return nil
	}
	return &h.sends[len(h.sends)-1]
}

// tries counts each rule's messages since the owner's last turn, since the last of the rule's messages whose
// turn did work, and since a case of the rule that the session moved on from (reopened): the episode still going,
// however long ago it began.
func (h past) tries(ownerAt time.Time, reopened map[string]time.Time) Tries {
	t := Tries{}
	from := map[string]time.Time{}
	for _, s := range h.sends {
		// a resync that worked does not start the count again: a session whose runs keep not starting is a case
		if s.moved() && s.rule != RuleOverdue && s.at.After(from[s.rule]) {
			from[s.rule] = s.at
		}
	}
	for _, s := range h.sends {
		if s.at.After(ownerAt) && s.at.After(from[s.rule]) && s.at.After(reopened[s.rule]) {
			t[s.rule]++
		}
	}
	return t
}

// repeats counts the transient rule's messages in a row, since the owner's last turn, whose turn did work and then
// met a transient error again (WorkedThenFailed): each such message ended its episode, and tries starts the next one
// from zero, so only this count bounds how many such stops in a row the rule carries a session through without
// him. A message whose turn worked and ended without an error ends the run, and so does one whose turn stopped
// otherwise (another kind of error) and a message of another rule (its stop was another kind); a message that failed
// again with no work is part of its episode, and leaves the count as it is. Only the transient rule records a turn that worked and failed again: every other rule's stop after a
// message of its own is FailedAgain, which its tries bound already.
func (h past) repeats(ownerAt time.Time) int {
	n := 0
	for _, s := range h.sends {
		switch {
		case !s.at.After(ownerAt):
		case s.rule != RuleTransient || s.result[Worked] || s.result[Otherwise]:
			n = 0
		case s.result[WorkedThenFailed]:
			n++
		}
	}
	return n
}

// heldForOwner reports a case since the owner's last turn that holds a rule until he comes back because the session
// kept stopping (reasonRepeat): its problem note stands until he does, whatever the session's own turns do.
func (h past) heldForOwner(ownerAt time.Time) bool {
	for _, c := range h.cases {
		if c.reason == reasonRepeat && c.at.After(ownerAt) {
			return true
		}
	}
	return false
}

// overdueTries counts the overdue rule's resyncs for the stop's run: those for runs of the same job, or for the
// same loop's wakeups, since the owner's last turn and since that job or loop last ran.
func (h past) overdueTries(stop Stop, ownerAt time.Time) int {
	from := ownerAt
	if stop.WakeRan.After(from) {
		from = stop.WakeRan // its job, or its loop, ran since: its runs come again, so the count does too
	}
	n := 0
	for _, s := range h.sends {
		if s.rule == RuleOverdue && s.at.After(from) && runOwner(s.wake) == runOwner(stop.WakeKey) {
			n++
		}
	}
	return n
}

// runOwner is the job or the loop a run's key names: its job's id, or the loop's wakeups.
func runOwner(key string) string {
	if strings.HasPrefix(key, "wakeup@") {
		return "wakeup"
	}
	owner, _, _ := strings.Cut(key, "@")
	return owner
}

// closed reports a rule momentum must not send for again: a case is open for it since the owner's last turn
// (tries used up, a message that did not land or stayed on the input line). It stays closed until he comes back,
// or until the session moves on from the stop the case was about (reopened): a session nobody types into, which
// its own scheduled runs drive, would otherwise keep the rule shut for good. A going case does not close its rule.
func (h past) closed(rule string, ownerAt time.Time, reopened map[string]time.Time) bool {
	_, ok := h.closedBy(rule, ownerAt, reopened)
	return ok
}

// closedBy is the newest case that closes the rule (closed), by its place in the cases.
func (h past) closedBy(rule string, ownerAt time.Time, reopened map[string]time.Time) (int, bool) {
	for i := len(h.cases) - 1; i >= 0; i-- {
		if c := h.cases[i]; c.rule == rule && c.at.After(ownerAt) && c.at.After(reopened[rule]) && !c.going {
			return i, true
		}
	}
	return -1, false
}

// lifts reports whether a turn of the session's own lifts the closing case at i (reopened). It does not lift an
// overdue case: that is about one job's runs, which another job's turn says nothing of, and its tries already
// count from that job's last run (overdueTries). Nor a case about the input line: a session nothing can type into
// would get a case at each of its runs, and a paste may still sit there. Nor a second message in a row that did
// not show up, with none of the rule's delivered since the first: its messages do not reach the session, and each
// of its runs would cost a message, a case and a notice.
func (h past) lifts(i int, ownerAt time.Time) bool {
	if i < 0 || i >= len(h.cases) {
		return false
	}
	c := h.cases[i]
	if c.going || c.rule == RuleOverdue || c.reason == reasonNoWay || c.reason == reasonPasted || c.reason == reasonRepeat {
		return false
	}
	if c.reason != reasonNotDelivered {
		return true
	}
	for j := i - 1; j >= 0; j-- {
		p := h.cases[j]
		if p.going || p.rule != c.rule {
			continue
		}
		if p.reason != reasonNotDelivered || !p.at.After(ownerAt) {
			return true
		}
		for _, s := range h.sends {
			if s.rule == c.rule && s.at.After(p.at) && s.at.Before(c.at) && s.result[Delivered] {
				return true
			}
		}
		return false
	}
	return true
}

// reopened is, by rule, when the newest case that closed it stopped holding: a turn began after the case, so the
// session moved on from the stop the case was about, and a stop since is a new episode with tries of its own.
// The turn dates from what opened it (began): a message that lands after its own case is still that stop's. A
// harness that does not date its turns reopens nothing, and some cases no turn lifts (lifts).
func (h past) reopened(ownerAt, turnBegan time.Time) map[string]time.Time {
	out := map[string]time.Time{}
	for i, c := range h.cases {
		boundary := c.at
		if c.reason == reasonNotDelivered {
			for j := len(h.sends) - 1; j >= 0; j-- {
				send := h.sends[j]
				if send.rule == c.rule && send.stopAt.Equal(c.stopAt) && !send.at.After(c.at) && send.result[NotDelivered] {
					boundary = send.at
					break
				}
			}
		}
		if h.lifts(i, ownerAt) && c.at.After(ownerAt) && turnBegan.After(boundary) && c.at.After(out[c.rule]) {
			out[c.rule] = c.at
		}
	}
	return out
}

// began is when what opened the session's last turn dates from: the turn's own start, or, for a turn one of
// momentum's messages opened, when that message was sent. A message may land long after it was typed, so its
// turn says nothing new about a case opened in between. A text momentum typed and has no send for dates from
// nowhere.
func (h past) began(s *sessions.Session) time.Time {
	text := lastUser(s)
	// the last input came with the turn or after its start (a harness may record the start first, by seconds):
	// one long before it opened an earlier turn
	if s.UserAt.Before(s.TurnBegan.Add(-2*time.Second)) || !h.ours(text) {
		return s.TurnBegan
	}
	text = fold(text)
	for i := len(h.sends) - 1; i >= 0; i-- {
		if h.sends[i].text == text && !h.sends[i].at.After(s.TurnBegan) {
			return h.sends[i].at
		}
	}
	return time.Time{}
}

// noted reports a going case on record for the rule's episode: since the owner's last turn and since the session
// moved on from a case of the rule (reopened), with none of the rule's messages moving the session since. One
// case per episode, however many tries follow.
func (h past) noted(rule string, ownerAt time.Time, reopened map[string]time.Time) bool {
	for _, c := range h.cases {
		if !c.going || c.rule != rule || !c.at.After(ownerAt) || !c.at.After(reopened[rule]) {
			continue
		}
		worked := false
		for _, s := range h.sends {
			worked = worked || s.rule == rule && s.moved() && s.at.After(c.at)
		}
		if !worked {
			return true
		}
	}
	return false
}

// presence is when the owner was last at the session: his last turn by the store; the harness's last user turn,
// unless it is one of momentum's own messages word for word; a local command or an interruption; an ask of the
// session's he answered; a draft or a tmux mode that kept a message out; or the session's process starting (he
// opened it). The rules hold while it is recent.
func (h past) presence(s *sessions.Session, ownerAt, answered time.Time) time.Time {
	at := ownerAt
	control := s.ControlAt
	if h.ourEscape(control) {
		control = time.Time{} // the interruption is momentum's own Escape, not its owner's
	}
	for _, t := range []time.Time{control, answered, h.presentAt, s.Started} {
		if t.After(at) {
			at = t
		}
	}
	if s.UserAt.After(at) && !h.ours(lastUser(s)) {
		at = s.UserAt
	}
	return at
}

// ourEscape reports whether an interruption at t is momentum's own: the transcript's record of the Escape it
// pressed after one of its messages, as the run that sent it read it.
func (h past) ourEscape(t time.Time) bool {
	for _, e := range h.escapes {
		if !t.IsZero() && t.UnixMilli() == e.UnixMilli() {
			return true
		}
	}
	return false
}

// ours reports whether text is one of the messages momentum typed, or may have typed, into the session.
func (h past) ours(text string) bool {
	text = fold(text)
	for _, t := range h.texts {
		if t != "" && t == text {
			return true
		}
	}
	return false
}

// ownerTurn is the newest of the owner's turns (newest first) that is his: not one of momentum's messages, and
// not a turn that opens with the marker and came within DeliveryWait of a message, which the store may have
// credited to him.
func (h past) ownerTurn(marks []store.Mark) time.Time {
	m, _ := h.ownerMark(marks)
	return m.At
}

func (h past) ownerMark(marks []store.Mark) (store.Mark, bool) {
	for _, m := range marks {
		if h.his(m) {
			return m, true
		}
	}
	return store.Mark{}, false
}

// his reports whether a turn the store credits to the owner is his (ownerTurn).
func (h past) his(m store.Mark) bool {
	if h.ours(m.Summary) {
		return false
	}
	near := false
	for _, s := range h.sends {
		near = near || !m.At.Before(s.at.Add(-2*time.Second)) && m.At.Before(s.at.Add(DeliveryWait))
	}
	return !near || !strings.HasPrefix(strings.TrimSpace(m.Summary), Marker)
}

// turnFor is the owner's request the session's last turn served, as the store keeps his words: his last turn,
// when it opened that turn or came while it ran, or when the input since is the transient message that already
// quoted it (a retry serves the same request). Empty when something else opened the turn (a scheduled run, a
// notification, another rule's message, a turn of his the store does not hold yet), when the harness dates
// neither its user text nor its turn, or when the store holds no turn of his.
//
// A turn that only tells the session to go on (Nudge) names no work, so before is then the last request in his
// own words before it: his newest turn that says more, among the turns read (beforeTurns). Whatever else came
// between the two is not looked at: the message says whose words it quotes and no more. A retry serves the same
// turn: the message it follows quoted that request.
func (h past) turnFor(s *sessions.Session, marks []store.Mark) (turn, before string) {
	m, ok := h.ownerMark(marks)
	if !ok || s.UserAt.IsZero() && s.TurnBegan.IsZero() {
		return "", ""
	}
	turn = m.Summary
	if Nudge(turn) {
		for _, b := range marks {
			if b.At.Before(m.At) && h.his(b) && !Nudge(b.Summary) {
				before = b.Summary
				break
			}
		}
	}
	const skew = 2 * time.Second
	opened := m.At
	if l := h.last(); s.UserAt.After(opened) && l != nil && l.rule == RuleTransient && fold(lastUser(s)) == l.text && quotes(l.text, turn, before) {
		opened = s.UserAt
	}
	if s.UserAt.After(opened.Add(skew)) || s.TurnBegan.After(opened.Add(skew)) {
		return "", ""
	}
	return turn, before
}

// beforeTurns is how many of the owner's last turns are read for his request before a nudge.
const beforeTurns = 20

// quotes reports whether text, folded, is the transient message for a turn request opened, with the request
// before it when request is a nudge.
func quotes(text, request, before string) bool {
	return text == fold(act.SafeText(TransientText(Stop{TurnFor: request, Before: before})))
}

// lastUser is the text of the session's last user-role entry, from its activity log.
func lastUser(s *sessions.Session) string {
	if s.Log == nil {
		return ""
	}
	items, _ := s.Log.Since(max(0, s.Log.Seq()-400))
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Role == sessions.RoleUser {
			return items[i].Text
		}
	}
	return ""
}

// outcome records what came of the session's last message, once each, and reports whether it is resolved: it
// showed up as a user turn of the session, or did not within DeliveryWait; then the turn it opened worked,
// stopped the same way again (for the transient rule, after doing work or without any), or stopped otherwise.
func (sv *Supervisor) outcome(ctx context.Context, s *sessions.Session, stop Stop, h *past, now time.Time, put *[]store.Event) bool {
	l := h.last()
	if l == nil {
		return true
	}
	mk := func(result string) store.Event {
		l.result[result] = true
		return store.Event{Source: store.Supervise, TS: now, Session: s.Key, Harness: s.Tool, Actor: store.ActorDetector, Kind: KindOutcome,
			SourceKey: l.key + "#outcome#" + result, Summary: oneLine(fmt.Sprintf("%s: %s, try %d", l.rule, result, l.try)),
			Meta: meta(map[string]any{"of": l.key, "rule": l.rule, "result": result, "sent_at": l.at.UnixMilli()})}
	}
	if l.result[NotDelivered] || l.moved() || l.result[FailedAgain] || l.result[Otherwise] {
		return true
	}
	if !l.result[Delivered] {
		landed := !s.UserAt.Before(l.at.Add(-2*time.Second)) && landedSince(s, l.seq, l.text)
		switch {
		case landed:
			*put = append(*put, mk(Delivered))
		case now.Sub(l.at) >= DeliveryWait:
			c := Stop{At: l.stopAt, Error: stop.Error}
			*put = append(*put, mk(NotDelivered), sv.openCase(ctx, s, c, l.rule, reasonNotDelivered+": the message did not show up as its turn", l.try, now))
			h.cases = append(h.cases, caseRec{at: now, rule: l.rule, stopAt: l.stopAt, reason: reasonNotDelivered}) // closed from this run on
			return true
		default:
			return false
		}
	}
	if stop.Working || !stop.At.After(l.at) {
		return true // the turn it opened still runs, or has not stopped yet
	}
	again := false
	switch l.rule {
	case RuleTransient:
		again = ErrorClass(stop.Error) == Transient
	case RuleAccess:
		again = isAccess(stop.Error)
	case RuleCutoff:
		again = Cutoff(stop.Words)
	case RulePromise:
		again = Promise(stop.Words) != "" && stop.Tasks == 0 && stop.WakeAt.IsZero() && stop.Loop == ""
	}
	switch {
	case again && l.rule == RuleTransient && worked(s, l.seq, l.text): // a new error in a session the message did move
		*put = append(*put, mk(WorkedThenFailed))
	case again:
		*put = append(*put, mk(FailedAgain))
	case stop.Error == "" && worked(s, l.seq, l.text):
		*put = append(*put, mk(Worked))
	default: // no work, or it stopped on another error
		*put = append(*put, mk(Otherwise))
	}
	return true
}

// landedSince reports a user-role entry in the session's log since sequence number seq that is the message, text
// folded: it showed up as a turn, whatever came after it.
func landedSince(s *sessions.Session, seq int, text string) bool {
	if s.Log == nil || text == "" {
		return false
	}
	items, _ := s.Log.Since(seq)
	for _, it := range items {
		if it.Role == sessions.RoleUser && fold(it.Text) == text {
			return true
		}
	}
	return false
}

// worked reports a tool call in the turn the message opened: in the session's log since sequence number seq, after
// the message's own user entry (text folded) and before the next user or peer entry, which is another turn's. A
// log that no longer holds the message's entry is read from its start.
func worked(s *sessions.Session, seq int, text string) bool {
	if s.Log == nil {
		return false
	}
	items, _ := s.Log.Since(seq)
	for i, it := range items {
		if it.Role == sessions.RoleUser && fold(it.Text) == text {
			items = items[i+1:]
			break
		}
	}
	for _, it := range items {
		switch it.Role {
		case sessions.RoleTool:
			return true
		case sessions.RoleUser, sessions.RolePeer:
			return false
		}
	}
	return false
}

func isAccess(text string) bool {
	c := ErrorClass(text)
	return c == Login || c == Limit || c == Org
}

// StopOf is a live session's stop: the facts the rules read, from the session layer. presence is when its owner
// was last at it.
func StopOf(s *sessions.Session, presence time.Time) Stop {
	st := Stop{Key: s.Key, Tool: s.Tool, Name: s.Name, Where: s.Where, Auto: s.Auto, Phase: s.Phase, At: s.Since,
		Words: Words(s.LastText), Working: s.TurnOpen, Busy: s.Now != "", Tasks: len(s.Tasks), WakeAt: s.WakeAt, Loop: s.Loop,
		ResumedAt: s.ResumedAt, RequestAt: s.RequestAt, Queued: s.Queued, Runs: s.Runs, OwnerAt: presence,
		TurnBegan: s.TurnBegan, IdleAt: s.IdleSince, Started: s.Started}
	switch s.AskKind {
	case sessions.AskError:
		st.Error = strings.TrimPrefix(s.Ask, "stopped on an error: ")
	case sessions.AskQuestion, sessions.AskPlan, sessions.AskPermission:
		if s.Blocking() {
			st.Ask = s.AskKind
		}
	}
	return st
}

// StoreSession is the session's id in the store's events: a Claude Code transcript's name, a Codex thread, a
// Hermes conversation, an opencode session, a pi session.
func StoreSession(s *sessions.Session) string { return StoreSessionOf(s.Tool, s.Key, s.Transcript) }

// StoreSessionOf is that id from what a sessions run records of a session in its events: its harness, its key
// and its transcript (empty when it knew none). A Claude Code session is its transcript's name (a background job
// is keyed by its job), Hermes and opencode drop their key's prefix, pi is the session id its transcript's name
// ends with; any other key is the id.
func StoreSessionOf(tool, key, transcript string) string {
	switch {
	case tool == "claude" && transcript != "":
		return strings.TrimSuffix(filepath.Base(transcript), ".jsonl")
	case tool == "hermes":
		return strings.TrimPrefix(key, "hermes:")
	case tool == "opencode":
		return strings.TrimPrefix(key, "opencode:")
	case tool == "pi" && transcript != "":
		return pi.ID(transcript)
	case tool == "pi" && strings.HasPrefix(key, "pi:"):
		return pi.ID(strings.TrimPrefix(key, "pi:") + ".jsonl")
	}
	return key
}

// credentials adds to a probe that the owner logged in again: Claude Code rewrote its credentials after a login
// error.
type credentials struct {
	inner Probe
	path  string
	hold  time.Duration // a login is the owner at the machine: the sign counts once the owner window after it passed
}

func (c credentials) AccessBack(class string, since time.Time) (time.Time, bool) {
	back, ok := c.inner.AccessBack(class, since)
	if class != Login {
		return back, ok
	}
	if fi, err := os.Stat(c.path); err == nil && fi.ModTime().After(since) {
		if at := fi.ModTime().Add(c.hold); !ok || at.Before(back) {
			return at, true
		}
	}
	return back, ok
}

func (sv *Supervisor) sleep(ctx context.Context) (slept, woke time.Time) {
	if sv.Sleep != nil {
		return sv.Sleep(ctx)
	}
	return lastSleep(ctx)
}

// lastSleep is when the machine's last suspend began and ended, by systemd's sleep target, which goes active as
// the machine suspends and inactive as it resumes. Zero when it has not slept since it booted, or systemd cannot
// tell.
func lastSleep(ctx context.Context) (slept, woke time.Time) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "show", "sleep.target", "--property=ActiveEnterTimestamp,InactiveEnterTimestamp", "--timestamp=unix").Output()
	if err != nil {
		return time.Time{}, time.Time{}
	}
	return parseSleep(string(out))
}

// parseSleep reads systemctl's properties of the sleep target: when it went active (the suspend) and inactive
// (the wake).
func parseSleep(out string) (slept, woke time.Time) {
	for _, l := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
		n, err := strconv.ParseInt(strings.TrimPrefix(v, "@"), 10, 64)
		if err != nil || n <= 0 {
			continue
		}
		switch k {
		case "ActiveEnterTimestamp":
			slept = time.Unix(n, 0)
		case "InactiveEnterTimestamp":
			woke = time.Unix(n, 0)
		}
	}
	return slept, woke
}

// promptedWait is how long a stalled turn's message has to show up in the transcript as the prompt of a turn: the
// one after the turn its Escape ended, or the one it opened the plain way.
var promptedWait = 10 * time.Second

// interruptWait is how long, once the message shows as a prompt, the run reads on for the interruption its Escape
// recorded: Claude Code may write it a moment after the prompt.
var interruptWait = claude.InterruptSkew

// prompted waits for the session's transcript to show the message as the prompt of a turn, after the Escape that
// ended the turn the message waited behind (escaped) or the plain way's Enter, and notes in m whether the
// transcript recorded the Escape's interruption, which Claude Code writes before the prompt or a moment after it.
// When it does not show, the message is in a state nobody can tell (on the input line, in the queue): ErrUnstable.
func (sv *Supervisor) prompted(ctx context.Context, s *sessions.Session, text string, m map[string]any, escaped bool) error {
	look := sv.Prompted
	if look == nil {
		look = func(_ context.Context, s *sessions.Session, text string) (bool, time.Time, error) {
			return claude.Prompted(s.Transcript, s.Size, text)
		}
	}
	end := time.Now().Add(promptedWait)
	var shown time.Time // when the message first showed as a prompt, its interruption not on record yet
	note := func(interrupted time.Time) error {
		if !escaped {
			interrupted = time.Time{} // the plain way pressed no Escape: an interruption on record is someone else's
		}
		m["interrupted"] = !interrupted.IsZero()
		if !interrupted.IsZero() {
			m["interrupted_at"] = interrupted.UnixMilli()
		}
		return nil
	}
	for {
		found, interrupted, err := look(ctx, s, text)
		if err == nil && found {
			if !escaped || !interrupted.IsZero() {
				return note(interrupted)
			}
			if shown.IsZero() {
				shown = time.Now()
			}
		}
		switch {
		case !shown.IsZero() && time.Since(shown) >= interruptWait:
			return note(time.Time{}) // it went in; its interruption was not on record in time
		case shown.IsZero() && !time.Now().Before(end):
			if err != nil {
				return fmt.Errorf("%w: the transcript: %v", act.ErrUnstable, err)
			}
			return fmt.Errorf("%w: the transcript shows no turn that it opened", act.ErrUnstable)
		}
		select {
		case <-ctx.Done():
			if !shown.IsZero() {
				return note(time.Time{})
			}
			return fmt.Errorf("%w: %v", act.ErrUnstable, ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// unanswered checks that the request a stalled turn waits on is still unanswered: just before the paste and just
// before the Escape on Interrupt's way, and before the message is recorded as being sent on the plain way.
// Something written since the scan (a reply, a call, an input) means the turn went on.
func (sv *Supervisor) unanswered(s *sessions.Session, sent time.Time) error {
	look := sv.Answered
	if look == nil {
		look = func(s *sessions.Session, sent time.Time) (bool, error) {
			return claude.Answered(s.Transcript, s.Size, sent)
		}
	}
	answered, err := look(s, sent)
	switch {
	case err != nil:
		return err
	case answered:
		return errAnswered
	}
	return nil
}

func meta(m map[string]any) string {
	b, _ := json.Marshal(m)
	return string(b)
}

func str(v any) string { s, _ := v.(string); return s }

func num(v any) int {
	f, _ := v.(float64)
	return int(f)
}

func oneLine(s string) string { return clip(s, 240) }

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if strings.TrimSpace(x) != "" {
			return x
		}
	}
	return ""
}
