package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/agent-sh/momentum/internal/config"
	"github.com/agent-sh/momentum/internal/detect"

	"github.com/agent-sh/momentum/internal/evidenceview"
	"github.com/agent-sh/momentum/internal/loop"
	"github.com/agent-sh/momentum/internal/measure"
	"github.com/agent-sh/momentum/internal/paths"
	"github.com/agent-sh/momentum/internal/plain"
	"github.com/agent-sh/momentum/internal/store"
	"github.com/agent-sh/momentum/sessions"
	"github.com/agent-sh/momentum/sessions/hermes"
)

// caseCmd keeps the cases: one answer in progress each, to one of the standing questions. A detector or an agent
// opens one by its signature; the investigation records its mechanism, alternatives, next test and benefit; the
// ship and measure tools move it through deployed and measuring; it closes with a reason.
func caseCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usageError{"case needs detect, list, show, open, set, evidence, signature, fixed, close or reopen"}
	}
	switch args[0] {
	case "detect":
		return caseDetect(ctx, args[1:], stdout, stderr)
	case "list":
		return caseList(ctx, args[1:], stdout, stderr)
	case "show":
		return caseShow(ctx, args[1:], stdout, stderr)
	case "open":
		return caseOpen(ctx, args[1:], stdout, stderr)
	case "set":
		return caseSet(ctx, args[1:], stdout, stderr)
	case "evidence":
		return caseEvidence(ctx, args[1:], stdout, stderr)
	case "signature":
		return caseSignature(ctx, args[1:], stdout, stderr)
	case "fixed":
		return caseFixed(ctx, args[1:], stdout, stderr)
	case "close":
		return caseClose(ctx, args[1:], stdout, stderr)
	case "reopen":
		return caseReopen(ctx, args[1:], stdout, stderr)
	}
	return usageError{fmt.Sprintf("unknown case command %q", args[0])}
}

// caseActor is who a change is logged as: $MOMENTUM_ACTOR (the loop sets its run), else the command line.
func caseActor() string {
	if a := plain.Line(os.Getenv("MOMENTUM_ACTOR")); a != "" {
		return a
	}
	return "cli"
}

// caseErr turns the store's refusals into usage errors, which exit 2 with the reason.
func caseErr(err error) error {
	if errors.Is(err, store.ErrBadCase) || errors.Is(err, store.ErrNoCase) {
		return usageError{err.Error()}
	}
	return err
}

// idThenFlags splits a command's leading case id from its flags: the flag package stops at the first argument that
// is not a flag.
func idThenFlags(name string, args []string) (string, []string, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", nil, usageError{name + " takes a case's id first"}
	}
	return args[0], args[1:], nil
}

// refs collects --evidence REF, once per flag.
type refs []string

func (r *refs) String() string { return strings.Join(*r, ",") }
func (r *refs) Set(v string) error {
	*r = append(*r, v)
	return nil
}

