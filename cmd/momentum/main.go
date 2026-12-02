// momentum keeps improving an agent system. It ingests the signal stores that already exist into one local event
// store, keeps the live sessions moving, keeps the disks from filling, and keeps the cases its improvement loop works.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/agent-sh/momentum/internal/config"
	"github.com/agent-sh/momentum/internal/evidenceview"
	"github.com/agent-sh/momentum/internal/ro"

	"github.com/agent-sh/momentum/internal/paths"
	"github.com/agent-sh/momentum/internal/request"
	"github.com/agent-sh/momentum/internal/source"
	"github.com/agent-sh/momentum/internal/store"
)

var version = "0.0.0-dev"

const usage = `usage:
  momentum evidence ingest              read what is new in every configured source into the store
  momentum evidence events [--since WHEN] [--until WHEN] [--kind K,K] [--source S] [--harness H] [--session ID]
                           [--limit N] [--json]
                                        events, newest first; one session's (an id or its start) oldest first;
                                        H is claude, codex, pi, opencode or hermes
  momentum evidence status [--since DUR]   events per source and kind, and unparsed records
  momentum evidence show ID [ID...] [--bytes N]  up to ten events and their records, scrubbed whole before clipping
  momentum evidence unit NAME [--lines N] [--bytes N]  a user service's state and the end of its log, scrubbed
  momentum evidence rebuild SOURCE [--force]
                                        drop what SOURCE contributed; the next ingest reads it from the start
                                        (not sessions; transcripts keep their events without --force, and every
                                        transcript still there is read again; with it, it says how many have no
                                        source left; not while a case's change is deployed or measured; incidents
                                        only with --force: their sightings are history their files do not keep)
  momentum sessions [--json] [--all]    the live agent sessions and their phases, read without a model;
                                        each phase change is kept as an event of source sessions
  momentum report [--json]              what needs the owner, what was decided and shipped in the last 12 hours,
                                        what runs now and what momentum could not fix; changes nothing.
                                        --json prints the one object the owner's views read
  momentum note add --kind needs|decided|shipped|problem --title T [--detail D] [--effect E]
                    [--link LABEL=URL]... [--id ID] [--source S] [--importance high|normal|low]
                                        a note for the report; prints its id, and an id stored already is replaced
  momentum note done ID [--event EVENT] withdraw an informational note, or relay the owner's typed
                                        momentum note done ID from interactive prompt history
  momentum note list [--json]           every note, newest first, and whether the report shows it
  momentum request list [--since WHEN] [--json]
                                        the owner's requests across their sessions, newest first, with their
                                        state from what was observed; changes nothing
  momentum request handoff ID           the text to paste into another session to continue a request; ID is a
                                        request's id, or a session's id or its start; changes nothing
  momentum request ID                   the same, for a request's id: a handoff's id line runs as printed
  momentum supervise [--dry] [--json]   scan the sessions, then continue the ones that stopped where a rule says
                                        it may: every decision is an event of source supervise
  momentum supervise replay [--since WHEN] [--until WHEN] [--labels FILE] [--anchor] [--points FILE]
                                        run the rules over the store's history and measure them against the
                                        owner's own steps
  momentum capacity [--dry-run] [--now] [--rule R,R] [--json] [--all]
                                        keep the disks from filling: sample which paths processes use, record
                                        each disk's use, and run the rules that are due (models, targets,
                                        worktrees, scratch, uv, docker); a rule not live lists what it would
                                        delete or offload.
                                        --dry-run deletes and records nothing and runs every rule
  momentum case detect [--since WHEN] [--family F,F] [--dry] [--json]
                                        run the detectors (failures, owner-burden, sessions) over the store and
                                        file what recurs: a case per signature; then, on a week's window or more,
                                        the cases of the families it read that are unseen for 30 days close
  momentum case list [--family F] [--status S,S] [--all] [--json]
                                        the cases, the most recently changed first; closed ones with --all
  momentum case show ID [--evidence N] [--log N] [--json]
                                        one case: its investigation, cost, signatures, newest evidence and its
                                        log's last lines
  momentum case open --family F --signature S --title T [--evidence REF]...
                                        open a case, or give the case that holds S the evidence
  momentum case set ID [--status open|investigating|testing] [--title T] [--mechanism M] [--alternative A]...
                       [--next-test T] [--benefit B]
                                        record the investigation; testing needs a mechanism and a fix (--next-test)
  momentum case evidence ID [--at WHEN] [--kind K] [--summary S] REF...
                                        more evidence: ev:EVENT, note:ID, git:OWNER/REPO@SHA, file:PATH[@OFFSET],
                                        an address; an event or a note takes its own time, kind and summary
  momentum case signature ID SIG        another signature (the root cause's: root:KEY); one another open case
                                        holds merges this case into that one (a closed one comes back first)
  momentum case fixed ID --fix REF [--at WHEN]
                                        a fix made by hand: the measure step closes the case as improved
                                        only once its rate in the week after measurably fell
  momentum case close ID --reason R [--into ID] [--fix REF] --why W
                                        R is not-worth-it, insufficient-evidence, already-solved or duplicate;
                                        a component-health case closes as already-solved with --fix, what fixed
                                        it (git:OWNER/REPO@SHA), and the cases its stop held resume
  momentum case reopen ID --evidence REF... [--at WHEN] --why W
                                        a closed case comes back only on evidence it does not hold
  momentum loop [--dry] [--family F,F] [--case ID] [--json]
                                        investigate, build and review each family's case; the host checks and proposes
                                        changes, lands them when live, and publishes unverified lessons
  momentum measure [--dry] [--family F,F] [--case ID] [--json]
                                        the measure step: a deployed change, once in effect, measured over its
                                        whole-week window after against the three windows before the gate, once
                                        their sources have read them, by its signal's share of the
                                        active hours; improved closes its case and keeps the change, no measured effect
                                        rolls it back while the loop is live (else it holds the rollback, with a
                                        note); three consecutive read windows at its old share with five hits among them bring it back;
                                        a guard watches a change too new or too rare to measure for a recurrence for 30
                                        days, closes it as guarded with P, the probability it would have recurred had it
                                        kept happening (a problem that stopped by itself shows the same), and brings it
                                        back at a recurrence
  momentum loop runs [--since WHEN] [--case ID] [--json]
                                        the loop's runs, and what the live ones spent in the last day and week
  momentum loop eval [--golden FILE] [--task ID,...] [--trials K] [--arms loop,native]
                     [--budget USD] [--parallel N] [--held-out ID,...] [--split all|development|held-out] [--json]
                                        the golden evaluation: the loop's investigation against the harness's
                                        native agent on the same past problems, graded by a clean-context judge
  momentum loop lesson --case ID --text TEXT
                                        publish an unverified lesson to tacit
  momentum ship prepare|check|propose|status|land|rollback|withdraw --case ID [OPTIONS]
                                        the owner controls a host change package
  momentum weekly [--dry] [--week YYYY-Www] [--json]
                                        the week's observation of tacit and momentum from their own records: the
                                        numbers, each system's verdict by the scorecard's fixed rule, a model pass
                                        that ranks changes to tacit (each a case of family tacit), the report in
                                        weekly/YYYY-Www.md and its note; two failing scored weeks in a row shut a
                                        system down. A week runs Sunday to Sunday; --dry asks no model and writes no
                                        row, file or note
  momentum weekly show [YYYY-Www]       print a week's report, the newest by default
  momentum weekly install [--dir DIR]   write the weekly unit and its timer (Sunday 08:00, Persistent); enables
                                        nothing
  momentum scorecard [--json]           where tacit and momentum stand: on or off, their scored weeks, how many
                                        failed in a row and how many more shut the system down
  momentum version
Sources are configured in $MOMENTUM_CONFIG/sources.json (default ~/.config/momentum/sources.json), and the
capacity rules in its capacity section.
The store is $MOMENTUM_HOME/momentum.db (default ~/.local/share/momentum).
DUR is a Go duration or a number of days, e.g. 36h or 7d; WHEN is a DUR ago, a local time (2026-01-02T15:04,
"2026-01-02 15:04", seconds optional, or a date) or a time with its offset (2026-01-02T15:04:05+03:00,
"2026-01-02 15:04:05 +0300").
Exit: 0 done, 2 usage or configuration error,
3 error (for ingest and sessions: at least one source failed, for capacity at least one rule; the others still
ran; a report whose scan of a harness failed or was not done within 3 s still prints, exits 0 and names it on
stderr).`

