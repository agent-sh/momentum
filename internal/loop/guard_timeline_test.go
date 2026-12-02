package loop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-sh/momentum/internal/store"
)

func TestGuardTimelineModelOverLandingsAndFilings(t *testing.T) {
	base := time.UnixMilli(1_700_000_000_000)
	for _, path := range []string{"loop", "base merge", "other branch", "content"} {
		for _, wait := range []time.Duration{time.Hour, 15 * aDay} {
			landed := base.Add(wait)
			reached := landed
			if path == "other branch" || path == "content" {
				reached = reached.Add(3 * aDay)
			}
			watch := reached.Add(aDay)
			times := guardTimes{count: base, reached: reached, watch: watch, end: watch.Add(guardRetention),
				away: [][2]time.Time{{watch.Add(time.Hour), watch.Add(2 * time.Hour)}}}
			dates := []time.Time{base.Add(-time.Millisecond), base, landed, reached.Add(-time.Millisecond), reached, watch,
				watch.Add(time.Hour), times.end.Add(-time.Millisecond), times.end, times.end.Add(time.Millisecond)}
			for _, date := range dates {
				for _, stored := range dates {
					for _, kept := range []bool{false, true} {
						for _, tool := range []string{"one", "another"} {
							event := store.Event{Source: "fixture", SourceKey: "stable", TS: stored, Tool: tool}
							ref := caseEvent{Evidence: store.Evidence{Ref: "ev:" + event.ID(), At: date, Tool: tool}, Event: event, Found: kept}
							var signal []store.Event
							if kept {
								signal = []store.Event{event, event}
							}
							for _, filed := range []time.Time{date, reached, watch, times.end.Add(aDay)} {
								ref.Evidence.Added = filed
								got := sortGuard(times, []caseEvent{ref, ref}, signal, "one")
								want := guardRecurRule
								if date.Before(reached) {
									want = guardHistoryRule
								} else if !kept {
									want = guardLostRule
								}
								if got.rows[event.ID()] != want || len(got.rows) != 1 ||
									(len(got.recurrences) == 1) != (want == guardRecurRule) ||
									(len(got.history) == 1) != (want == guardHistoryRule && kept) ||
									(got.own == "") != (want == guardHistoryRule && tool != "one") {
									t.Fatalf("%s date %s stored %s filed %s kept %t: %+v, want %s", path, date, stored, filed, kept, got, want)
								}
								if len(got.recurrences) != 0 && !got.recurrences[0].TS.Equal(date) {
									t.Fatalf("rewrite moved the filed date %s to %s", date, got.recurrences[0].TS)
								}
							}
						}
					}
				}
			}
			// A signal without a file follows its event date. A future-dated row is
			// still a recurrence once the store has it, even after the watch ends.
			for _, at := range dates {
				e := store.Event{Source: "fixture", SourceKey: "plain", TS: at}
				final := sortGuard(times, nil, []store.Event{e}, "")
				provisional := sortGuard(guardTimes{count: base}, nil, []store.Event{e}, "")
				if (final.rows[e.ID()] == guardRecurRule) != !at.Before(reached) ||
					(provisional.rows[e.ID()] == guardPendingRule) != !at.Before(base) {
					t.Fatalf("signal-only %s, %s", path, at)
				}
			}
		}
	}
}