// listedCase is a case as list and show print it with --json.
type listedCase struct {
	ID             string   `json:"id"`
	Family         string   `json:"family"`
	Title          string   `json:"title"`
	Status         string   `json:"status"`
	Reason         string   `json:"reason,omitempty"`
	Into           string   `json:"into,omitempty"`
	Mechanism      string   `json:"mechanism,omitempty"`
	Alternatives   []string `json:"alternatives"`
	NextTest       string   `json:"next_test,omitempty"`
	Benefit        string   `json:"benefit,omitempty"`
	CostUSD        float64  `json:"cost_usd"`
	CostTokens     int64    `json:"cost_tokens"`
	CostSeconds    float64  `json:"cost_seconds"`
	Runs           int      `json:"runs"`
	Evidence       int      `json:"evidence"`
	ClosedEvidence int      `json:"closed_evidence,omitempty"`
	Opened         string   `json:"opened"`
	Updated        string   `json:"updated"`
	Seen           string   `json:"seen"`
	Closed         string   `json:"closed,omitempty"`
	Deployed       string   `json:"deployed,omitempty"`
	Back           string   `json:"back,omitempty"`
	Package        string   `json:"package,omitempty"`
	Held           string   `json:"held,omitempty"`          // why the configuration holds its build (store.HoldOf)
	Stage          string   `json:"stage,omitempty"`         // store.HandStage while it waits for a hand landing
	HandLanding    string   `json:"hand_landing,omitempty"`  // the pull request it waits on (store.HandOf)
	Configuration  string   `json:"configuration,omitempty"` // the file of the configuration proposal it waits on (store.ConfigOf)
	Measurement    *struct {
		WindowHours float64 `json:"window_hours"`
		Before      int     `json:"before"`
		After       int     `json:"after"`
		Effect      string  `json:"effect"`
		// Guarded marks a guard's watch, not a measured drop: before is its incidents, exposure the units they came in,
		// after its recurrences.
		Guarded  bool `json:"guarded,omitempty"`
		Exposure int  `json:"exposure,omitempty"`
		// Watched is a guarded close's exposure watched, 0 too; Unwatched says it watched nothing, and NoRate that it
		// gives no P (no incident after its history's first, or nothing watched).
		Watched   *int    `json:"watched,omitempty"`
		Recur     float64 `json:"recur,omitempty"`
		NoRate    bool    `json:"no_rate,omitempty"`
		Unwatched bool    `json:"unwatched,omitempty"`
		// Last marks the last measurement of an earlier change, which a case that came back keeps, not one of its own now.
		Last bool `json:"last,omitempty"`
	} `json:"measurement,omitempty"`
	Signatures []string `json:"signatures"`
}

func caseJSON(c store.Case) listedCase {
	l := listedCase{ID: c.ID, Family: c.Family, Title: c.Title, Status: string(c.Status), Reason: string(c.Reason), Into: c.Into,
		Mechanism: c.Mechanism, Alternatives: c.Alternatives, NextTest: c.NextTest, Benefit: c.Benefit, CostUSD: c.Cost.USD,
		CostTokens: c.Cost.Tokens, CostSeconds: c.Cost.Duration.Seconds(), Runs: c.Cost.Runs, Evidence: c.Evidence,
		ClosedEvidence: c.ClosedEvidence, Opened: rfc3339(c.Opened), Updated: rfc3339(c.Updated), Seen: rfc3339(c.Seen),
		Package: c.Package, Signatures: c.Signatures}
	if l.Alternatives == nil {
		l.Alternatives = []string{}
	}
	if l.Signatures == nil {
		l.Signatures = []string{}
	}
	if !c.Closed.IsZero() {
		l.Closed = rfc3339(c.Closed)
	}
	if !c.Deployed.IsZero() {
		l.Deployed = rfc3339(c.Deployed)
	}
	if !c.Back.IsZero() {
		l.Back = rfc3339(c.Back)
	}
	pendingGuard := c.Status == store.CaseDeployed && !c.GuardReached.IsZero() && c.Measurement.After > 0
	if m := c.Measurement; m.Window > 0 || m.Effect != "" || pendingGuard {
		l.Measurement = &struct {
			WindowHours float64 `json:"window_hours"`
			Before      int     `json:"before"`
			After       int     `json:"after"`
			Effect      string  `json:"effect"`
			Guarded     bool    `json:"guarded,omitempty"`
			Exposure    int     `json:"exposure,omitempty"`
			Watched     *int    `json:"watched,omitempty"`
			Recur       float64 `json:"recur,omitempty"`
			NoRate      bool    `json:"no_rate,omitempty"`
			Unwatched   bool    `json:"unwatched,omitempty"`
			Last        bool    `json:"last,omitempty"`
		}{WindowHours: m.Window.Hours(), Before: m.Before, After: m.After, Effect: m.Effect, Guarded: m.Guarded() || pendingGuard, Exposure: m.Exposure, Recur: m.Recur,
			Last: evidenceview.LastMeasurement(c)}
		if closed := c.Status == store.CaseClosed && c.Reason == store.Guarded; m.Guarded() {
			l.Measurement.NoRate = m.Before == 0 || m.Exposure == 0 || closed && (m.Watched == 0 || strings.HasPrefix(m.Effect, measure.GuardManual))
			if closed {
				watched := m.Watched
				l.Measurement.Watched, l.Measurement.Unwatched = &watched, m.Watched == 0
			}
		}
	}
	return l
}

