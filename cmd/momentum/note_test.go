package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/agent-sh/momentum/internal/paths"
	"github.com/agent-sh/momentum/internal/store"
	"github.com/agent-sh/momentum/sessions"
)

// momentum runs one command and returns its exit code, stdout and stderr.
func momentum(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := run(context.Background(), args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// note add prints the id of the note it stored; an id given again replaces that note. note done takes a note out
// of the report, once. note list prints every note, newest first, and whether the report shows it.
func TestNotesAreAddedDoneAndListed(t *testing.T) {
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	onMachine(t, func() []sessions.Source { return nil })
	code, id, errOut := momentum("note", "add", "--kind", "needs", "--title", "Rent a GPU for the eval?", "--detail", "The eval\nwaits on it.",
		"--link", "eval plan=https://example.com/plan?x=1&y=2", "--link", "PR #9=https://example.com/pr/9", "--importance", "high")
	id = strings.TrimSpace(id)
	if code != 0 || !regexp.MustCompile(`^n[0-9a-f]{8}$`).MatchString(id) {
		t.Fatalf("add: exit %d, id %q: %s", code, id, errOut)
	}
	if code, out, errOut := momentum("note", "add", "--kind", "shipped", "--title", "Old title", "--id", "ship-1"); code != 0 || out != "ship-1\n" {
		t.Fatalf("add with an id: exit %d %q %s", code, out, errOut)
	}
	if code, _, errOut := momentum("note", "add", "--kind", "shipped", "--title", "Scans resume", "--effect", "2.1 s -> 0.2 s", "--id", "ship-1"); code != 0 {
		t.Fatalf("add again: exit %d %s", code, errOut)
	}
	r, _ := reportJSON(t)
	if ids(r.NeedsYou) != id || ids(r.Shipped) != "ship-1" || r.Shipped[0].Title != "Scans resume" || r.Shipped[0].Effect != "2.1 s -> 0.2 s" {
		t.Fatalf("report: %+v", r)
	}
	n := r.NeedsYou[0]
	if n.Detail != "The eval waits on it." || len(n.Links) != 2 || n.Links[0] != (contractLink{"eval plan", "https://example.com/plan?x=1&y=2"}) || n.Source != "momentum" {
		t.Fatalf("the needs note: %+v", n)
	}

	if code, _, _ := momentum("note", "done", id); code != 2 {
		t.Fatalf("unproved completion succeeded: %d", code)
	}
	proof := recordNoteChoice(t, id)
	if code, out, _ := momentum("note", "done", id, "--event", proof); code != 0 || !strings.Contains(out, "done, out of the report: Rent a GPU for the eval?") {
		t.Fatalf("done: exit %d %q", code, out)
	}
	if code, out, _ := momentum("note", "done", id); code != 0 || !strings.Contains(out, "done already") {
		t.Fatalf("done again: exit %d %q", code, out)
	}
	if code, _, errOut := momentum("note", "done", "nope"); code != 2 || !strings.Contains(errOut, "no note") {
		t.Fatalf("done of an unknown id: exit %d %s", code, errOut)
	}
	if r, _ := reportJSON(t); len(r.NeedsYou) != 0 || r.Counts["needs_you"] != 0 || len(r.Shipped) != 1 {
		t.Fatalf("after done: %+v", r)
	}

	// Two notes added in the same millisecond list in either order.
	code, out, _ := momentum("note", "list")
	byID := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		byID[strings.Fields(l)[0]] = l
	}
	if code != 0 || len(byID) != 2 || !strings.HasPrefix(byID["ship-1"], "ship-1     shipped ") || !strings.HasSuffix(byID["ship-1"], "  Scans resume") ||
		!strings.Contains(byID[id], "needs    ") || !strings.HasSuffix(strings.Split(byID[id], "  [")[0], "  Rent a GPU for the eval?") ||
		!strings.Contains(byID[id], "  [high, done ") {
		t.Fatalf("list: exit %d\n%s", code, out)
	}
	code, out, _ = momentum("note", "list", "--json")
	listed := map[string]map[string]any{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("list --json: %v: %s", err, l)
		}
		listed[m["id"].(string)] = m
	}
	shipped, needs := listed["ship-1"], listed[id]
	if code != 0 || len(listed) != 2 || shipped["in_report"] != true || shipped["done"] != nil || shipped["effect"] != "2.1 s -> 0.2 s" ||
		needs["in_report"] != false || needs["importance"] != "high" || needs["done"] == nil || needs["kind"] != "needs" {
		t.Fatalf("list --json: exit %d\n%s", code, out)
	}
}