type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

func main() {
	// A signal ends the command's context: a loop pass stops its runs' units (their sandboxes die with it) instead of
	// leaving them running for the rest of their time.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// the first signal asks the pass to stop; a second takes its default action
	go func() { <-ctx.Done(); stop() }()
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	executable, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, ro.Refusal)
		return 2
	}
	if filepath.Base(executable) == "momentum-ro" {
		return ro.Run(ctx, args, stdout, stderr)
	}
	return runCommand(ctx, args, stdout, stderr)
}

func runCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "evidence":
		err = evidence(ctx, args[1:], stdout, stderr)
	case "sessions":
		err = sessionsCmd(ctx, args[1:], stdout, stderr)
	case "report":
		err = reportCmd(ctx, args[1:], stdout, stderr)
	case "note":
		err = noteCmd(ctx, args[1:], stdout, stderr)
	case "request":
		err = requestCmd(ctx, args[1:], stdout, stderr)
	case "supervise":
		err = superviseCmd(ctx, args[1:], stdout, stderr)
	case "capacity":
		err = capacityCmd(ctx, args[1:], stdout, stderr)
	case "case":
		err = caseCmd(ctx, args[1:], stdout, stderr)
	case "measure":
		err = measureCmd(ctx, args[1:], stdout, stderr)
	case "ship":
		err = shipCmd(ctx, args[1:], stdout, stderr)
	case "loop":
		err = loopCmd(ctx, args[1:], stdout, stderr)
	case "weekly":
		err = weeklyCmd(ctx, args[1:], stdout, stderr)
	case "scorecard":
		err = scorecardCmd(ctx, args[1:], stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, "momentum", version)
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, usage)
	default:
		err = usageError{fmt.Sprintf("unknown command %q", args[0])}
	}
	var ue usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ue), errors.Is(err, config.ErrNoSources):
		fmt.Fprintln(stderr, "momentum:", err)
		return 2
	default:
		fmt.Fprintln(stderr, "[ERROR] momentum:", err)
		return 3
	}
}