func TestGuardTimelineTable(t *testing.T) {
	spec, err := os.ReadFile(filepath.Join("..", "..", "SPEC.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		reader, cut string
		rule        guardRule
	}{
		{"Proposal", "Count time", guardHistoryRule}, {"Landing and close recount", "Reached base", guardHistoryRule},
		{"Deployed, measuring and post-close readers", "Reached base", guardRecurRule},
		{"Unresolved event reference", "Reached base", guardLostRule}, {"Before the proposed change lands", "Count time", guardPendingRule},
	} {
		if !strings.Contains(string(spec), fmt.Sprintf("| %s | %s | %s |", row.reader, row.cut, row.rule)) {
			t.Fatalf("reader missing from SPEC: %+v", row)
		}
	}
}

func TestGuardTimelineHandLandingKeepsItsFirstBaseObservation(t *testing.T) {
	for _, content := range []bool{false, true} {
		t.Run(fmt.Sprint("content=", content), func(t *testing.T) {
			ctx := context.Background()
			s, c, f, p := proposedHand(t)
			first := s.now().Add(20 * aDay).Truncate(time.Millisecond)
			clock := first
			s.Now = func() time.Time { return clock }
			if content {
				pushOther(t, f, "main", map[string]string{
					"internal/capacity/names.go":      "package capacity\n\n// Named is the count.\nfunc Named() int { return 42 }\n",
					"internal/capacity/names_test.go": "package capacity\n\nimport \"testing\"\n\nfunc TestNamed(t *testing.T) {\n\tif Named() != 42 {\n\t\tt.Fatal(Named())\n\t}\n}\n",
				})
				s.GH = script(t, t.TempDir(), "gh", `echo '{"state":"CLOSED"}'`)
			} else {
				run(t, p.Host, "git", "push", "-q", "origin", p.Head+":refs/heads/main")
				s.GH = script(t, t.TempDir(), "gh", `echo '{"state":"MERGED","baseRefName":"other","mergedAt":"`+
					first.Add(-3*aDay).UTC().Format(time.RFC3339)+`","mergeCommit":{"oid":"`+p.Head+`"}}'`)
			}
			if _, err := s.reconcileHand(ctx, c.ID); !held(err) {
				t.Fatalf("first recount should wait: %v", err)
			}
			onDisk, _, err := s.Load(c.ID)
			if err != nil || !onDisk.ReachedAt.Equal(first) || onDisk.State != Proposed {
				t.Fatalf("lost base observation before retry: %s, %s, %v", onDisk.ReachedAt, onDisk.State, err)
			}
			clock = first.Add(p.Plan.Window)
			got, err := s.reconcileHand(ctx, c.ID)
			log, _ := s.Store.CaseLog(ctx, c.ID)
			if err != nil || got.State != Landed || !got.ReachedAt.Equal(first) || got.Plan.Units != "" ||
				!slices.ContainsFunc(log, func(e store.CaseEntry) bool { return e.Action == "measured by hand" }) {
				t.Fatalf("bounded recount: %+v, %v", got, err)
			}
		})
	}
}

func TestGuardTimelineExposureAtItsCuts(t *testing.T) {
	reached := time.UnixMilli(1_700_000_000_000).Truncate(time.Hour)
	watch := reached.Add(10 * time.Minute)
	times := guardTimes{reached: reached, watch: watch, end: watch.Add(guardRetention),
		away: [][2]time.Time{{reached.Add(time.Hour + 20*time.Minute), reached.Add(time.Hour + 25*time.Minute)}}}
	for _, tc := range []struct {
		at      time.Time
		watched bool
	}{
		{watch.Add(-time.Millisecond), false}, {watch, true},
		{reached.Add(time.Hour), false}, {reached.Add(2 * time.Hour), true},
		{times.end.Add(-time.Millisecond), true}, {times.end, false},
	} {
		e := store.Event{Source: "fixture", SourceKey: fmt.Sprint(tc.at.UnixMilli()), TS: tc.at}
		if got := sortGuard(times, nil, []store.Event{e}, ""); len(got.recurrences) != 1 || times.watches(e) != tc.watched {
			t.Fatalf("at %s, expected recurrence and watched=%v, got %+v", tc.at, tc.watched, got)
		}
	}
}

func TestGuardTimelineRecursBeforeItCanWatch(t *testing.T) {
	m := guarded(t, time.Hour, toolSignal.Source, nil)
	run(t, m.repo, "git", "checkout", "-q", "HEAD~1")
	put(t, m.st, []store.Event{toolResult("between-landing-and-watch", m.deployed.Add(time.Millisecond), "sample", true)})
	got := m.pass(t, Options{})
	if got.Status != "held" || got.Result == nil || got.Result.Watched != 0 || m.theCase(t).PendingGuardHits != 1 {
		t.Fatalf("recurrence before first effect: %+v, pending hits %d", got, m.theCase(t).PendingGuardHits)
	}
	if got = m.pass(t, Options{}); got.Status != "held" || m.theCase(t).PendingGuardHits != 1 {
		t.Fatalf("retry lost the recurrence: %+v", got)
	}
}

func TestGuardTimelineDropsACorrectedSignalFromAHeldRollback(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("watch_started_%t", during), func(t *testing.T) {
			m := guarded(t, time.Hour, toolSignal.Source, nil)
			if during {
				m.pass(t, Options{})
			} else {
				run(t, m.repo, "git", "checkout", "-q", "HEAD~1")
			}
			hits := func() int {
				c := m.theCase(t)
				if c.Status == store.CaseDeployed {
					return c.PendingGuardHits
				}
				return c.Measurement.After
			}
			writeSignal := func(failed bool) {
				put(t, m.st, []store.Event{toolResult("same-result", m.deployed.Add(time.Second), "sample", failed)})
			}
			writeSignal(true)
			if got := m.pass(t, Options{}); got.Status != "held" || hits() != 1 {
				t.Fatalf("original signal: %+v, stored %d", got, hits())
			}
			writeSignal(false)
			if got := m.pass(t, Options{Dry: true}); got.Status != "waiting" || hits() != 1 {
				t.Fatalf("dry recount: %+v, stored %d", got, hits())
			}
			if got := m.pass(t, Options{}); got.Status != "waiting" || hits() != 0 {
				t.Fatalf("recount after correction: %+v, stored %d", got, hits())
			}
			if p, ok, err := m.r.Ship.Load(m.c.ID); err != nil || !ok || p.Held {
				t.Fatalf("package after correction: held %t, found %t, error %v", p.Held, ok, err)
			}
			writeSignal(true)
			if got := m.pass(t, Options{}); got.Status != "held" || hits() != 1 || len(m.notes(t)) != 1 {
				t.Fatalf("signal matches again: %+v, stored %d, notes %d", got, hits(), len(m.notes(t)))
			}
		})
	}
}

