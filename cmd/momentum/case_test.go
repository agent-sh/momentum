package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/agent-sh/momentum/internal/detect"
	"github.com/agent-sh/momentum/internal/evidenceview"
	"github.com/agent-sh/momentum/internal/paths"
	"github.com/agent-sh/momentum/internal/store"
)

// The case commands open a case by its signature (the same signature again finds it), record the investigation,
// refuse what only the ship and measure tools may do, close with a reason, and merge two cases that name the same
// root cause. Every refusal exits 2 and says why.
func TestTheCaseCommands(t *testing.T) {
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	t.Setenv("MOMENTUM_ACTOR", "loop:test")
	code, out, errOut := momentum("case", "open", "--family", "failures", "--signature", "failures:Bash:exit", "--title", "Bash exits",
		"--evidence", "file:/a@1", "--evidence", "file:/a@2")
	m := regexp.MustCompile(`^(c[0-9a-f]{8}): opened \[open\] Bash exits\n$`).FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("open: exit %d %q %s", code, out, errOut)
	}
	id := m[1]
	if code, out, _ := momentum("case", "open", "--family", "failures", "--signature", "failures:Bash:exit", "--title", "x",
		"--evidence", "file:/a@3"); code != 0 || out != id+": updated [open] Bash exits\n" {
		t.Fatalf("open again: exit %d %q", code, out)
	}
	if code, _, errOut := momentum("case", "set", id, "--status", "testing", "--mechanism", "the PATH lacks go"); code != 2 ||
		!strings.Contains(errOut, "a fix (its next test)") {
		t.Fatalf("testing without a next test: exit %d %s", code, errOut)
	}
	if code, _, errOut := momentum("case", "set", id, "--status", "investigating", "--mechanism", "the PATH lacks go",
		"--alternative", "a stale shell", "--alternative", "a missing module", "--next-test", "run with PATH set", "--benefit", "no retries"); code != 0 {
		t.Fatalf("set: exit %d %s", code, errOut)
	}
	if code, _, errOut := momentum("case", "set", id, "--status", "deployed"); code != 2 || !strings.Contains(errOut, "ship tool") {
		t.Fatalf("deployed by hand: exit %d %s", code, errOut)
	}
	if code, _, errOut := momentum("case", "close", id, "--reason", "improved", "--why", "it is better"); code != 2 ||
		!strings.Contains(errOut, "measure tool") {
		t.Fatalf("improved by hand: exit %d %s", code, errOut)
	}
	code, out, errOut = momentum("case", "show", id, "--json")
	var shown struct {
		ID           string   `json:"id"`
		Status       string   `json:"status"`
		Mechanism    string   `json:"mechanism"`
		Alternatives []string `json:"alternatives"`
		Evidence     int      `json:"evidence"`
		Signatures   []string `json:"signatures"`
		Log          []struct {
			Actor  string `json:"actor"`
			Action string `json:"action"`
		} `json:"log"`
	}
	if code != 0 {
		t.Fatalf("show: exit %d %s", code, errOut)
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil {
		t.Fatal(err)
	}
	if shown.Status != "investigating" || shown.Mechanism != "the PATH lacks go" || len(shown.Alternatives) != 2 || shown.Evidence != 3 ||
		len(shown.Log) != 3 || shown.Log[0].Actor != "loop:test" || shown.Log[2].Action != "set" {
		t.Fatalf("show: %+v", shown)
	}

	_, out, _ = momentum("case", "open", "--family", "failures", "--signature", "failures:go:missing", "--title", "go is missing",
		"--evidence", "file:/b@1")
	other := strings.SplitN(out, ":", 2)[0]
	if code, out, _ := momentum("case", "signature", id, "root:path-without-go"); code != 0 || !strings.Contains(out, "signature added") {
		t.Fatalf("signature: exit %d %q", code, out)
	}
	if code, out, _ := momentum("case", "signature", other, "root:path-without-go"); code != 0 || !strings.HasPrefix(out, id+": "+other+" went into") {
		t.Fatalf("a second case with the root: exit %d %q", code, out)
	}
	if code, out, _ := momentum("case", "list"); code != 0 || strings.Count(out, "\n") != 1 || !strings.Contains(out, id) {
		t.Fatalf("list: exit %d %q", code, out)
	}
	if code, out, _ := momentum("case", "list", "--all"); code != 0 || !strings.Contains(out, "closed: duplicate of "+id) {
		t.Fatalf("list --all: exit %d %q", code, out)
	}
	if code, out, _ := momentum("case", "list", "--status", "closed"); code != 0 || !strings.HasPrefix(out, other) || strings.Contains(out, "\n"+id) {
		t.Fatalf("list --status closed: exit %d %q", code, out)
	}
	if code, out, _ := momentum("case", "list", "--status", "investigating,open"); code != 0 || strings.Contains(out, other) || !strings.HasPrefix(out, id) {
		t.Fatalf("list --status investigating,open: exit %d %q", code, out)
	}
	if code, _, errOut := momentum("case", "show", id, other, "--json"); code != 2 || !strings.Contains(errOut, "one case's id") {
		t.Fatalf("show with two ids: exit %d %s", code, errOut)
	}
	_, out, _ = momentum("case", "open", "--family", "failures", "--signature", "failures:third", "--title", "a third", "--evidence", "file:/c@1")
	third := strings.SplitN(out, ":", 2)[0]
	if code, out, _ := momentum("case", "close", third, "--reason", "duplicate", "--into", id, "--why", "same"); code != 0 ||
		!strings.HasPrefix(out, id+": "+third+" went into this case") {
		t.Fatalf("close --into: exit %d %q", code, out)
	}
	if code, _, errOut := momentum("case", "close", id, "--reason", "not-worth-it"); code != 2 || !strings.Contains(errOut, "--why") {
		t.Fatalf("close without why: exit %d %s", code, errOut)
	}
	if code, out, _ := momentum("case", "close", id, "--reason", "not-worth-it", "--why", "rare"); code != 0 ||
		!strings.Contains(out, "[closed: not-worth-it]") {
		t.Fatalf("close: exit %d %q", code, out)
	}
	if code, _, errOut := momentum("case", "reopen", id, "--evidence", "file:/a@1", "--why", "again"); code != 2 || !strings.Contains(errOut, "does not hold") {
		t.Fatalf("reopen on old evidence: exit %d %s", code, errOut)
	}
	if code, out, _ := momentum("case", "reopen", id, "--evidence", "file:/a@9", "--at", "2026-01-02T03:04", "--why", "it came back"); code != 0 ||
		!strings.Contains(out, "reopened [open]") {
		t.Fatalf("reopen: exit %d %q", code, out)
	}
	if code, out, _ := momentum("case", "show", id, "--json"); code != 0 || !strings.Contains(out, `"back":`) {
		t.Fatalf("a reopened case shows when it came back: %q", out)
	}
	if code, out, _ := momentum("case", "show", id, "--json", "--evidence", "0"); code != 0 || !strings.Contains(out, `"ref":"file:/a@9","at":"2026-01-02T03:04`) {
		t.Fatalf("reopen --at dates the evidence: %q", out)
	}
	if code, _, errOut := momentum("case", "show", "c00000000"); code != 2 || !strings.Contains(errOut, "no case") {
		t.Fatalf("show of an unknown case: exit %d %s", code, errOut)
	}
	if code, _, errOut := momentum("case", "reopen", id, "--evidence", "file:/a@10"); code != 2 || !strings.Contains(errOut, "--why") {
		t.Fatalf("reopen without why: exit %d %s", code, errOut)
	}
	for _, args := range [][]string{{"--status", "bogus"}, {"--family", "nonsense"}} {
		if code, _, errOut := momentum(append([]string{"case", "list"}, args...)...); code != 2 || !strings.Contains(errOut, "is not") {
			t.Fatalf("list %v: exit %d %s", args, code, errOut)
		}
	}
	if code, out, _ := momentum("case", "list", "--status", "open", "--family", "failures"); code != 0 || !strings.Contains(out, id) {
		t.Fatalf("list by status and family: exit %d %q", code, out)
	}
	if code, out, _ := momentum("case", "list", "--family", "sessions"); code != 0 || out != "" {
		t.Fatalf("list of another family: exit %d %q", code, out)
	}
	if code, out, errOut := momentum("case", "evidence", id, "--at", "2026-01-02T03:04", "--kind", "log", "--summary", "the run's log",
		"file:/var/log/run.log@42"); code != 0 || !strings.Contains(out, "updated [open]") {
		t.Fatalf("evidence: exit %d %q %s", code, out, errOut)
	}
	code, out, _ = momentum("case", "show", id, "--log", "2", "--json")
	var more struct {
		Recent []struct {
			Ref, At, Kind, Summary string
		} `json:"recent_evidence"`
		Log      []struct{ Action string } `json:"log"`
		LogLines int                       `json:"log_lines"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &more) != nil {
		t.Fatalf("show: exit %d %q", code, out)
	}
	found := false
	for _, e := range more.Recent {
		found = found || e.Ref == "file:/var/log/run.log@42" && e.Kind == "log" && e.Summary == "the run's log" && strings.HasPrefix(e.At, "2026-01-02T03:04")
	}
	if !found || len(more.Log) != 2 || more.LogLines < 5 || more.Log[1].Action != "evidence" {
		t.Fatalf("show --log 2: %+v", more)
	}
}

// case detect runs the detectors over the window and files what they find; --dry files nothing, --family runs only
// the families it names, and a family with no detector is a usage error.
func TestCaseDetectFilesWhatTheDetectorsFind(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MOMENTUM_HOME", home)
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	st, err := store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Hour)
	deny := "<tool_use_error>fence-guard: a process match on 'x' takes its own shell too"
	var evs []store.Event
	for i, s := range []string{"s1", "s1", "s2"} {
		evs = append(evs, store.Event{Source: store.Transcripts, SourceKey: fmt.Sprintf("%s@%d", s, i), TS: now.Add(time.Duration(i) * time.Minute),
			Session: s, Harness: "claude", Actor: store.ActorTool, Kind: "tool_result", Tool: "Bash", Summary: deny, Meta: `{"is_error":true}`})
	}
	// a later result: the store has read past the refusals, so none still waits for its thread's next call
	evs = append(evs, store.Event{Source: store.Transcripts, SourceKey: "s3@0", TS: now.Add(10 * time.Minute), Session: "s3", Harness: "claude",
		Actor: store.ActorTool, Kind: "tool_result", Tool: "Read", Summary: "done"})
	if _, err := st.Put(context.Background(), evs); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if code, out, errOut := momentum("case", "detect", "--dry", "--family", "owner-burden"); code != 0 || out != "" {
		t.Fatalf("one family with nothing: exit %d %q %s", code, out, errOut)
	}
	if code, out, _ := momentum("case", "detect", "--dry", "--family", "failures"); code != 0 || !strings.Contains(out, "3 ev  found  fence-guard keeps refusing") {
		t.Fatalf("dry: exit %d %q", code, out)
	}
	if code, out, _ := momentum("case", "list", "--all"); code != 0 || out != "" {
		t.Fatalf("a dry run filed: %q", out)
	}
	code, out, errOut := momentum("case", "detect", "--family", "failures,owner-burden")
	if code != 0 || !regexp.MustCompile(`c[0-9a-f]{8} opened \[open\]  fence-guard keeps refusing`).MatchString(out) {
		t.Fatalf("detect: exit %d %q %s", code, out, errOut)
	}
	if code, _, errOut := momentum("case", "detect", "--family", "weather"); code != 2 || !strings.Contains(errOut, "no detector") {
		t.Fatalf("an unknown family: exit %d %s", code, errOut)
	}
}

// partialDetector finds a finding the case store refuses, and one it files.
type partialDetector struct{}

func (partialDetector) Family() string { return "failures" }
func (partialDetector) Detect(context.Context, *store.Store, detect.Window) ([]store.Finding, error) {
	return []store.Finding{{Family: "failures", Signature: "bad\nsignature", Title: "x"},
		{Family: "failures", Signature: "failures/v1:good", Title: "good", Evidence: []store.Evidence{{Ref: "file:/t/g", At: time.Now().Add(-time.Hour)}}}}, nil
}

// brokenDetector fails without a finding.
type brokenDetector struct{}

func (brokenDetector) Family() string { return "sessions" }
func (brokenDetector) Detect(context.Context, *store.Store, detect.Window) ([]store.Finding, error) {
	return nil, errors.New("no source")
}

// case detect says what the case store refused apart from a detector that failed: the refused finding's line, its
// error in --json, and a run's error that counts it; a case swept closed has its line too. A configuration that
// cannot be read stops the run, and a dry run reads a store from before this build as it is: it migrates nothing.
func TestCaseDetectNamesWhatItRefusedAndSwept(t *testing.T) {
	home, conf := t.TempDir(), t.TempDir()
	t.Setenv("MOMENTUM_HOME", home)
	t.Setenv("MOMENTUM_CONFIG", conf)
	st, err := store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := st.ObserveCase(context.Background(), store.Finding{Family: "failures", Signature: "failures/v1:old", Title: "an old one",
		Evidence: []store.Evidence{{Ref: "file:/t/old", At: time.Now().Add(-40 * 24 * time.Hour)}}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("sqlite", "file:"+paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	long := time.Now().Add(-40 * 24 * time.Hour).UnixMilli()
	if _, err := db.Exec(`UPDATE cases SET opened = ?, seen = ?`, long, long); err != nil {
		t.Fatal(err)
	}
	db.Close()
	was := listDetectors
	t.Cleanup(func() { listDetectors = was })
	listDetectors = func() ([]detect.Detector, error) { return []detect.Detector{partialDetector{}}, nil }
	code, out, errOut := momentum("case", "detect", "--json")
	var lines []filedJSON
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		var j filedJSON
		if err := json.Unmarshal([]byte(l), &j); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		lines = append(lines, j)
	}
	if code != 3 || !strings.Contains(errOut, "the case store refused a finding") || strings.Contains(errOut, "detectors failed") || len(lines) != 3 ||
		!strings.Contains(lines[0].Error, "bad case") || lines[1].Error != "" || lines[1].Observed != "opened" ||
		lines[2].Case != old.ID || lines[2].Observed != "swept" {
		t.Fatalf("exit %d %s\n%+v", code, errOut, lines)
	}
	// the text lines: a refused finding's, and a failed detector's count
	listDetectors = func() ([]detect.Detector, error) { return []detect.Detector{partialDetector{}, brokenDetector{}}, nil }
	code, out, errOut = momentum("case", "detect")
	if code != 3 || !strings.Contains(out, "refused (") || !strings.Contains(errOut, "1 of 2 detectors failed") {
		t.Fatalf("text: exit %d %q %s", code, out, errOut)
	}
	listDetectors = func() ([]detect.Detector, error) { return []detect.Detector{brokenDetector{}}, nil }
	if code, _, errOut := momentum("case", "detect"); code != 3 || !strings.Contains(errOut, "1 of 1 detectors failed") {
		t.Fatalf("a failed detector alone: exit %d %s", code, errOut)
	}
	listDetectors = detectors
	if err := os.WriteFile(filepath.Join(conf, "sources.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := momentum("case", "detect", "--dry"); code == 0 || !strings.Contains(errOut, "sources.json") {
		t.Fatalf("an unreadable configuration: exit %d %s", code, errOut)
	}
	os.Remove(filepath.Join(conf, "sources.json"))
	// a store from before the cases: the dry run refuses it and leaves it so
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	db, err = sql.Open("sqlite", "file:"+paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE events (id TEXT PRIMARY KEY, source TEXT NOT NULL, source_key TEXT NOT NULL, ts INTEGER NOT NULL,
	  actor TEXT NOT NULL, kind TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if code, _, _ := momentum("case", "detect", "--dry"); code == 0 {
		t.Fatal("a dry run read a store from before this build")
	}
	db, _ = sql.Open("sqlite", "file:"+paths.DB())
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'cases'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a dry run migrated the store: %d %v", n, err)
	}
}

// A case the loop's configuration holds shows its hold, with the reason, in case list and case show --json.
func TestCaseListShowsAHeldCase(t *testing.T) {
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	ctx := context.Background()
	st, err := store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := st.ObserveCase(ctx, store.Finding{Family: "failures", Signature: "held", Title: "a held case",
		Evidence: []store.Evidence{{Ref: "file:/a@1", At: time.Now()}}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	mechanism, fix := "one cause", "one fix"
	if _, err := st.UpdateCase(ctx, c.ID, store.CaseUpdate{Status: store.CaseTesting, Mechanism: &mechanism, NextTest: &fix}, "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.CaseNote(ctx, c.ID, store.ActionHeld, store.HoldDetail("builds are off (loop.owners is empty): report only", c.Episode), "loop"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if code, out, _ := momentum("case", "list"); code != 0 || !strings.Contains(out, "testing (held)") ||
		!strings.Contains(out, "[held: builds are off (loop.owners is empty): report only]") {
		t.Fatalf("list: exit %d %q", code, out)
	}
	var shown struct {
		Held string `json:"held"`
	}
	code, out, _ := momentum("case", "show", c.ID, "--json")
	if err := json.Unmarshal([]byte(out), &shown); code != 0 || err != nil || !strings.Contains(shown.Held, "loop.owners") {
		t.Fatalf("show: exit %d %q %v", code, out, err)
	}
	if code, out, _ := momentum("case", "list", "--json"); code != 0 || !strings.Contains(out, `"held":"builds are off`) {
		t.Fatalf("list --json: exit %d %q", code, out)
	}
}