// statusLine is a case's status for a terminal: closed ones with their reason.
func statusLine(c store.Case) string { return evidenceview.StatusLine(c) }

// caseHold is why the configuration, or a person (store.PersonHoldOf), holds a case in testing, from its log, or "",
// and what it waits on: the pull request of a hand landing, or the file of a configuration proposal
// (store.ConfigStage), or "".
func caseHold(ctx context.Context, st *store.Store, c store.Case) (hold, hand string, err error) {
	if c.Status != store.CaseTesting {
		return "", "", nil
	}
	log, err := st.CaseLog(ctx, c.ID)
	if err != nil {
		return "", "", err
	}
	hold = store.HoldOf(c, log)
	if h, ok := store.PersonHoldOf(c, log); ok {
		hold = h.Why()
	}
	if target := store.ConfigOf(c, log); target != "" {
		return hold, configWait + target, nil
	}
	return hold, store.HandOf(c, log), nil
}

// configWait marks what a case waits on as a configuration proposal's file, not a pull request.
const configWait = "config:"

// stage is the stage a case in testing shows while it waits on what, and what it waits on as shown.
func stage(waits string) (string, string) {
	if target, ok := strings.CutPrefix(waits, configWait); ok {
		return store.ConfigStage, target
	}
	return store.HandStage, waits
}

func listStatus(c store.Case, hold, hand string) string {
	switch {
	case hand != "":
		st, _ := stage(hand)
		return st
	case hold != "":
		return statusLine(c) + " (held)"
	}
	return statusLine(c)
}

func caseList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("case list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	family := fs.String("family", "", "one family: "+strings.Join(store.Families, ", "))
	status := fs.String("status", "", "comma-separated statuses (default: every one but closed)")
	all := fs.Bool("all", false, "closed cases too")
	asJSON := fs.Bool("json", false, "one JSON object per case")
	if err := fs.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return usageError{fmt.Sprintf("case list takes no arguments, got %q", fs.Arg(0))}
	}
	f := store.CaseFilter{Family: *family, All: *all}
	if f.Family != "" && !slices.Contains(store.Families, f.Family) {
		return usageError{fmt.Sprintf("--family %q is not one of %s", f.Family, strings.Join(store.Families, ", "))}
	}
	if *status != "" {
		for _, s := range strings.Split(*status, ",") {
			st := store.CaseStatus(strings.TrimSpace(s))
			if !slices.Contains(store.CaseStatuses, st) {
				return usageError{fmt.Sprintf("--status %q is not a case's status: open, investigating, testing, deployed, measuring, closed", st)}
			}
			f.Statuses = append(f.Statuses, st)
		}
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	cs, err := st.Cases(ctx, f)
	if err != nil {
		return err
	}
	if f.Limit > 0 && len(cs) > 200 {
		cs = cs[:200]
		defer fmt.Fprintln(stderr, "momentum: more cases; narrow with --family or --status")
	}
	enc := json.NewEncoder(stdout)
	holds, hands := make([]string, len(cs)), make([]string, len(cs))
	width := 14
	for i, c := range cs {
		if holds[i], hands[i], err = caseHold(ctx, st, c); err != nil {
			return err
		}
		width = max(width, len(listStatus(c, holds[i], hands[i])))
	}
	for i, c := range cs {
		if *asJSON {
			l := caseJSON(c)
			l.Held = holds[i]
			if hands[i] != "" {
				var waits string
				if l.Stage, waits = stage(hands[i]); l.Stage == store.HandStage {
					l.HandLanding = waits
				} else {
					l.Configuration = waits
				}
			}
			if err := enc.Encode(l); err != nil {
				return err
			}
			continue
		}
		title := c.Title
		if holds[i] != "" {
			title += "  [held: " + holds[i] + "]"
		}
		if hands[i] != "" {
			_, waits := stage(hands[i])
			title += "  [" + waits + "]"
		}
		fmt.Fprintf(stdout, "%-9s %-16s %-*s %4d ev  $%6.2f  %s  %s\n", c.ID, c.Family, width, listStatus(c, holds[i], hands[i]), c.Evidence, c.Cost.USD,
			c.Updated.Local().Format("01-02 15:04"), title)
	}
	return nil
}