func TestGuardTimelineRewritesCannotCrossItsCut(t *testing.T) {
	for _, after := range []bool{false, true} {
		m := guarded(t, time.Hour, toolSignal.Source, nil)
		when, rewritten := m.deployed.Add(-time.Millisecond), m.clock.Add(time.Millisecond)
		if after {
			when, rewritten = rewritten, when
		}
		e := toolResult("rewritten", when, "sample", true)
		fileEvidence(t, m, e)
		e.TS = rewritten
		put(t, m.st, []store.Event{e})
		got := m.pass(t, Options{})
		if recurred := got.Status == "held" && strings.Contains(got.Why, "regressed"); recurred != after {
			t.Fatalf("filed %s, rewritten %s, recurrence %t, got %+v", when, rewritten, after, got)
		}
	}
}

func TestGuardTimelineLostPackageRemembersTheBase(t *testing.T) {
	m := guarded(t, 2*time.Hour, toolSignal.Source, nil)
	closeGuarded(t, m)
	e := toolResult("before-effect", m.deployed.Add(time.Millisecond), "sample", true)
	e.Summary = "different failure from the case detector"
	fileEvidence(t, m, e)
	got, acted := m.r.guardLost(context.Background(), m.theCase(t), Package{}, false, true)
	if !acted || got.Status != "back" {
		t.Fatalf("only case evidence remains: %+v", got)
	}
}

func TestGuardTimelineLateMergedHistoryCannotSuppressRecurrence(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprint("closed=", closed), func(t *testing.T) {
			m := guardedBy(t, toolSignal, time.Hour, toolSignal.Source, func(st *store.Store, planAt, useUntil time.Time) store.Case {
				return oneIncidentOf(t, st, planAt, useUntil, [3]string{"Bash", serverA, serverB}, func(int) string { return "Bash" })
			})
			if closed {
				closeGuarded(t, m)
			}
			history := toolResult("merged-history", m.deployed.Add(-time.Millisecond), "other", true)
			history.Tool, history.Cwd = "Edit", "/work/other"
			put(t, m.st, []store.Event{history})
			dup, _, err := m.st.ObserveCase(t.Context(), store.Finding{Family: m.c.Family, Signature: "synthetic-other",
				Title: "duplicate report", Evidence: []store.Evidence{{Ref: "ev:" + history.ID()}}}, "detector")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.st.CloseCase(t.Context(), dup.ID, store.Duplicate, m.c.ID, "same failure", "review"); err != nil {
				t.Fatal(err)
			}
			m.clock = m.clock.Add(time.Hour)
			reports, err := m.passes(t, Options{})
			if err != nil || !slices.ContainsFunc(reports, func(v Measured) bool {
				return v.Case == m.c.ID && v.Status == "held" && strings.Contains(v.Why, "history requires measurement by hand")
			}) {
				t.Fatalf("late history escaped admission: %+v, %v", reports, err)
			}
			if closed && (m.theCase(t).Reason != store.Guarded || !strings.Contains(m.theCase(t).Measurement.Effect, "by hand")) {
				t.Fatalf("closed receipt kept a disqualified history: %+v", m.theCase(t).Measurement)
			}
			put(t, m.st, []store.Event{toolResult("recurrence", m.deployed.Add(time.Millisecond), "after", true)})
			m.clock = m.clock.Add(time.Hour)
			reports, err = m.passes(t, Options{})
			if err != nil || !slices.ContainsFunc(reports, func(v Measured) bool {
				return v.Case == m.c.ID && (closed && v.Status == "back" || !closed && v.Status == "held" && strings.Contains(v.Why, "regressed"))
			}) {
				t.Fatalf("late history hid recurrence: %+v, %v", reports, err)
			}
		})
	}
}