func evidence(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usageError{"evidence needs ingest, events, status or rebuild"}
	}
	switch args[0] {
	case "ingest":
		return ingest(ctx, stdout, stderr)
	case "events":
		return events(ctx, args[1:], stdout, stderr)
	case "status":
		return status(ctx, args[1:], stdout, stderr)
	case "rebuild":
		return rebuild(ctx, args[1:], stdout, stderr)
	case "show":
		return evidenceShow(ctx, args[1:], stdout, stderr)
	case "unit":
		return evidenceUnit(ctx, args[1:], stdout, stderr)
	}
	return usageError{fmt.Sprintf("unknown evidence command %q", args[0])}
}

// configured builds the sources this machine has. An empty location is left out.
func configured() ([]source.Source, error) {
	c, err := config.Load()
	if err != nil {
		return nil, err
	}
	var out []source.Source
	if c.Mistakes.Path != "" {
		out = append(out, source.Mistakes{Path: c.Mistakes.Path})
	}
	if c.Radar.Path != "" {
		out = append(out, source.Radar{Path: c.Radar.Path, TestDevice: c.Radar.TestDevice})
	}
	if c.Incidents.Dir != "" {
		out = append(out, source.Incidents{Dir: c.Incidents.Dir})
	}
	if len(c.Transcripts.Homes) > 0 || len(c.Transcripts.Sources) > 0 {
		out = append(out, source.Transcripts{Homes: c.Transcripts.Homes, Workers: c.Transcripts.Workers, Sources: c.Transcripts.Sources,
			GitFlag: request.GitFlag})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %s lists none", config.ErrNoSources, config.SourcesPath())
	}
	return out, nil
}