// A case a build held for a person shows the hold, with the path its fix needs, in case list and case show --json.
func TestCaseListShowsAPersonHold(t *testing.T) {
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	ctx := context.Background()
	st, err := store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := st.ObserveCase(ctx, store.Finding{Family: "failures", Signature: "person", Title: "a case for a person",
		Evidence: []store.Evidence{{Ref: "file:/a@1", At: time.Now()}}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	mechanism, fix := "one cause", "one fix"
	held, err := st.UpdateCase(ctx, c.ID, store.CaseUpdate{Status: store.CaseTesting, Mechanism: &mechanism, NextTest: &fix}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CaseNote(ctx, c.ID, store.ActionPersonHeld, store.PersonDetail(store.NewPersonHold(held, ".github/workflows/ci.yml", "Run the tests.", "CI configuration")), "loop"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	want := "for a person: its fix needs .github/workflows/ci.yml"
	if code, out, _ := momentum("case", "list"); code != 0 || !strings.Contains(out, "testing (held)") || !strings.Contains(out, "[held: "+want+"]") {
		t.Fatalf("list: exit %d %q", code, out)
	}
	var shown struct {
		Held string `json:"held"`
	}
	code, out, _ := momentum("case", "show", c.ID, "--json")
	if err := json.Unmarshal([]byte(out), &shown); code != 0 || err != nil || shown.Held != want {
		t.Fatalf("show: exit %d %q %v", code, out, err)
	}
	if code, out, _ := momentum("case", "list", "--json"); code != 0 || !strings.Contains(out, `"held":"`+want+`"`) {
		t.Fatalf("list --json: exit %d %q", code, out)
	}
}

// A case whose change waits for a hand landing shows that stage and its pull request in case list and show --json.
func TestCaseListShowsAHandLanding(t *testing.T) {
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	ctx := context.Background()
	st, err := store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := st.ObserveCase(ctx, store.Finding{Family: "failures", Signature: "hand", Title: "a hand case",
		Evidence: []store.Evidence{{Ref: "file:/a@1", At: time.Now()}}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	mechanism, fix := "one cause", "one fix"
	if _, err := st.UpdateCase(ctx, c.ID, store.CaseUpdate{Status: store.CaseTesting, Mechanism: &mechanism, NextTest: &fix}, "test"); err != nil {
		t.Fatal(err)
	}
	pr := "https://github.com/agent-sh/fake/pull/9"
	if err := st.CaseNote(ctx, c.ID, store.ActionHandProposed, store.HandDetail(pr, c.Episode), "loop"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if code, out, _ := momentum("case", "list"); code != 0 || !strings.Contains(out, "proposed (hand landing)") || !strings.Contains(out, "["+pr+"]") {
		t.Fatalf("list: exit %d %q", code, out)
	}
	var shown struct {
		Stage string `json:"stage"`
		Hand  string `json:"hand_landing"`
	}
	code, out, _ := momentum("case", "show", c.ID, "--json")
	if err := json.Unmarshal([]byte(out), &shown); code != 0 || err != nil || shown.Stage != "proposed (hand landing)" || shown.Hand != pr {
		t.Fatalf("show: exit %d %q %v", code, out, err)
	}
	st, err = store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CaseNote(ctx, c.ID, store.ActionHandEnded, "closed without merging: "+pr, "loop"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if code, out, _ := momentum("case", "list"); code != 0 || strings.Contains(out, "hand landing") {
		t.Fatalf("list after the end: exit %d %q", code, out)
	}
}

// A component-health case closes as already solved only naming what fixed it, and that close resumes the cases the
// stop rule held on its signature: each gets a resumed line, and the stop rule no longer holds it.
func TestClosingAComponentHealthCaseAsFixedResumesTheCasesItStopped(t *testing.T) {
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	t.Setenv("MOMENTUM_ACTOR", "cli")
	ctx := context.Background()
	_, out, _ := momentum("case", "open", "--family", "failures", "--signature", "failures:held", "--title", "a held case", "--evidence", "file:/h@1")
	held := strings.SplitN(out, ":", 2)[0]
	_, out, _ = momentum("case", "open", "--family", "failures", "--signature", "failures:free", "--title", "a free case", "--evidence", "file:/f@1")
	free := strings.SplitN(out, ":", 2)[0]
	st, err := store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	for i, at := range []time.Time{time.Now().Add(-2 * time.Minute), time.Now().Add(-time.Minute)} {
		for _, c := range []string{held, free} {
			failure := "turns"
			if c == free {
				failure = []string{"turns", "timeout"}[i]
			}
			if err := st.PutLoopRun(ctx, store.LoopRun{ID: fmt.Sprintf("%s-%d", c, i), Case: c, Family: "failures", Step: "investigate",
				Started: at, Ended: at.Add(time.Second), Status: store.RunFailed, Failure: failure}); err != nil {
				t.Fatal(err)
			}
		}
	}
	st.Close()
	code, out, errOut := momentum("case", "open", "--family", "component-health", "--signature", "component-health/v1:loop:investigate:turns",
		"--title", "The loop fails the same way twice: turns", "--evidence", "file:/runs/one", "--evidence", "file:/runs/two")
	if code != 0 {
		t.Fatalf("open the loop's case: exit %d %s", code, errOut)
	}
	health := strings.SplitN(out, ":", 2)[0]
	if code, _, errOut := momentum("case", "close", health, "--reason", "already-solved", "--why", "fixed"); code != 2 || !strings.Contains(errOut, "--fix") {
		t.Fatalf("closed as solved without its fix: exit %d %s", code, errOut)
	}
	if code, _, errOut := momentum("case", "close", held, "--reason", "not-worth-it", "--fix", "git:agent-sh/momentum@4814cc4", "--why", "x"); code != 2 || !strings.Contains(errOut, "--fix") {
		t.Fatalf("--fix with another reason: exit %d %s", code, errOut)
	}
	if code, _, errOut := momentum("case", "close", held, "--reason", "already-solved", "--fix", "git:agent-sh/momentum@4814cc4", "--why", "x"); code != 2 || !strings.Contains(errOut, "only a component-health case") {
		t.Fatalf("--fix on a failures case: exit %d %s", code, errOut)
	}
	if code, _, errOut := momentum("case", "close", health, "--reason", "already-solved", "--fix", "git:agent-sh/momentum@4814cc4", "--into", held, "--why", "x"); code != 2 || !strings.Contains(errOut, "--into") {
		t.Fatalf("--fix with --into: exit %d %s", code, errOut)
	}
	code, out, errOut = momentum("case", "close", health, "--reason", "already-solved", "--fix", "git:agent-sh/momentum@4814cc4", "--why", "the turn cap was raised")
	if code != 0 || !strings.Contains(out, "[closed: already-solved]") || !strings.Contains(out, "resumed "+held+":") || strings.Contains(out, free) {
		t.Fatalf("close as fixed: exit %d %q %s", code, out, errOut)
	}
	_, out, _ = momentum("case", "show", held, "--json")
	if !strings.Contains(out, `"action":"resumed"`) || !strings.Contains(out, health+", the loop's case of its stop, closed as fixed by git:agent-sh/momentum@4814cc4") {
		t.Fatalf("the resumed case's log: %s", out)
	}
	_, out, _ = momentum("case", "show", health, "--json")
	if !strings.Contains(out, "fixed by git:agent-sh/momentum@4814cc4; resumes "+held+": the turn cap was raised") {
		t.Fatalf("the close's line: %s", out)
	}
}

// A component-health case closed as already solved before a close named its fix takes the same command: it stays
// closed, in its episode and with its evidence, gets a fixed line, and the cases its stop held resume. A case whose
// fix is named already, or one closed for another reason, is refused with why.
func TestNamingTheFixOfAComponentHealthCaseClosedBeforeItResumesTheCasesItStopped(t *testing.T) {
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	t.Setenv("MOMENTUM_ACTOR", "cli")
	ctx := context.Background()
	_, out, _ := momentum("case", "open", "--family", "failures", "--signature", "failures:held", "--title", "a held case", "--evidence", "file:/h@1")
	held := strings.SplitN(out, ":", 2)[0]
	st, err := store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	for i, at := range []time.Time{time.Now().Add(-3 * time.Minute), time.Now().Add(-2 * time.Minute)} {
		if err := st.PutLoopRun(ctx, store.LoopRun{ID: fmt.Sprintf("%s-%d", held, i), Case: held, Family: "failures", Step: "investigate",
			Started: at, Ended: at.Add(time.Second), Status: store.RunFailed, Failure: "turns"}); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	code, out, errOut := momentum("case", "open", "--family", "component-health", "--signature", "component-health/v1:loop:investigate:turns",
		"--title", "The loop fails the same way twice: turns", "--evidence", "file:/runs/one", "--evidence", "file:/runs/two")
	if code != 0 {
		t.Fatalf("open the loop's case: exit %d %s", code, errOut)
	}
	health := strings.SplitN(out, ":", 2)[0]
	_, out, _ = momentum("case", "open", "--family", "component-health", "--signature", "component-health/v1:loop:investigate:timeout",
		"--title", "The loop fails the same way twice: timeout", "--evidence", "file:/runs/three")
	dismissed := strings.SplitN(out, ":", 2)[0]
	if code, _, errOut := momentum("case", "close", dismissed, "--reason", "not-worth-it", "--why", "rare"); code != 0 {
		t.Fatalf("dismiss the other: exit %d %s", code, errOut)
	}
	// closed as already solved by a version before a close named its fix
	db, err := sql.Open("sqlite", "file:"+paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	closedAt := time.Now().Add(-time.Minute).UnixMilli()
	if _, err := db.Exec(`UPDATE cases SET status = 'closed', reason = 'already-solved', closed = ?, updated = ?, closed_evidence = 2 WHERE id = ?`,
		closedAt, closedAt, health); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err = store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	before, err := st.CaseByID(ctx, health)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if code, _, errOut := momentum("case", "close", health, "--reason", "already-solved", "--why", "fixed"); code != 2 ||
		!strings.Contains(errOut, "before its fix was named: case close "+health+" --reason already-solved --fix REF") {
		t.Fatalf("closed again without its fix: exit %d %s", code, errOut)
	}
	if code, _, errOut := momentum("case", "close", health, "--reason", "not-worth-it", "--why", "rare"); code != 2 || strings.Contains(errOut, "--fix") {
		t.Fatalf("closed again for another reason: exit %d %s", code, errOut)
	}
	code, out, errOut = momentum("case", "close", health, "--reason", "already-solved", "--fix", "git:agent-sh/momentum@4814cc4", "--why", "the turn cap was raised")
	if code != 0 || !strings.Contains(out, health+": its fix named [closed: already-solved]") || !strings.Contains(out, "resumed "+held+":") {
		t.Fatalf("name the fix: exit %d %q %s", code, out, errOut)
	}
	st, err = store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	after, err := st.CaseByID(ctx, health)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.CaseClosed || after.Reason != store.Solved || after.Episode != before.Episode || !after.Closed.Equal(before.Closed) ||
		after.Evidence != before.Evidence || after.ClosedEvidence != before.ClosedEvidence {
		t.Fatalf("naming the fix changed the close: %+v, was %+v", after, before)
	}
	log, _ := st.CaseLog(ctx, health)
	var fixed bool
	for _, e := range log {
		if e.Action == "regressed" || e.Action == "reopened" {
			t.Fatalf("naming the fix reopened the case: %+v", e)
		}
		fixed = fixed || e.Action == store.ActionFixed && e.Detail == "git:agent-sh/momentum@4814cc4"
	}
	if last := log[len(log)-1]; !fixed || last.Detail != "closed as already-solved before its fix was named; fixed by git:agent-sh/momentum@4814cc4; resumes "+held+": the turn cap was raised" {
		t.Fatalf("the naming's lines: %+v", log)
	}
	hl, _ := st.CaseLog(ctx, held)
	if last := hl[len(hl)-1]; last.Action != store.ActionResumed || !strings.Contains(last.Detail, health+", the loop's case of its stop, closed as fixed by git:agent-sh/momentum@4814cc4") {
		t.Fatalf("the resumed case's log: %+v", hl)
	}
	st.Close()
	if code, _, errOut := momentum("case", "close", health, "--reason", "already-solved", "--fix", "git:agent-sh/momentum@4814cc4", "--why", "again"); code != 2 ||
		!strings.Contains(errOut, "its fix is named already: git:agent-sh/momentum@4814cc4") {
		t.Fatalf("named twice: exit %d %s", code, errOut)
	}
	if code, _, errOut := momentum("case", "close", health, "--reason", "already-solved", "--why", "again"); code != 2 || strings.Contains(errOut, "--fix") {
		t.Fatalf("closed again once its fix is named: exit %d %s", code, errOut)
	}
	if code, _, errOut := momentum("case", "close", dismissed, "--reason", "already-solved", "--fix", "git:agent-sh/momentum@4814cc4", "--why", "x"); code != 2 ||
		!strings.Contains(errOut, "closed already (not-worth-it), not as already solved") {
		t.Fatalf("a fix named on a case closed another way: exit %d %s", code, errOut)
	}
}

// case show --json says what a guarded close watched: watched (0 too), unwatched when it watched nothing, and no_rate
// when there is no P, because its history held no incident after its first or because it watched nothing.
func TestCaseJSONSaysWhatAGuardWatched(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	at := time.Now().Add(-time.Hour)
	e := store.Event{Source: "zz", SourceKey: "1", TS: at, Actor: store.ActorTool, Kind: "tool_result", Summary: "failed"}
	if _, err := st.Put(ctx, []store.Event{e}); err != nil {
		t.Fatal(err)
	}
	c, _, err := st.ObserveCase(ctx, store.Finding{Family: "failures", Signature: "failures/v2:zz-json", Title: "it fails", Evidence: []store.Evidence{{Ref: "ev:" + e.ID()}}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", st.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		before, watched int
		want, not       []string
	}{
		{4, 0, []string{`"watched":0`, `"unwatched":true`, `"no_rate":true`}, nil},
		{0, 120, []string{`"watched":120`, `"no_rate":true`}, []string{`"unwatched"`}},
		{4, 120, []string{`"watched":120`}, []string{`"unwatched"`, `"no_rate"`}},
	} {
		if _, err := db.Exec(`UPDATE cases SET status = 'closed', reason = 'guarded', before_n = ?, guard_exposure = 684, guard_watched = ?, effect = 'guarded' WHERE id = ?`,
			tc.before, tc.watched, c.ID); err != nil {
			t.Fatal(err)
		}
		got, err := st.CaseByID(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(caseJSON(got))
		for _, w := range tc.want {
			if !strings.Contains(string(raw), w) {
				t.Errorf("%+v: no %s in %s", tc, w, raw)
			}
		}
		for _, w := range tc.not {
			if strings.Contains(string(raw), w) {
				t.Errorf("%+v: %s in %s", tc, w, raw)
			}
		}
	}
}

// A measurement a case keeps from an earlier episode is labelled its last: case show prints it as last measured and
// case show --json marks it last, once the case has come back and on through its next change, while deployed. Its own
// measurement, while it measures and at its close as improved, prints as measured, unmarked, and so does the next
// change's once it measures.
func TestCaseShowLabelsAKeptMeasurementAsTheLast(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e := store.Event{Source: "zz", SourceKey: "1", TS: time.Now().Add(-48 * time.Hour), Actor: store.ActorTool, Kind: "tool_result", Summary: "failed"}
	if _, err := st.Put(ctx, []store.Event{e}); err != nil {
		t.Fatal(err)
	}
	c, _, err := st.ObserveCase(ctx, store.Finding{Family: "failures", Signature: "failures/v2:zz-last", Title: "it fails", Evidence: []store.Evidence{{Ref: "ev:" + e.ID()}}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	mech, next := "m", "n"
	toTesting := func() {
		t.Helper()
		if _, err := st.UpdateCase(ctx, c.ID, store.CaseUpdate{Status: store.CaseTesting, Mechanism: &mech, NextTest: &next}, "agent"); err != nil {
			t.Fatal(err)
		}
	}
	toTesting()
	deployed := time.Now().Add(-40 * 24 * time.Hour)
	if _, err := st.DeployCase(ctx, c.ID, filepath.Join(t.TempDir(), "p1"), deployed, "landed", "loop:ship"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartMeasuring(ctx, c.ID, 7*24*time.Hour, 6, deployed, "loop:measure"); err != nil {
		t.Fatal(err)
	}
	views := func(t *testing.T) (string, string) {
		t.Helper()
		got, err := st.CaseByID(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		if err := evidenceview.Case(&b, got, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(caseJSON(got))
		if err != nil {
			t.Fatal(err)
		}
		return b.String(), string(raw)
	}
	own := func(t *testing.T, when string) {
		t.Helper()
		if text, raw := views(t); !strings.Contains(text, "  measured:") || strings.Contains(text, "last measured") || strings.Contains(raw, `"last"`) {
			t.Fatalf("%s:\n%s\n%s", when, text, raw)
		}
	}
	own(t, "measuring")
	if _, err := st.CloseMeasured(ctx, c.ID, 1, "6 of 100 before, 1 of 100 after", "loop:measure"); err != nil {
		t.Fatal(err)
	}
	own(t, "its own close as improved")
	if _, err := st.RegressCase(ctx, c.ID, "back at its old share", "loop:measure"); err != nil {
		t.Fatal(err)
	}
	nextPackage := t.TempDir()
	landed := time.Now().Add(-time.Hour)
	for _, step := range []string{"regressed", "deployed"} {
		if step == "deployed" {
			toTesting()
			if _, err := st.DeployCase(ctx, c.ID, nextPackage, landed, "landed", "loop:ship"); err != nil {
				t.Fatal(err)
			}
		}
		if text, raw := views(t); !strings.Contains(text, "last measured: 6 before, 1 after") || strings.Contains(text, "  measured:") || !strings.Contains(raw, `"last":true`) {
			t.Fatalf("%s, its last measurement kept:\n%s\n%s", step, text, raw)
		}
	}
	if err := os.WriteFile(filepath.Join(nextPackage, "package.json"), []byte(`{"plan":{"guard":{"incidents":2,"exposure":80}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := st.RememberGuardBase(ctx, c.ID, landed); err != nil {
		t.Fatal(err)
	}
	if text, raw := views(t); strings.Contains(text, "rollback held") || !strings.Contains(text, "last measured: 6 before, 1 after") ||
		!strings.Contains(text, "its watch starts once") || strings.Contains(raw, `"guarded":true`) {
		t.Errorf("reaching the base without a recurrence:\n%s\n%s", text, raw)
	}
	if err := st.GuardRecurred(ctx, c.ID, 3); err != nil {
		t.Fatal(err)
	}
	text, raw := views(t)
	type counts struct {
		After   int
		Guarded bool
		Last    bool
	}
	var held struct {
		Measurement     counts
		LastMeasurement counts `json:"last_measurement"`
	}
	if err := json.Unmarshal([]byte(raw), &held); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "recurred before its watch began: 3 units") || !strings.Contains(text, "last measured: 6 before, 1 after") ||
		held.Measurement.After != 3 || !held.Measurement.Guarded || held.Measurement.Last ||
		held.LastMeasurement.After != 1 || !held.LastMeasurement.Last || held.LastMeasurement.Guarded {
		t.Errorf("a held recurrence before the watch and the previous measurement:\n%s\n%s", text, raw)
	}
	if _, err := st.RollBackCase(ctx, c.ID, "its revert went in", "loop:ship"); err != nil {
		t.Fatal(err)
	}
	if text, raw := views(t); !strings.Contains(text, "last measured: 6 before, 1 after") || strings.Contains(text, "rollback held") ||
		!strings.Contains(raw, `"last":true`) || strings.Contains(raw, `"guarded":true`) {
		t.Errorf("rolling back the guard before it started:\n%s\n%s", text, raw)
	}
	if _, err := st.DeployCase(ctx, c.ID, t.TempDir(), landed, "landed", "loop:ship"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartMeasuring(ctx, c.ID, 7*24*time.Hour, 4, time.Now().Add(-time.Hour), "loop:measure"); err != nil {
		t.Fatal(err)
	}
	own(t, "the next change measuring")
}