func TestGuardTimelineAdmissionKeepsAdmittedServer(t *testing.T) {
	sig := toolSignal
	sig.Tool = serverA
	m := guardedBy(t, sig, time.Hour, toolSignal.Source, func(st *store.Store, planAt, useUntil time.Time) store.Case {
		return oneIncident(t, st, planAt, useUntil, func(int) string { return serverA })
	})
	before, _, _ := m.r.Ship.Load(m.c.ID)
	if before.Plan.Guard.Unit != "tool" {
		t.Fatalf("expected an own-tool exemption, got %+v", before.Plan.Guard)
	}
	history := toolResult("late-other-tool", m.deployed.Add(-time.Millisecond), "check", true)
	history.Tool = "Edit"
	fileEvidence(t, m, history)
	got := m.pass(t, Options{})
	after, _, _ := m.r.Ship.Load(m.c.ID)
	if got.Status != "measuring" || after.Plan.Guard.Unit != "server" {
		t.Fatalf("qualifying server was refused: %+v, %+v", got, after.Plan.Guard)
	}
}

func TestGuardTimelineRestoredCursorAtSameEventSequence(t *testing.T) {
	m := guarded(t, time.Hour, toolSignal.Source, nil)
	closeGuarded(t, m)
	old, _, _ := m.r.Ship.Load(m.c.ID)
	put(t, m.st, []store.Event{toolResult("restored-write", m.deployed.Add(time.Millisecond), "pass", true)})
	seq, err := m.st.Seq(t.Context())
	if err != nil || seq <= old.GuardSeq {
		t.Fatalf("write sequence %d, former %d: %v", seq, old.GuardSeq, err)
	}
	old.GuardSeq = seq // the package survived a restore that subsequently wrote another row at this number
	if err := m.r.Ship.save(&old); err != nil {
		t.Fatal(err)
	}
	if reports, err := m.passes(t, Options{}); err != nil || !slices.ContainsFunc(reports, func(v Measured) bool { return v.Status == "back" }) {
		t.Fatalf("database's scan position was lost: %+v, %v", reports, err)
	}
}

func TestGuardTimelineLateHistoricalSignalRevisesClosedFigures(t *testing.T) {
	type figures struct {
		incidents, exposure, watched int
		probability                  float64
	}
	run := func(late bool) figures {
		m := guarded(t, time.Hour, toolSignal.Source, nil)
		e := toolResult("joining-bursts", m.planAt.Add(-23*aDay), "joined", true)
		if !late {
			put(t, m.st, []store.Event{e})
		}
		closed := closeGuarded(t, m)
		if late {
			put(t, m.st, []store.Event{e})
			if _, err := m.passes(t, Options{}); err != nil {
				t.Fatal(err)
			}
		}
		c := m.theCase(t)
		result := c.Measurement
		p, _, err := m.r.Ship.Load(c.ID)
		if err != nil || c.Reason != store.Guarded || p.Result == nil || p.Plan.Guard.Incidents != result.Before ||
			p.Plan.Guard.Exposure != result.Exposure || p.Result.Watched != result.Watched || p.Result.Recur != result.Recur {
			t.Fatalf("closed case and package differ: %+v, %+v, %v", result, p.Result, err)
		}
		if late {
			e.TS = m.planAt.Add(-100 * aDay)
			put(t, m.st, []store.Event{e})
			if _, err := m.passes(t, Options{}); err != nil {
				t.Fatal(err)
			}
			got := m.theCase(t).Measurement
			if got.Before != closed.Result.Before.Hits || got.Exposure != closed.Result.Exposure || got.Recur != closed.Result.Recur {
				t.Fatalf("moving a hit out of the history kept its old contribution: %+v, expected %+v", got, closed.Result)
			}
		}
		return figures{result.Before, result.Exposure, result.Watched, result.Recur}
	}
	before, after := run(false), run(true)
	if before != after || before.incidents != 3 || before.exposure != 685 {
		t.Fatalf("same historical signal filed before close %+v and after close %+v", before, after)
	}
}