// shownCase is a case as show --json prints it: the case, its newest evidence and its log.
type shownCase struct {
	listedCase
	Recent   []shownEvidence `json:"recent_evidence"`
	Log      []shownEntry    `json:"log"`       // its last --log lines
	LogLines int             `json:"log_lines"` // how many lines its log holds
}

type shownEvidence struct {
	Ref     string `json:"ref"`
	At      string `json:"at"`
	Kind    string `json:"kind,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type shownEntry struct {
	At     string `json:"at"`
	Actor  string `json:"actor"`
	Action string `json:"action"`
	Detail string `json:"detail,omitempty"`
}

func caseShow(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	id, rest, err := idThenFlags("case show", args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("case show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	n := fs.Int("evidence", 20, "how much of its newest evidence to print (0: all)")
	logN := fs.Int("log", 20, "how many of its log's last lines to print (0: all)")
	asJSON := fs.Bool("json", false, "one JSON object")
	if err := fs.Parse(rest); err != nil {
		return usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return usageError{fmt.Sprintf("case show takes one case's id, got %q too", fs.Arg(0))}
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	c, err := st.CaseByID(ctx, id)
	if err != nil {
		return caseErr(err)
	}
	evs, err := st.CaseEvidence(ctx, c.ID, *n)
	if err != nil {
		return err
	}
	log, err := st.CaseLogLimit(ctx, c.ID, *logN)
	if err != nil {
		return err
	}
	logged, err := st.CaseLogCount(ctx, c.ID)
	if err != nil {
		return err
	}
	if *logN > 0 && len(log) > *logN {
		log = log[len(log)-*logN:]
	}
	if *asJSON {
		out := shownCase{listedCase: caseJSON(c), Recent: []shownEvidence{}, Log: []shownEntry{}, LogLines: logged}
		var hand string
		if out.Held, hand, err = caseHold(ctx, st, c); err != nil {
			return err
		}
		if hand != "" {
			var waits string
			if out.Stage, waits = stage(hand); out.Stage == store.HandStage {
				out.HandLanding = waits
			} else {
				out.Configuration = waits
			}
		}
		for _, e := range evs {
			out.Recent = append(out.Recent, shownEvidence{Ref: e.Ref, At: rfc3339(e.At), Kind: e.Kind, Summary: e.Summary})
		}
		for _, e := range log {
			out.Log = append(out.Log, shownEntry{At: rfc3339(e.At), Actor: e.Actor, Action: e.Action, Detail: e.Detail})
		}
		return json.NewEncoder(stdout).Encode(out)
	}
	return evidenceview.Case(stdout, c, evs, log, logged)
}

// printCase prints what a change left: the case's id, status and title, and what happened.
func printCase(stdout io.Writer, c store.Case, what string) {
	fmt.Fprintf(stdout, "%s: %s [%s] %s\n", c.ID, what, statusLine(c), c.Title)
}

func caseOpen(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("case open", flag.ContinueOnError)
	fs.SetOutput(stderr)
	family := fs.String("family", "", "its family: "+strings.Join(store.Families, ", "))
	sig := fs.String("signature", "", "what it is known by; a case that holds it already takes the evidence instead")
	title := fs.String("title", "", fmt.Sprintf("one plain line, at most %d characters", store.TitleMax))
	var evs refs
	fs.Var(&evs, "evidence", "a reference (ev:EVENT, note:ID, git:OWNER/REPO@SHA, file:PATH, an address); repeat for more")
	if err := fs.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return usageError{fmt.Sprintf("case open takes no arguments, got %q", fs.Arg(0))}
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	f := store.Finding{Family: *family, Signature: *sig, Title: *title}
	for _, r := range evs {
		f.Evidence = append(f.Evidence, store.Evidence{Ref: r})
	}
	c, obs, err := st.ObserveCase(ctx, f, caseActor())
	if err != nil {
		return caseErr(err)
	}
	printCase(stdout, c, string(obs))
	return nil
}

func caseSet(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	id, rest, err := idThenFlags("case set", args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("case set", flag.ContinueOnError)
	fs.SetOutput(stderr)
	status := fs.String("status", "", "open, investigating or testing (testing needs a mechanism and a fix, --next-test)")
	var alts refs
	fs.Var(&alts, "alternative", "another mechanism that could explain the evidence; repeat for more (replaces the list)")
	texts := map[string]*string{}
	for name, usage := range map[string]string{"title": "its title", "mechanism": "the suspected mechanism",
		"next-test": "the fix the investigation found, in prose: a build makes it and writes its own test command", "benefit": "the expected benefit"} {
		texts[name] = fs.String(name, "", usage)
	}
	if err := fs.Parse(rest); err != nil {
		return usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return usageError{fmt.Sprintf("case set takes one case's id, got %q too", fs.Arg(0))}
	}
	u := store.CaseUpdate{Status: store.CaseStatus(*status)}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	pick := func(name string) *string {
		if set[name] {
			return texts[name]
		}
		return nil
	}
	u.Title, u.Mechanism, u.NextTest, u.Benefit = pick("title"), pick("mechanism"), pick("next-test"), pick("benefit")
	if set["alternative"] {
		u.Alternatives = alts
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	c, err := st.UpdateCase(ctx, id, u, caseActor())
	if err != nil {
		return caseErr(err)
	}
	printCase(stdout, c, "set")
	return nil
}

func caseEvidence(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	id, rest, err := idThenFlags("case evidence", args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("case evidence", flag.ContinueOnError)
	fs.SetOutput(stderr)
	at := fs.String("at", "", "when it happened (default: now); an event or a note always takes its own")
	kind := fs.String("kind", "", "what it is; an event or a note always takes its own")
	summary := fs.String("summary", "", "a short line about it; an event or a note always takes its own")
	if err := fs.Parse(rest); err != nil {
		return usageError{err.Error()}
	}
	if fs.NArg() == 0 {
		return usageError{"case evidence takes a case's id, its flags, then one or more references"}
	}
	var when time.Time
	if *at != "" {
		if when, err = parseWhen(*at); err != nil {
			return usageError{err.Error()}
		}
	}
	var evs []store.Evidence
	for _, r := range fs.Args() {
		evs = append(evs, store.Evidence{Ref: r, At: when, Kind: *kind, Summary: *summary})
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	c, obs, err := st.AddCaseEvidence(ctx, id, evs, caseActor())
	if err != nil {
		return caseErr(err)
	}
	printCase(stdout, c, string(obs))
	return nil
}

func caseSignature(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) != 2 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[1], "-") {
		return usageError{"case signature takes a case's id and a signature (the root cause's: root:KEY)"}
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	c, merged, err := st.AddCaseSignature(ctx, args[0], args[1], caseActor())
	if err != nil {
		return caseErr(err)
	}
	what := "signature added"
	if merged {
		what = fmt.Sprintf("%s went into this case, which holds the signature: work on here", args[0])
	}
	printCase(stdout, c, what)
	return nil
}

func caseClose(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	id, rest, err := idThenFlags("case close", args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("case close", flag.ContinueOnError)
	fs.SetOutput(stderr)
	reason := fs.String("reason", "", "not-worth-it, insufficient-evidence, already-solved or duplicate (improved and guarded are the measure tool's)")
	into := fs.String("into", "", "for a duplicate: the case with the same root cause")
	fix := fs.String("fix", "", "with already-solved: what fixed it. A component-health case names its commit (git:OWNER/REPO@SHA) or another reference, now or after its close, and the cases its stop held resume; any case names a configuration proposal applied by hand as config:~/PATH@SHA256")
	why := fs.String("why", "", "why, in a short line")
	if err := fs.Parse(rest); err != nil {
		return usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return usageError{fmt.Sprintf("case close takes one case's id, got %q too", fs.Arg(0))}
	}
	if strings.TrimSpace(*why) == "" {
		return usageError{"case close needs --why"}
	}
	if *fix != "" && (store.CloseReason(*reason) != store.Solved || *into != "") {
		return usageError{"--fix names what fixed a case closed as already-solved, with no --into"}
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	if store.CloseReason(*reason) == store.Solved {
		// a case whose configuration proposal is filed closes as already solved by its file, with the hash the file holds
		// now: the note's fix once the proposal was applied, another once the file changed and the change was made by hand
		c, err := st.CaseByID(ctx, id)
		if err != nil {
			return caseErr(err)
		}
		if filed, ok, err := loop.FiledConfigFix(loopDir(), c); err != nil {
			return err
		} else if ok {
			now, err := loop.ConfigFixNow(paths.Home(), filed)
			if err != nil {
				return usageError{fmt.Sprintf("case %s's configuration proposal is closed as already solved by its file with the hash it holds now, which cannot be read: %v", id, err)}
			}
			if *fix != now {
				return usageError{fmt.Sprintf("case %s's configuration proposal is closed as already solved by its file with the hash it holds now: --fix %s", id, loop.ShellQuote(now))}
			}
		}
	}
	if err := loop.ClosingCase(ctx, st, id); err != nil {
		return err
	}
	if *fix != "" {
		return closeFixed(ctx, st, id, *fix, *why, stdout, stderr)
	}
	c, err := st.CloseCase(ctx, id, store.CloseReason(*reason), *into, *why, caseActor())
	if err != nil {
		return caseErr(err)
	}
	settleClosed(ctx, st, id, stderr)
	what := "closed"
	if c.ID != id {
		what = id + " went into this case"
	}
	printCase(stdout, c, what)
	return nil
}

// settleClosed withdraws a closed or merged case's configuration proposal and resolves its note there and then. One
// that cannot be settled now is settled by the next pass: the close stands.
func settleClosed(ctx context.Context, st *store.Store, id string, stderr io.Writer) {
	if err := loop.SettleClosed(ctx, st, loopDir(), id, caseActor()); err != nil {
		fmt.Fprintf(stderr, "momentum: the case is closed; its configuration proposal is settled by the next pass: %v\n", err)
	}
}

// closeFixed closes a component-health case as already solved by what fixed it, and resumes the cases the stop rule
// holds on its signatures: the stop rule then counts only their runs after the close. One closed as already solved
// before a close named its fix stays closed and gets its fix named.
func closeFixed(ctx context.Context, st *store.Store, id, fix, why string, stdout, stderr io.Writer) error {
	c, err := st.CaseByID(ctx, id)
	if err != nil {
		return caseErr(err)
	}
	if c.Family != store.HealthFamily && strings.HasPrefix(fix, "config:") {
		// a case whose configuration proposal an agent applied by hand closes as already solved by that fix
		if c, err = st.CloseSolvedBy(ctx, id, fix, why, caseActor()); err != nil {
			return caseErr(err)
		}
		settleClosed(ctx, st, id, stderr)
		printCase(stdout, c, "closed")
		return nil
	}
	if err := st.Fixable(ctx, id); err != nil {
		return caseErr(err)
	}
	stopped, err := loop.StoppedOn(ctx, st, c)
	if err != nil {
		return err
	}
	c, resumed, named, err := st.CloseFixed(ctx, id, fix, stopped, why, caseActor())
	if err != nil {
		return caseErr(err)
	}
	what := "closed"
	if named {
		what = "its fix named"
	}
	printCase(stdout, c, what)
	for _, r := range resumed {
		fmt.Fprintf(stdout, "resumed %s: the stop rule counts only its runs from now\n", r)
	}
	if len(resumed) == 0 {
		fmt.Fprintln(stdout, "no case was held by its stop")
	}
	return nil
}

// caseFixed records a fix made by hand on a case that is open, investigating or testing: what it is (--fix, a
// reference) and when it went in (--at, default now). It closes nothing: the measure step measures the case's
// recurrence over the week before the fix and the week after, and closes the case as improved only when its rate
// measurably fell.
func caseFixed(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	id, rest, err := idThenFlags("case fixed", args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("case fixed", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fix := fs.String("fix", "", "what fixed it: git:OWNER/REPO@SHA, file:PATH, or an address")
	at := fs.String("at", "", "when the fix went in (default: now)")
	if err := fs.Parse(rest); err != nil {
		return usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return usageError{fmt.Sprintf("case fixed takes one case's id, got %q too", fs.Arg(0))}
	}
	if *fix == "" {
		return usageError{"case fixed needs --fix: the reference of what fixed it"}
	}
	when := time.Now()
	if *at != "" {
		if when, err = parseWhen(*at); err != nil {
			return usageError{err.Error()}
		}
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	recorded, err := st.RecordHandFix(ctx, id, *fix, when, store.HowNamed, caseActor())
	if err != nil {
		return caseErr(err)
	}
	if !recorded {
		fmt.Fprintf(stdout, "%s: %s is on record already\n", id, *fix)
		return nil
	}
	fmt.Fprintf(stdout, "%s: fixed by hand by %s at %s; the measure step measures it once the week after it has passed\n", id, *fix, when.Format(time.DateTime))
	return nil
}

func caseReopen(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	id, rest, err := idThenFlags("case reopen", args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("case reopen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var evs refs
	fs.Var(&evs, "evidence", "a reference the case does not hold; repeat for more")
	why := fs.String("why", "", "how the evidence changed, in a short line")
	at := fs.String("at", "", "when the evidence happened, for references that are not events or notes (default: now)")
	if err := fs.Parse(rest); err != nil {
		return usageError{err.Error()}
	}
	var when time.Time
	if *at != "" {
		var err error
		if when, err = parseWhen(*at); err != nil {
			return usageError{err.Error()}
		}
	}
	if fs.NArg() > 0 {
		return usageError{fmt.Sprintf("case reopen takes one case's id, got %q too", fs.Arg(0))}
	}
	if len(evs) == 0 || strings.TrimSpace(*why) == "" {
		return usageError{"case reopen needs --evidence and --why: a closed case comes back only on evidence it does not hold"}
	}
	var es []store.Evidence
	for _, r := range evs {
		es = append(es, store.Evidence{Ref: r, At: when})
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	c, err := st.ReopenCase(ctx, id, es, *why, caseActor())
	if err != nil {
		return caseErr(err)
	}
	printCase(stdout, c, "reopened")
	return nil
}

// listDetectors is detectors, or what a test puts in their place.
var listDetectors = detectors

// detectors are the families the loop runs, each with its detector, as the machine's configuration sets them. A
// configuration it cannot read is an error: without its prefixes, the wake loops' turns would count as his.
func detectors() ([]detect.Detector, error) {
	var programs detect.Programs
	switch c, err := config.Load(); {
	case err == nil:
		programs.Prefixes = c.Detect.ProgramPrefixes
	case !errors.Is(err, config.ErrNoSources):
		return nil, err
	}
	return []detect.Detector{
		detect.Failures{},
		detect.OwnerBurden{Programs: programs},
		detect.Sessions{Programs: programs, Platforms: func(ctx context.Context) (map[string]string, error) {
			return hermes.Platforms(ctx, sessions.EnvFromOS().HermesHome)
		}},
	}, nil
}

// filedJSON is one finding as case detect --json prints it.
type filedJSON struct {
	Family    string `json:"family"`
	Signature string `json:"signature"`
	Title     string `json:"title"`
	Evidence  int    `json:"evidence"`
	Newest    string `json:"newest"`
	Case      string `json:"case,omitempty"`
	Observed  string `json:"observed,omitempty"`
	Status    string `json:"status,omitempty"`
	Error     string `json:"error,omitempty"` // why the case store refused it
}

// caseDetect runs the detectors over the last days and files what they find: a new case for a signature no case
// holds, the evidence for the case that holds it. Then cases unseen past their retention close. --dry files nothing.
func caseDetect(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("case detect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	families := fs.String("family", "", "comma-separated families (default: every one with a detector)")
	window := fs.String("since", fmt.Sprintf("%dd", int(detect.DefaultWindow.Hours()/24)), "how far back the detectors read: a duration or a time")
	dry := fs.Bool("dry", false, "print what the detectors find and file nothing")
	asJSON := fs.Bool("json", false, "one JSON object per finding")
	if err := fs.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return usageError{fmt.Sprintf("case detect takes no arguments, got %q", fs.Arg(0))}
	}
	since, err := parseWhen(*window)
	if err != nil {
		return usageError{err.Error()}
	}
	var ds []detect.Detector
	want := map[string]bool{}
	for _, f := range strings.Split(*families, ",") {
		if f = strings.TrimSpace(f); f != "" {
			want[f] = true
		}
	}
	every, err := listDetectors()
	if err != nil {
		return err
	}
	all, unknown := len(want) == 0, maps.Clone(want)
	for _, d := range every {
		if all || want[d.Family()] {
			ds = append(ds, d)
			delete(unknown, d.Family())
		}
	}
	for f := range unknown {
		return usageError{fmt.Sprintf("no detector for family %q", f)}
	}
	// a dry run reads the store as it is: it migrates nothing, and a store not this build's is an error
	open := store.Open
	if *dry {
		open = store.OpenReadOnly
	}
	st, err := open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	outs, swept, sweepErr := detect.Run(ctx, st, ds, detect.Window{Since: since, Until: time.Now()}, caseActor(), *dry)
	failed, refused := 0, 0
	enc := json.NewEncoder(stdout)
	for _, o := range outs {
		if o.Err != nil {
			failed++
			fmt.Fprintf(stderr, "[ERROR] %s: %v\n", o.Family, o.Err)
		}
		refused += o.Refused()
		for _, f := range o.Filed {
			newest := ""
			if len(f.Finding.Evidence) > 0 {
				newest = rfc3339(f.Finding.Evidence[0].At)
			}
			if *asJSON {
				j := filedJSON{Family: o.Family, Signature: f.Finding.Signature, Title: f.Finding.Title, Evidence: len(f.Finding.Evidence),
					Newest: newest, Case: f.Case.ID, Observed: string(f.Observed)}
				if f.Case.ID != "" {
					j.Status = statusLine(f.Case)
				}
				if f.Err != nil {
					j.Error = f.Err.Error()
				}
				if err := enc.Encode(j); err != nil {
					return err
				}
				continue
			}
			what := "found"
			switch {
			case f.Err != nil:
				what = "refused (" + f.Err.Error() + ")"
			case f.Observed != "":
				what = fmt.Sprintf("%s %s [%s]", f.Case.ID, f.Observed, statusLine(f.Case))
			}
			fmt.Fprintf(stdout, "%-12s %4d ev  %s  %s\n  %s\n", o.Family, len(f.Finding.Evidence), what, f.Finding.Title, f.Finding.Signature)
		}
	}
	for _, c := range swept {
		if *asJSON {
			if err := enc.Encode(filedJSON{Family: c.Family, Title: c.Title, Case: c.ID, Observed: "swept", Status: statusLine(c)}); err != nil {
				return err
			}
			continue
		}
		fmt.Fprintf(stdout, "swept %s: unseen for %dd, closed as %s: %s\n", c.ID, int(store.CaseRetention.Hours()/24), c.Reason, c.Title)
	}
	var errs []error
	if sweepErr != nil {
		errs = append(errs, fmt.Errorf("the sweep: %w", sweepErr))
	}
	if failed > 0 {
		errs = append(errs, fmt.Errorf("%d of %d detectors failed", failed, len(ds)))
	}
	switch {
	case refused == 1:
		errs = append(errs, errors.New("the case store refused a finding"))
	case refused > 1:
		errs = append(errs, fmt.Errorf("the case store refused %d findings", refused))
	}
	return errors.Join(errs...)
}