// A relay can present the exact note command written into a native interactive
// prompt history, with its matching main-thread transcript event. Both are required.
func recordNoteChoice(t *testing.T, id string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	session := "fixture-note-session"
	command := "momentum note done " + id
	at := time.Now()
	st, err := store.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	wire := filepath.Join(home, ".claude", "projects", "neutral", session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(wire), 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"type": "user", "sessionId": session, "timestamp": at.UTC().Format(time.RFC3339Nano),
		"promptSource": "typed", "turnOrigin": "human", "origin": map[string]string{"kind": "human"},
		"message": map[string]string{"role": "user", "content": command}})
	if err := os.WriteFile(wire, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	e := store.Event{Source: store.Transcripts, SourceKey: "synthetic decision", TS: at, Harness: "claude", Session: session, Actor: store.ActorOwner, Kind: "owner_text", Summary: command, Ref: wire + "@0#0", Meta: `{"input_kind":"typed"}`}
	if _, err := st.Put(context.Background(), []store.Event{e}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	entry, _ := json.Marshal(map[string]any{"display": command, "sessionId": session, "timestamp": at.UnixMilli(), "pastedContents": map[string]any{}})
	if err := os.WriteFile(filepath.Join(dir, "history.jsonl"), append(entry, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	return e.ID()
}

func TestProtectedNoteCannotBeRewrittenOrResolvedFromOrdinaryWords(t *testing.T) {
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	for _, kind := range []string{"needs", "problem"} {
		id := "note-" + kind
		if code, _, err := momentum("note", "add", "--id", id, "--kind", kind, "--title", "Do we have the record?"); code != 0 {
			t.Fatal(err)
		}
		if code, _, _ := momentum("note", "done", id); code == 0 {
			t.Fatal("unproved completion accepted")
		}
		if code, _, err := momentum("note", "add", "--id", id, "--kind", kind, "--title", "Do we have the record?"); code != 0 {
			t.Fatalf("same-kind retry: %s", err)
		}
		if code, _, _ := momentum("note", "add", "--id", id, "--kind", "decided", "--title", "Rewritten"); code == 0 {
			t.Fatal("the CLI replaced a standing protected note")
		}
		if code, _, _ := momentum("note", "done", id, "--event", "made-up"); code == 0 {
			t.Fatal("unverified event accepted")
		}
	}
}

func TestReissuedNoteCanReceiveAnotherDecisionInTheSameConversation(t *testing.T) {
	base := time.Unix(1700000000, 0)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	command := "momentum note done decision"
	session := "fixture-owner"
	write := func(ms ...int64) {
		t.Helper()
		var data []byte
		for _, m := range ms {
			line, err := json.Marshal(map[string]any{"sessionId": session, "display": command, "timestamp": base.UnixMilli() + m, "pastedContents": map[string]any{}})
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, line...)
			data = append(data, '\n')
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ev := store.Event{Harness: "claude", Session: session, TS: base.Add(950 * time.Millisecond)}
	raised := base.Add(400 * time.Millisecond)
	write(100, 800, 1100)
	if got, err := noteSubmission(path, ev, command, raised); err != nil || !got.Equal(base.Add(800*time.Millisecond)) {
		t.Fatalf("decision for current occurrence: %v %v", got, err)
	}
	write(100, 600, 800, 1100)
	if got, err := noteSubmission(path, ev, command, raised); err != nil || !got.IsZero() {
		t.Fatalf("ambiguous decision credited: %v %v", got, err)
	}
}

func TestNoteRelayBindsSubmissionToItsWholeNativeTurn(t *testing.T) {
	base := time.Unix(1711000000, 0)
	for _, tc := range []struct {
		name, harness       string
		raised, typed, wire int
		modification        string
		want                int
	}{
		{"logged next second", "claude", 400, 950, 1100, "", 0},
		{"command before note", "claude", 400, 100, 700, "", 2},
		{"history after wire", "claude", 100, 700, 600, "", 2},
		{"queued command", "claude", 400, 950, 1100, "queue", 0},
		{"paste record", "claude", 100, 600, 700, "paste", 2},
		{"pasted handoff normalized summary", "claude", 100, 600, 700, "extra text", 2},
		{"duplicate transcript decision", "claude", 100, 600, 700, "duplicate", 2},
		{"trial event", "claude", 100, 600, 700, "trial", 2},
		{"long note id cut in stored summary", "claude", 100, 600, 700, "long", 0},
		{"Codex unambiguous delayed", "codex", 100, 1100, 2300, "", 0},
		{"Codex clock straddles issuance", "codex", 400, 900, 950, "", 2},
		{"Codex agent execution", "codex", 100, 1100, 1200, "exec", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "n-fixture"
			if tc.modification == "long" {
				id += strings.Repeat("x", 2100)
			}
			command := "momentum note done " + id
			ctx := context.Background()
			t.Setenv("HOME", t.TempDir())
			t.Setenv("MOMENTUM_HOME", t.TempDir())
			st, err := store.Open(paths.DB())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
			if _, err = st.PutNote(ctx, store.Note{ID: id, Kind: store.NoteNeeds, Title: "Synthetic decision", At: at(tc.raised), Raised: at(tc.raised)}); err != nil {
				t.Fatal(err)
			}
			// Ingestion can use a different home from the relay's process.
			root := filepath.Join(t.TempDir(), "fixture-profile")
			path := filepath.Join(root, "projects", "neutral", "fixture.jsonl")
			session := "fixture-session"
			text := command
			if tc.modification == "extra text" {
				text = "momentum note\ndone " + id
			}
			row := map[string]any{"type": "user", "sessionId": session, "timestamp": at(tc.wire).UTC().Format(time.RFC3339Nano), "promptSource": "typed", "origin": map[string]string{"kind": "human"}, "message": map[string]string{"role": "user", "content": text}}
			hist := map[string]any{"sessionId": session, "display": command, "timestamp": at(tc.typed).UnixMilli(), "pastedContents": map[string]any{}}
			kind := "typed"
			var prefix []byte
			if tc.modification == "queue" {
				kind = "queued"
				row["type"] = "attachment"
				row["entrypoint"] = "cli"
				row["attachment"] = map[string]any{"type": "queued_command", "prompt": text, "commandMode": "prompt", "origin": map[string]string{"kind": "human"}}
			}
			if tc.modification == "paste" {
				hist["pastedContents"] = map[string]any{"1": map[string]string{"type": "text", "content": text}}
			}
			if tc.harness == "codex" {
				path = filepath.Join(root, "sessions", "2026", "rollout-neutral.jsonl")
				role := "cli"
				if tc.modification == "exec" {
					role = "exec"
				}
				header, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": session, "source": role, "originator": "codex-tui", "thread_source": "user"}})
				prefix = append(header, '\n')
				row = map[string]any{"type": "response_item", "timestamp": at(tc.wire).UTC().Format(time.RFC3339Nano), "payload": map[string]any{"type": "message", "role": "user", "content": []map[string]string{{"type": "input_text", "text": text}}}}
				hist = map[string]any{"session_id": session, "text": command, "ts": at(tc.typed).Unix()}
			}
			if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(row)
			raw = append(raw, '\n')
			wire := append(prefix, raw...)
			if tc.modification == "duplicate" {
				wire = append(wire, raw...)
			}
			if err = os.WriteFile(path, wire, 0600); err != nil {
				t.Fatal(err)
			}
			raw, _ = json.Marshal(hist)
			if err = os.WriteFile(filepath.Join(root, "history.jsonl"), append(raw, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			e := store.Event{Source: store.Transcripts, SourceKey: "fixture turn", Harness: tc.harness, Session: session, Actor: store.ActorOwner, Kind: "owner_text", Summary: command, TS: at(tc.wire), Ref: fmt.Sprintf("%s@%d#0", path, len(prefix)), Meta: `{"input_kind":"` + kind + `"}`}
			if tc.modification == "long" {
				e.Summary = command[:2000] + "…"
			}
			if tc.modification == "trial" {
				e.Experiment = "synthetic"
			}
			if _, err = st.Put(ctx, []store.Event{e}); err != nil {
				t.Fatal(err)
			}
			if got, _, msg := momentum("note", "done", id, "--event", e.ID()); got != tc.want {
				t.Fatalf("exit %d, want %d: %s", got, tc.want, msg)
			}
			n, ok, err := st.Note(ctx, id)
			if err != nil || !ok || (n.DoneEvent == e.ID()) != (tc.want == 0) || n.Done.IsZero() != (tc.want != 0) {
				t.Fatalf("stored decision: %+v, %v", n, err)
			}
		})
	}
}

// note add refuses a note it cannot store as asked, as a usage error, and stores nothing.
func TestNoteAddRefusesWhatIsWrong(t *testing.T) {
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"--title", "No kind?"}, "kind"},
		{[]string{"--kind", "fyi", "--title", "x"}, "kind"},
		{[]string{"--kind", "needs"}, "no title"},
		{[]string{"--kind", "needs", "--title", strings.Repeat("x", 121)}, "--detail"},
		{[]string{"--kind", "needs", "--title", "x", "--importance", "urgent"}, "high, normal or low"},
		{[]string{"--kind", "needs", "--title", "x", "--link", "https://example.com"}, "LABEL=URL"},
		{[]string{"--kind", "needs", "--title", "x", "--link", "run=javascript:alert(1)"}, "http or https"},
		{[]string{"--kind", "needs", "--title", "x", "--id", "two words"}, "space"},
		{[]string{"--kind", "needs", "--title", "x", "--id", "-x"}, "starts with -"},
		{[]string{"--kind", "needs", "--title", "x", "--id", "session:w"}, "running items"},
		{[]string{"--kind", "needs", "--title", "x", "--id", "task:w/bg1"}, "running items"},
		{[]string{"--kind", "needs", "--title", "x", "extra"}, "no arguments"},
	} {
		code, _, errOut := momentum(append([]string{"note", "add"}, c.args...)...)
		if code != 2 || !strings.Contains(errOut, c.says) {
			t.Errorf("%v: exit %d, %q; want 2 and %q", c.args, code, errOut, c.says)
		}
	}
	if code, out, _ := momentum("note", "list"); code != 0 || out != "" {
		t.Fatalf("a refused note was stored: %q", out)
	}
	if code, _, _ := momentum("note"); code != 2 {
		t.Fatalf("note alone: exit %d", code)
	}
	if code, _, _ := momentum("note", "done"); code != 2 {
		t.Fatalf("done without an id: exit %d", code)
	}
}

// in_report says whether the report shows a note: one past the 20 of its section is counted, not shown. note done
// says whether the note it took was in the report.
func TestNoteListSaysWhatTheReportShows(t *testing.T) {
	t.Setenv("MOMENTUM_HOME", t.TempDir())
	t.Setenv("MOMENTUM_CONFIG", t.TempDir())
	now := time.Now()
	var ns []store.Note
	for i := range 25 {
		ns = append(ns, store.Note{ID: fmt.Sprintf("ask-%02d", i), Kind: store.NoteNeeds, Title: "Question?", At: now.Add(time.Duration(i-30) * time.Minute)})
	}
	ns = append(ns, store.Note{ID: "dec-old", Kind: store.NoteDecided, Title: "Kept the cache", At: now.Add(-13 * time.Hour)})
	putNotes(t, ns...)
	code, out, _ := momentum("note", "list", "--json")
	shown := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		shown[m["id"].(string)] = m["in_report"].(bool)
	}
	count := 0
	for _, v := range shown {
		if v {
			count++
		}
	}
	if code != 0 || len(shown) != 26 || count != 20 || shown["ask-00"] || shown["ask-04"] || !shown["ask-05"] || shown["dec-old"] {
		t.Fatalf("in_report: exit %d, %d of %d shown: %v", code, count, len(shown), shown)
	}
	if _, out, _ := momentum("note", "list"); !strings.Contains(out, "ask-00     needs ") || !strings.Contains(out, "[counted, past the 20 the report shows]") ||
		!strings.Contains(out, "[older than the report's 12 hours]") {
		t.Fatalf("list:\n%s", out)
	}
	if code, out, _ := momentum("note", "done", "dec-old"); code != 0 || !strings.Contains(out, "it was not in the report") {
		t.Fatalf("done of a note past the window: exit %d %q", code, out)
	}
	if code, out, _ := momentum("note", "done", "ask-24", "--event", recordNoteChoice(t, "ask-24")); code != 0 || !strings.Contains(out, "done, out of the report") {
		t.Fatalf("done: exit %d %q", code, out)
	}
}