func TestGuardTimelineRecountsFiledHistoryAfterADuplicateMerges(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("merged-after-close=%t", late), func(t *testing.T) {
			m := guarded(t, time.Hour, toolSignal.Source, nil)
			event := toolResult("duplicate-burst", m.planAt.Add(-23*aDay), "joined", true)
			put(t, m.st, []store.Event{event})
			dup := testingCaseOf(t, m.st, "filed-by-duplicate", []store.Event{event})
			event.TS = m.planAt.Add(-100 * aDay)
			put(t, m.st, []store.Event{event})
			merge := func() {
				if _, err := m.st.CloseCase(t.Context(), dup.ID, store.Duplicate, m.c.ID, "same problem", "review"); err != nil {
					t.Fatal(err)
				}
			}
			if !late {
				merge()
			}
			closeGuarded(t, m)
			if late {
				merge()
			}
			check := func(wantHits, wantExposure int) {
				if _, err := m.passes(t, Options{}); err != nil {
					t.Fatal(err)
				}
				c := m.theCase(t)
				if c.Reason != store.Guarded || c.Measurement.Before != wantHits || c.Measurement.Exposure != wantExposure {
					t.Fatalf("closed history %+v, want %d incidents in %d units", c.Measurement, wantHits, wantExposure)
				}
			}
			check(3, 685) // the filed event joins two bursts, wherever its stored date moved
			event.Summary = "a different failure"
			put(t, m.st, []store.Event{event})
			check(4, 684) // its signal membership changed with its stored date still outside the interval
		})
	}
}

func TestGuardTimelineContentLandingCapsFutureCommitClock(t *testing.T) {
	ctx := t.Context()
	s, c, f, p := proposedHand(t)
	observed := time.Now().Truncate(time.Second)
	future := observed.Add(8 * aDay)
	s.Now = func() time.Time { return observed }
	t.Setenv("GIT_AUTHOR_DATE", future.Format(time.RFC3339))
	t.Setenv("GIT_COMMITTER_DATE", future.Format(time.RFC3339))
	pushOther(t, f, "main", map[string]string{
		"internal/capacity/names.go":      "package capacity\n\n// Named is the count.\nfunc Named() int { return 42 }\n",
		"internal/capacity/names_test.go": "package capacity\n\nimport \"testing\"\n\nfunc TestNamed(t *testing.T) {\n\tif Named() != 42 {\n\t\tt.Fatal(Named())\n\t}\n}\n",
	})
	s.GH = script(t, t.TempDir(), "gh", `echo '{"state":"CLOSED"}'`)
	got, err := s.reconcileHand(ctx, c.ID)
	active, readErr := s.Store.CaseByID(ctx, c.ID)
	if err != nil || readErr != nil || got.State != Landed || !got.ReachedAt.Equal(observed) ||
		!got.LandedAt.Equal(observed) || !active.Deployed.Equal(observed) {
		t.Fatalf("commit date %s, presence %s, cut %s, landing %s, deployed %s: %v/%v (%s)", future, observed,
			got.ReachedAt, got.LandedAt, active.Deployed, err, readErr, p.PR)
	}
	got.CheckoutAt = observed.Add(-time.Hour)
	start := guardEffectTime(active, &got, observed.Add(time.Hour))
	if start.Before(observed) || start.After(observed.Add(time.Hour)) {
		t.Fatalf("watch starts %s, outside the observed bounds", start)
	}
}