func ingest(ctx context.Context, stdout, stderr io.Writer) error {
	sources, err := configured()
	if err != nil {
		return err
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	unlock, err := st.LockIngest()
	if err != nil {
		return err
	}
	defer unlock()
	failed := 0
	for _, o := range source.RunAll(ctx, st, sources) {
		if o.Err != nil {
			failed++
			fmt.Fprintf(stderr, "[ERROR] %s: %v\n", o.Name, o.Err)
		}
		// What a failing source stored, and what failed, by name.
		fmt.Fprintf(stdout, "%s: %d new, %d read, %d unparsed\n", o.Name, o.New, o.Read, o.Skipped)
		for _, n := range o.Notes {
			fmt.Fprintf(stdout, "  %s\n", n)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d sources failed", failed, len(sources))
	}
	return nil
}

func events(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	opts, err := evidenceview.ParseEvents(args, stderr)
	if err != nil {
		return usageError{err.Error()}
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	evs, err := st.Events(ctx, opts.Query)
	if err != nil {
		return err
	}
	if len(evs) > opts.Limit {
		evs = evs[:opts.Limit]
		defer fmt.Fprintf(stderr, "momentum: more events than --limit %d; raise it, or narrow with --since and --until\n", opts.Limit)
	}
	return evidenceview.Events(stdout, evs, opts.JSON)
}

func status(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	since := fs.String("since", "7d", "how far back")
	if err := fs.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	d, err := parseSince(*since)
	if err != nil {
		return usageError{err.Error()}
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	counts, err := st.Counts(ctx, time.Now().Add(-d))
	if err != nil {
		return err
	}
	skipped := map[string]int{}
	for s := range counts {
		n, err := st.Skipped(ctx, s)
		if err != nil {
			return err
		}
		skipped[s] = n
	}
	return evidenceview.Status(stdout, counts, skipped)
}

// rebuild drops what a source contributed. The transcripts' events can be all that is left of transcripts their
// harness deleted, and the incidents' sightings are all there is of what each incident did over time, so they go
// only with --force, which counts first how many transcript events have no source left; without it the transcripts'
// events stay, and the next ingest reads every transcript still there again, which fills what this build records of
// them. Neither runs while a case's change is deployed or measured (store.ErrMeasuring). The flag may come before or
// after the source's name.
func rebuild(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rebuild", flag.ContinueOnError)
	fs.SetOutput(stderr)
	force := fs.Bool("force", false, "drop kept events too (the transcripts', the incidents' sightings), which cannot be read again")
	var flags, names []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
		} else {
			names = append(names, a)
		}
	}
	if err := fs.Parse(flags); err != nil {
		return usageError{err.Error()}
	}
	if len(names) != 1 {
		return usageError{"rebuild needs one source name"}
	}
	name := names[0]
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	unlock, err := st.LockIngest()
	if err != nil {
		return err
	}
	defer unlock()
	gone := 0
	if name == store.Transcripts && *force {
		// The homes the ingest reads, where a transcript moved since is found again by its name.
		var homes []string
		var transcriptSources []source.TranscriptSource
		switch c, err := config.Load(); {
		case err == nil:
			homes = c.Transcripts.Homes
			transcriptSources = c.Transcripts.Sources
		case !errors.Is(err, config.ErrNoSources):
			return err
		}
		if gone, err = (source.Transcripts{Homes: homes, Sources: transcriptSources}).Gone(ctx, st); err != nil {
			return err
		}
	}
	n, err := st.Rebuild(ctx, name, *force)
	switch {
	case errors.Is(err, store.ErrObserved), errors.Is(err, store.ErrMeasuring):
		return usageError{err.Error()}
	case errors.Is(err, store.ErrKept):
		return usageError{err.Error() + "; --force drops them all the same"}
	case err != nil:
		return err
	}
	switch name {
	case store.Incidents:
		fmt.Fprintf(stdout, "%s: dropped %d events; their sightings are gone for good, and the next ingest reads the files from the start\n", name, n)
		return nil
	case store.Transcripts:
		if !*force {
			fmt.Fprintf(stdout, "%s: kept every event; the next ingest reads every transcript still there again from its start and "+
				"stores its events as this build reads them, and those of a transcript gone stay as they are\n", name)
			return nil
		}
	default:
		fmt.Fprintf(stdout, "%s: dropped %d events; the next ingest reads it from the start\n", name, n)
		return nil
	}
	msg := fmt.Sprintf("%s: dropped %d events; %d of them have no source left and are gone for good", name, n, gone)
	if gone < n {
		msg += "; the next ingest reads the rest from the start"
	}
	fmt.Fprintln(stdout, msg)
	return nil
}

// parseWhen is a time: a duration ago (parseSince), a local time ("2006-01-02T15:04" or "2006-01-02 15:04",
// seconds optional; a date), or one with its offset (RFC 3339, or git's iso date: "2006-01-02 15:04:05 -0700").
func parseWhen(s string) (time.Time, error) { return evidenceview.ParseWhen(s) }

// strayArgs is the refusal of a command that takes no arguments: most often a time with a space, unquoted, which
// the shell split.
func strayArgs(cmd, arg string) string {
	return fmt.Sprintf("%s takes no arguments, got %q (a time with a space goes in quotes)", cmd, arg)
}

// parseSince accepts a Go duration or a whole number of days ("7d").
func parseSince(s string) (time.Duration, error) { return evidenceview.ParseSince(s) }
