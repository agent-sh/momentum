package detect

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"github.com/agent-sh/momentum/internal/store"
	"github.com/agent-sh/momentum/internal/supervise"
)

var t0 = time.Date(2026, 3, 2, 10, 0, 0, 0, time.Local)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func put(t *testing.T, st *store.Store, evs ...store.Event) {
	t.Helper()
	if _, err := st.Put(context.Background(), evs); err != nil {
		t.Fatal(err)
	}
}

var seq int

// ev is a synthetic event of Claude Code's; its key is new each time.
func ev(source, session, kind string, actor store.Actor, tool, summary, meta string, at time.Time) store.Event {
	seq++
	return store.Event{Source: source, SourceKey: fmt.Sprintf("%s@%06d", session, seq), TS: at, Session: session, Harness: "claude",
		Actor: actor, Kind: kind, Tool: tool, Summary: summary, Meta: meta}
}

func toolError(session, tool, text string, at time.Time) store.Event {
	return ev(store.Transcripts, session, "tool_result", store.ActorTool, tool, text, `{"is_error":true,"tool_id":"x"}`, at)
}

// call and result are a tool call and its failed result, by the call's id.
func call(session, tool, id, input string, at time.Time) store.Event {
	return ev(store.Transcripts, session, "tool_call", store.ActorAgent, tool, input, fmt.Sprintf(`{"tool_id":%q}`, id), at)
}

func result(session, tool, id, text string, at time.Time) store.Event {
	return ev(store.Transcripts, session, "tool_result", store.ActorTool, tool, text, fmt.Sprintf(`{"is_error":true,"tool_id":%q}`, id), at)
}

func week() Window { return Window{Since: t0.Add(-24 * time.Hour), Until: t0.Add(6 * 24 * time.Hour)} }

func signatures(fs []store.Finding) []string {
	var out []string
	for _, f := range fs {
		out = append(out, fmt.Sprintf("%s %d", f.Signature, len(f.Evidence)))
	}
	return out
}

// Two sightings of one failure share a key: what varies between them (a path, a file's name, a quoted value, an
// address, a number, an id) is taken out, and so is the punctuation that ends it.
func TestNormKeysTwoSightingsAlike(t *testing.T) {
	for _, pair := range [][2]string{
		{"a match on 'dbtest.py' takes the shell too (pid 4312) in /home/u/x/run.sh at 0x7f3a2c1b.",
			"a match on 'bench.sh 12' takes the shell too (pid 77) in ~/y/z.py at 0x11aa22bb"},
		{"Error: can't open 'config.yaml'", "Error: can't open 'data.json'"},
		{"request req_011CUjQ9xYzAbC failed", "request req_9ZZqT7mmK2pL failed"},
		{"open internal/detect/testdata/a.json: permission denied", "open cmd/x/b.json: permission denied"},
		{"fatal: bad object 3f1c9e2", "fatal: bad object 9ab04de"},
		{"cat: notes.txt: No such file or directory", "cat: run-2.log: No such file or directory"},
		{"deploy@build-a.example: Permission denied (publickey)", "git@forge.example.org: Permission denied (publickey)"},
		{"cat: .venv/bin/activate: No such file or directory", "cat: venv/bin/activate: No such file or directory"},
		{"cat: ./venv/bin/activate: No such file or directory", "cat: .config/app/settings.toml: No such file or directory"},
		{"ls: cannot access ‘build’: No such file or directory", "ls: cannot access 'build': No such file or directory"},
		{"ls: cannot access “build”: No such file or directory", "ls: cannot access `build': No such file or directory"},
	} {
		if a, b := Norm(pair[0], 80), Norm(pair[1], 80); a != b {
			t.Errorf("%q and %q key apart: %q, %q", pair[0], pair[1], a, b)
		}
	}
	if got := Norm("a match on 'dbtest.py' takes the shell too (pid 4312) in /home/u/x/run.sh at 0x7f3a2c1b.", 80); got != "a match on Q takes the shell too (pid N) in P at H" {
		t.Errorf("norm %q", got)
	}
	if got := Norm("Error: can't open 'config.yaml'", 80); got != "error: can't open Q" {
		t.Errorf("an apostrophe in a word: %q", got)
	}
	if got := Norm("it's 2'x' and 'y'", 80); got != "it's N'x' and Q" {
		t.Errorf("a quote after a digit: %q", got)
	}
	if got := Norm("req xy12zw34 and xy12zw3 failed", 80); got != "req H and xyNzwN failed" {
		t.Errorf("an id of 8 and a word of 7: %q", got)
	}
	if got := Norm(strings.Repeat("word ", 40), 23); got != "word word word word" {
		t.Fatalf("cut %q", got)
	}
}

// A signature fits what the case store keeps: a key too long in bytes keeps its start and a short hash of the
// whole, so two long keys stay two.
func TestASignatureFitsTheStore(t *testing.T) {
	long := strings.Repeat("🟥", 90)
	a, b := signature("failures", "mcp:x:"+long), signature("failures", "mcp:x:"+long+"!")
	if len(a) > signatureMax || len(b) > signatureMax || a == b || !utf8.ValidString(a) {
		t.Fatalf("%d %d bytes, equal %v", len(a), len(b), a == b)
	}
	if s := signature("failures", "guard:x:short"); s != "failures/v2:guard:x:short" {
		t.Fatalf("a short key: %q", s)
	}
}

// A failure is keyed by where it came from and its words, as the store keeps a result: on one line. A hook's or a
// guard's refusal by the hook or guard; the harness's own refusal by the harness; an MCP server's, a Hermes or a
// Codex tool's error by the tool; a command's failure only by the message that holds a mark of the setup failing,
// once the harness's header is off it. The owner's no, a call cancelled beside another that failed, and a command
// whose output shows the work failing are no setup's failure. The guards, hooks and servers here are made up.
func TestAFailureIsKeyedByItsOriginAndWords(t *testing.T) {
	for _, c := range []struct{ harness, tool, text, want string }{
		{"claude", "Bash", "<tool_use_error>fence-guard: a retry loop with no bound: give it a limit and a way out",
			"guard:fence-guard:a retry loop with no bound: give it a limit and a way out"},
		{"claude", "Bash", "<tool_use_error>load-gate: held `make check`: the box is full, 31 jobs (limit 30).",
			"guard:load-gate:held Q: the box is full, N jobs (limit N)"},
		// a hook's deny names its guard in lower case; Claude Code's own messages there open with a capital
		{"claude", "Write", "<tool_use_error>ledger: this note names no source", "guard:ledger:this note names no source"},
		{"claude", "Write", "ledger: this note names no source", "tool:write:ledger: this note names no source"},
		{"claude", "Grep", "<tool_use_error>Error: No such tool available: Grep", "tool:grep:error: no such tool available: grep"},
		{"claude", "Write", "Held for the owner's review as item 7 by the ledger: it waits", "guard:ledger:held for the owner's review as item N by the ledger"},
		// a hook by the name its message opens with, the command in Claude Code's brackets, or none
		{"claude", "Bash", "PreToolUse:Bash hook error: deep-scan guard: `find /` reads every disk",
			"guard:deep-scan-guard:Q reads every disk"},
		{"claude", "Bash", "PreToolUse:Bash hook error: keeper-check: step B is not recorded: record it first", "guard:keeper-check:step b is not recorded: record it first"},
		{"claude", "Write", "PreToolUse:Write hook error: keeper-check: step B is not recorded: record it first", "guard:keeper-check:step b is not recorded: record it first"},
		{"claude", "Edit", "PreToolUse:Edit hook error: [~/.claude/hooks/fence.sh]: the edit touches a lock", "guard:fence:the edit touches a lock"},
		{"claude", "Edit", "PreToolUse:Edit hook error: Blocked by policy", "guard:hook:blocked by policy"},
		{"claude", "Bash", "PreToolUse:Bash hook error: Error: the command touches main", "guard:hook:error: the command touches main"},
		{"claude", "Bash", "PreToolUse:Bash hook error: Command blocked: the command touches main", "guard:hook:command blocked: the command touches main"},
		{"claude", "Bash", "PreToolUse:Bash hook error: the command was blocked: it touches main", "guard:hook:the command was blocked: it touches main"},
		// a REPL script's inner call: Claude Code puts "Permission denied for TOOL: " before the hook's deny
		{"claude", "Bash", "Permission denied for Bash: PreToolUse:Bash hook error: deep-scan guard: `find /` reads every disk",
			"guard:deep-scan-guard:Q reads every disk"},
		{"claude", "Bash", "Permission denied for Bash: PreToolUse:Bash hook error: the stop rule held this command once, before it ran.\n- a past note",
			"guard:hook:the stop rule held this command once, before it ran"},
		// and Claude Code's own safety check behind the same words: the harness's refusal, not a command's error
		{"claude", "Bash", "Permission denied for Bash: Permission for this command was denied by a built-in Claude Code safety check, not by the user. The check stops removals of a workspace directory. What was flagged: Dangerous rmdir operation detected: '/w/a'",
			"harness:claude:permission for this command was denied by a built-in claude code safety check,"},
		// words after it that are no refusal stay a command's error, and a script that is not executable stays one
		{"claude", "Bash", "Permission denied for Bash: open /w/a/run.sh", "exec:permission denied"},
		{"claude", "Bash", "Exit code 126 /bin/bash: line 2: ./x.sh: Permission denied", "exec:permission denied"},
		// the harness's own refusals, by their kind
		{"claude", "Bash", "This agent is isolated in the worktree /w/a, but this command names git in a form too complex",
			"harness:claude:this agent is isolated in the worktree P, but this command names git in a form"},
		{"claude", "Bash", "Permission to use Bash with command rm -rf build has been denied.", "harness:claude:permission to use bash with command rm has been denied"},
		{"claude", "Edit", "Permission to use Edit has been denied because Claude Code is running in don't ask mode. Ask first.",
			"harness:claude:permission to use edit has been denied because claude code is running in don't"},
		{"claude", "Bash", "Blocked: sleep 30 followed by: cat /x/y.log", "harness:claude:blocked: sleep N followed by"},
		{"claude", "Bash", "Permission for this action was denied by the Claude Code auto mode classifier. Reason: it deletes a tree",
			"harness:claude:permission for this action was denied by the claude code auto mode classifier"},
		{"claude", "Bash", "This action was denied by the Claude Code auto mode classifier. Reason: it deletes a tree",
			"harness:claude:this action was denied by the claude code auto mode classifier"},
		{"claude", "Bash", "Permission to use Bash with command cd /srv/app && git push origin main has been denied.", "harness:claude:permission to use bash with command git has been denied"},
		{"claude", "Bash", "Permission to use Bash with command timeout 60 /usr/bin/curl -s x has been denied.", "harness:claude:permission to use bash with command curl has been denied"},
		{"claude", "mcp__web-tools__fetch", "tool failed: spawn failed for /usr/bin/x: spawn /usr/bin/x ENOENT",
			"mcp:web-tools:tool failed: spawn failed for P: spawn P enoent"},
		// An MCP server's error that opens with a markdown heading. The sources read past the heading before they
		// fold a result onto one line (their own tests); one kept with its lines inside a JSON reply is read past
		// it here, and a heading alone is kept.
		{"claude", "mcp__page-tools__click", `{"error":"### Error\nTimeoutError: locator.click: Timeout 30000ms exceeded.\nCall log:"}`,
			"mcp:page-tools:timeouterror: locator.click: timeout Nms exceeded"},
		{"claude", "mcp__page-tools__click", `{"status":"error","message":"## Result\n\n### Error\n\nError: strict mode violation"}`,
			"mcp:page-tools:error: strict mode violation"},
		{"claude", "mcp__page-tools__click", "### Error", "mcp:page-tools:### error"},
		// a fetch that got no response is keyed by its URL's host, lower case, its port and user info off; a URL with
		// no host keeps the words
		{"claude", "mcp__web-tools__fetch", "error: error sending request for url (https://site-a.example/page)", "host:mcp-web-tools-fetch:site-a.example"},
		{"claude", "mcp__web-tools__fetch", "error: error sending request for url (https://site-a.example/other?q=1): operation timed out",
			"host:mcp-web-tools-fetch:site-a.example"},
		{"claude", "mcp__web-tools__fetch", "error: error sending request for url (https://user:pw@Site-B.Example:8443/x)", "host:mcp-web-tools-fetch:site-b.example"},
		{"kimi", "FetchURL", "Failed to fetch URL due to network error: https://api.site-c.example/x/1. Failed to extract meaningful content from the page.",
			"host:fetchurl:api.site-c.example"},
		{"claude", "mcp__web-tools__fetch", "error: error sending request for url (https://%zz/page)", "mcp:web-tools:error: error sending request for url (U"},
		{"claude", "mcp__web-tools__fetch", "error: error sending request for url (https:///page)", "mcp:web-tools:error: error sending request for url (U"},
		// Hermes: a tool's error, a guard inside one, a command that exits otherwise than 0, code that failed
		{"hermes", "write_file", `{"error": "BLOCKED: write to protected agent-instruction file(s) (AGENTS.md) approval prompt timed out."}`,
			"tool:write-file:blocked: write to protected agent-instruction file(s) (P) approval prompt timed"},
		{"hermes", "terminal", `{"output": "", "exit_code": -1, "error": "fence-guard: the command waits on nothing"}`, "guard:fence-guard:the command waits on nothing"},
		{"hermes", "terminal", `{"output": "== x: usage: fake-repo-check [-h] --repo REPO", "exit_code": 2, "error": null}`, "exec:usage: fake-repo-check"},
		{"claude", "Bash", "Exit code 2 usage: /opt/tools/bin/x-tool [-h] --repo REPO", "exec:usage: x-tool"},
		{"hermes", "terminal", `{"output": "ls: cannot access 'x': No such file or directory", "exit_code": 0, "error": null}`, ""},
		{"hermes", "terminal", `{"output": "cat: a.txt: No such file or directory and more output past the store's cut`, "miss:exec:a.txt"},
		{"hermes", "execute_code", "ModuleNotFoundError: No module named 'yaml'", "module:yaml"},
		// Python's missing module is keyed by its top-level package; a name that is no identifier keeps the words
		{"hermes", "execute_code", "ModuleNotFoundError: No module named 'yaml.nodes'", "module:yaml"},
		{"hermes", "execute_code", "ModuleNotFoundError: No module named 'yaml.nodes'; 'yaml' is not a package", "module:yaml"},
		{"hermes", "execute_code", "/usr/bin/python3: No module named yaml", "module:yaml"},
		{"hermes", "execute_code", "/usr/bin/python3: No module named yaml.__main__; 'yaml' is a package and cannot be directly executed", "module:yaml"},
		{"hermes", "execute_code", "ModuleNotFoundError: No module named 'torch'", "module:torch"},
		{"hermes", "execute_code", "ModuleNotFoundError: No module named 'my-pkg'", "exec:modulenotfounderror: no module named"},
		{"hermes", "execute_code", "/usr/bin/python3: No module named my-pkg", "exec:no module named"},
		{"hermes", "execute_code", `{"status": "error", "output": "Traceback (most recent call last):\n  File \"x.py\", line 3, in <module>\nModuleNotFoundError: No module named 'yaml'"}`,
			"module:yaml"},
		// a provider's quota that ran out is no failure, in a tool's error, a result the store cut, a command's message;
		// a capacity or rate limit still is
		{"hermes", "x_search", `{"success": false, "provider": "xai", "tool": "x_search", "error": "personal-team-blocked:spending-limit: You have run out of credits or need a Grok subscription. Add credits at https://x.test/usage.", "error_type": "HTTPError"}`, ""},
		{"hermes", "x_search", `{"success": false, "provider": "xai", "tool": "x_search", "error": "personal-team-blocked:spending-limit: You have run out of credits.", "error_ty`, ""},
		{"hermes", "terminal", `{"output": "RuntimeError: HTTP 402: {\"code\":\"personal-team-blocked:spending-limit\",\"error\":\"You have run out of credits\"}", "exit_code": 1}`, ""},
		{"hermes", "x_search", `{"success": false, "provider": "xai", "tool": "x_search", "error": "resource-exhausted: The model is currently at capacity due to high demand. Please try again in a few minutes.", "error_type": "HTTPError"}`,
			"tool:x-search:resource-exhausted: the model is currently at capacity due to high demand"},
		{"hermes", "terminal", `{"output": "RuntimeError: HTTP 429: {\"code\":\"resource-exhausted\",\"error\":\"The model is currently at capacity\"}", "exit_code": 1}`, "exec:runtimeerror: http 429: {Q:Q"},
		// a stop of a task that already ended is no failure, whatever its status; an unknown task still is
		{"claude", "TaskStop", "<tool_use_error>Task bx7k2q9 is not running (status: completed)</tool_use_error>", ""},
		{"claude", "TaskStop", "<tool_use_error>Task bx7k2q9 is not running (status: failed)</tool_use_error>", ""},
		{"claude", "KillShell", "Task bx7k2q9 is not running (status: killed)", ""},
		{"claude", "TaskStop", "<tool_use_error>No task found with ID: bx7k2q9. Running background agents: none</tool_use_error>",
			"tool:taskstop:no task found with id: bxNkNqN"},
		// agent-chrome-bridge's call on a tab that already closed is no failure; its other errors still are
		{"claude", "mcp__agent-chrome-bridge__chrome_navigate", "No tab with id: 123456789.", ""},
		{"claude", "mcp__agent-chrome-bridge__chrome_close_tab", "Error: No tab with id: 123456789.", ""},
		{"claude", "mcp__agent-chrome-bridge__chrome_new_tab", "Chrome bridge extension is not connected", "mcp:agent-chrome-bridge:chrome bridge extension is not connected"},
		// Hermes' terminal redirecting a foreground '&' to background=true is no failure, whole or cut by the store;
		// its other errors still are
		{"hermes", "terminal", `{"output": "", "exit_code": -1, "error": "Foreground command uses '&' backgrounding. Re-send WITHOUT the '&' as terminal(command=\"<cmd>\", background=true) — add notify_on_complete=true for bounded jobs — then run health checks and tests in follow-up terminal calls.", "status": "error"}`, ""},
		{"hermes", "terminal", `{"output": "", "exit_code": -1, "error": "Foreground command uses '&' backgrounding. Re-send WITHOUT the '&' as terminal(command=\"<cmd>\", background=true) — add notify_on_co`, ""},
		{"hermes", "terminal", `{"output": "", "exit_code": -1, "error": "Foreground command uses '&' backgrounding and more words", "status": "error"}`,
			"tool:terminal:foreground command uses Q backgrounding and more words"},
		// the REPL's bare ShellError is no failure of its own: the inner Bash call it rethrows keeps its key; a ShellError
		// with words of its own still is one
		{"claude", "REPL", "ShellError: Command failed with exit code 128:", ""},
		{"claude", "REPL", "ShellError: Command failed with exit code 2:", ""},
		{"claude", "Bash", "Exit code 1 cat: /w/a.txt: No such file or directory", "miss:exec:/w/a.txt"},
		{"claude", "REPL", "ShellError: [still running] The command did not finish within its 600s timeout.",
			"tool:repl:shellerror: [still running] the command did not finish within its Ns timeout"},
		// Claude Code's result for a REPL job the agent aborted is no failure; a REPL script's own error still is,
		// and so is another tool's interruption
		{"claude", "REPL", "Interrupted", ""},
		{"claude", "REPL", "<tool_use_error>Interrupted</tool_use_error>", ""},
		{"claude", "REPL", "TypeError: x is not a function", "tool:repl:typeerror: x is not a function"},
		{"claude", "REPL", "Interrupted while waiting for x", "tool:repl:interrupted while waiting for x"},
		{"claude", "Agent", "Interrupted", "tool:agent:interrupted"},
		// a REPL script that failed to parse is the agent's own mistake, which the REPL refused and explained; a
		// script that ran and threw still is a failure
		{"claude", "REPL", "Syntax error, so nothing ran", ""},
		{"claude", "REPL", "<tool_use_error>Syntax error, so nothing ran</tool_use_error>", ""},
		{"claude", "REPL", `The script did not run: it failed to parse at line 7:27 Expected ")" but found "each"`, ""},
		{"claude", "REPL", "Nothing ran: it would overwrite a name that is already taken here", "tool:repl:nothing ran: it would overwrite a name that is already taken here"},
		// a REPL script's write the rulebook reviewer held is no failure; the REPL's other errors still are
		{"claude", "REPL", "Error: write /h/u/.claude/projects/p/memory/note.md: rulebook: a reviewer checked this memory note against the conversation and could not confirm it (round 1): The quote widens the scope.", ""},
		{"claude", "REPL", "Error: write /h/u/.claude/projects/p/memory/note.md: rulebook: a reviewer checked this memory note against the conversation and could not confirm it (round 2): It calls a choice a ruling.", ""},
		{"claude", "REPL", "Error: write /h/u/a.txt: EACCES: permission denied", "tool:repl:error: write P: eacces: permission denied"},
		{"claude", "REPL", "<tool_use_error>ShellError: Command failed with exit code 2:</tool_use_error>", ""},
		{"claude", "REPL", "Error: write /work/two words/note: rulebook: a reviewer checked this memory note against the conversation and found it wrong (round 2)", ""},
		{"claude", "REPL", "Error: write /work/two words/note: rulebook: a reviewer checked this memory note against the conversation and could not confirm it (round 2)", ""},
		// Claude Code's REPL notice that a command outran its timeout and runs on in the background is no failure;
		// a REPL script's own error still is
		{"claude", "REPL", "ShellError: [still running] The command did not finish within its 600s timeout. It was NOT killed: it continues as background task bx7k2q9, and its output streams to /x/tasks/bx7k2q9.output.", ""},
		{"claude", "REPL", "ShellError: [still running] The command did not finish within its 300s timeout. It was NOT killed: it continues as background task bx7k2q9.", ""},
		{"claude", "REPL", "ShellError: exit 1: boom", "tool:repl:shellerror: exit N: boom"},
		{"claude", "REPL", "ShellError: [still running] The user moved the command to the background. It was NOT killed: it continues as background task bx7k2q9.",
			"tool:repl:shellerror: [still running] the user moved the command to the background"},
		// Codex: a script's error, its commands under either header, the stdin it writes
		{"codex", "exec", `Script failed Wall time 0.1 seconds Output: Script error: exec_command failed: CreateProcess { message: "Rejected(rm -f)" }`,
			"tool:exec:exec_command failed: createprocess { message: Q }"},
		{"codex", "exec_command", "Chunk ID: 7f3a2c Wall time: 0.0521 seconds Process exited with code 127 Original token count: 12 Output: bash: line 1: rg: command not found",
			"exec:rg: command not found"},
		{"codex", "exec_command", "Chunk ID: 9b1e44 Wall time: 1.2034 seconds Process exited with code 1 Original token count: 30 Output: fatal: unable to access 'https://x/y.git/': Could not resolve host: x",
			"exec:fatal: unable to access Q: could not resolve host: x"},
		{"codex", "shell", "Exit code: 1 Wall time: 0.2 seconds Output: connection refused", "exec:connection refused"},
		{"codex", "exec_command", "Chunk ID: 1a Wall time: 0.1 seconds Process exited with code 1 Original token count: 3 Output: connection refused", "exec:connection refused"},
		{"pi", "bash_output", "ls: cannot access '/w/a.txt': No such file or directory", "miss:exec:/w/a.txt"},
		{"codex", "write_stdin", "Chunk ID: 1a Wall time: 1.0 seconds Process exited with code 1 Original token count: 3 Output: cat: a.txt: No such file or directory",
			"miss:exec:a.txt"},
		{"codex", "exec_command", "bash: rgg: command not found", "exec:rgg: command not found"},
		{"codex", "write_stdin", "cat: a.txt: No such file or directory", "miss:exec:a.txt"},
		{"claude", "Bash", "bash: rgg: command not found", "exec:rgg: command not found"},
		{"codex", "local_shell", "bash: rgg: command not found", "exec:rgg: command not found"},
		{"hermes", "terminal", "bash: rgg: command not found", "exec:rgg: command not found"},
		// pi's shell, whose results have no header
		{"pi", "bash", "--- FAIL: TestX (0.00s) x_test.go:9: got 1, want 2 FAIL", ""},
		{"pi", "bash", "ls: cannot access '/w/a.txt': No such file or directory", "miss:exec:/w/a.txt"},
		// Claude Code's commands, its header off
		{"claude", "Bash", "Exit code 2 ls: cannot access '/w/a.txt': No such file or directory", "miss:exec:/w/a.txt"},
		{"claude", "Bash", "Exit code 7 connection refused", "exec:connection refused"},
		{"claude", "Bash", "Exit code 1 tail: option used in invalid context -- 2", "exec:tail: option used in invalid context"},
		{"claude", "Bash", "Exit code 1 === RUN TestX --- PASS (0.00s) dial tcp: connection refused", "exec:tcp: connection refused"},
		{"claude", "Bash", "Exit code 1 cat: /x/y.txt: No such file or directory", "miss:exec:/x/y.txt"},
		{"claude", "Bash", "Exit code 128 fatal: Unable to create '/r/.git/index.lock': File exists.", "exec:fatal: unable to create Q: file exists"},
		// Node's error code and its message, a mark in a quoted value, a usage line in colour and none
		{"claude", "Bash", "Exit code 1 Error: ENOENT: no such file or directory, open '/srv/app/a.json'", "miss:exec:/srv/app/a.json"},
		{"claude", "Bash", "Exit code 2 grep: '/w/connection refused': No such file or directory", "miss:exec:/w/connection refused"},
		{"claude", "Bash", "Exit code 1 Traceback (most recent call last): File \"x.py\", line 9, in <module> if \"no module named\" in err: raise", ""},
		// a word's apostrophe opens no quoted value, but a string's prefix does
		{"claude", "Bash", "Exit code 1 x: can't open cfg: Permission denied x: can't bind :80: Address already in use", "exec:cfg: permission denied"},
		{"claude", "Bash", "Exit code 1 your project's requirements are unsatisfiable. Traceback (most recent call last): ModuleNotFoundError: No module named 'torch'",
			"module:torch"},
		{"claude", "Bash", "Exit code 1 475- f'got {name!r}' Traceback (most recent call last): ModuleNotFoundError: No module named 'xllm'", "module:xllm"},
		{"claude", "Bash", "Exit code 2 usage: \x1b[1mx-tool\x1b[0m [-h] --repo REPO", "exec:usage: x-tool"},
		{"claude", "Bash", "Exit code 1 CPU usage: 12.5% memory usage: 40% check failed", ""},
		{"claude", "Bash", "Exit code 1 httpx.ConnectError: [Errno -3] Temporary failure in name resolution", "exec:httpx.connecterror: [errno -N] temporary failure in name resolution"},
		{"claude", "Bash", "Exit code 1 9lives: connection refused", "exec:connection refused"},
		{"claude", "Bash", "Exit code 1 x:y connection refused", "exec:connection refused"},
		{"claude", "Bash", "Exit code 1 x: failed(connection refused)", "exec:x: failed(connection refused"},
		{"claude", "Bash", "Exit code 127 zsh: command not found: rgg.", "exec:zsh: command not found: rgg"},
		{"claude", "Bash", "Exit code 127 zsh: command not found: " + strings.Repeat("x", 45), "exec:zsh: command not found: " + strings.Repeat("x", 40)},
		// a read that found no file, its call unknown: no path to key it by (TestANotFoundReadIsKeyedByThePathItMissed)
		{"claude", "Read", "File does not exist. Note: your current working directory is /home/u.", ""},
		{"claude", "Bash", "<tool_use_error>Cancelled: parallel tool call Bash(go test) errored", ""},
		{"claude", "Edit", "<tool_use_error>Cancelled: parallel tool call Bash(go test) errored", ""},
		{"claude", "Bash", "The user doesn't want to take this action right now. STOP what you are doing", ""},
		{"claude", "Edit", "The user doesn't want to take this action right now. STOP what you are doing", ""},
		{"claude", "Edit", "The user doesn't want to proceed with this tool use. The tool use was rejected (eg. if it was a file edit, the new_string was NOT written to the file).", ""},
		{"claude", "mcp__x__y", "The user doesn't want to proceed with this tool use. The tool use was rejected.", ""},
		{"claude", "Bash", "Permission for this tool use was denied. The tool use was rejected (eg. if it was a file edit, the new_string was NOT written to the file). The user said: not now", ""},
	} {
		k, ok := FailureOf(c.harness, c.tool, c.text, "")
		got := ""
		if ok {
			got = k.String()
		}
		if got != c.want {
			t.Errorf("%s %s %q:\n got %q\nwant %q", c.harness, c.tool, c.text, got, c.want)
		}
	}
}

// A failed command is keyed by the message that holds its mark, whatever surrounds it: a long path or a short one,
// what the output printed before the message and after the mark. The message starts at the name of the program
// the call ran (curl's and psql's messages hold more words that end in a colon), else at the name closest before
// the mark, and ends at the mark with the word after its colon; two programs' messages key apart.
func TestACommandsFailureIsKeyedByItsMessage(t *testing.T) {
	ls := "Exit code 2 ls: cannot access '/w/a.txt': No such file or directory"
	for _, set := range []struct {
		call, want string
		outs       []string
	}{
		{`{"command":"ls -la /w/a.txt"}`, "miss:exec:/w/a.txt", []string{ls,
			ls + " ls: cannot access '/w/b.txt': No such file or directory", ls + " /home/u/x",
			"Exit code 2 building x step 3: done ls: cannot access '/w/a.txt': No such file or directory"}},
		{`{"command":"nl a.txt"}`, "exec:nl: P: no such file or directory", []string{"Exit code 1 nl: a.txt: No such file or directory",
			"Exit code 1 nl: /home/u/projects/some-project/a-long-directory-name/sub/file.txt: No such file or directory"}},
		{`{"command":"python3 run.py"}`, "miss:exec:/w/config", []string{
			"Exit code 1 FileNotFoundError: [Errno 2] No such file or directory: '/w/config'",
			"Exit code 1 Traceback (most recent call last): File \"run.py\", line 3, in <module> open('/w/config') FileNotFoundError: [Errno 2] No such file or directory: '/w/config'"}},
		{`{"command":"curl -s http://localhost:8080/health"}`, "exec:curl: (N) failed to connect to localhost port N after N ms: connection refused", []string{
			"Exit code 7 curl: (7) Failed to connect to localhost port 8080 after 0 ms: Connection refused",
			"Exit code 7 curl: (7) Failed to connect to localhost port 9090 after 2 ms: Connection refused"}},
		{`{"command":"cd /x && psql -h localhost -c 'select 1'"}`, "exec:psql: error: connection to server at Q (N), port N failed: connection refused", []string{
			`Exit code 2 psql: error: connection to server at "localhost" (127.0.0.1), port 5432 failed: Connection refused`}},
		{`{"command":"go run ./cmd/server"}`, "exec:connect: connection refused", []string{
			"Exit code 1 dial tcp 127.0.0.1:5432: connect: connection refused",
			"Exit code 1 2026/03/02 10:00:00 dial tcp [::1]:5432: connect: connection refused"}},
		{`{"command":"git push"}`, "exec:permission denied", []string{
			"Exit code 128 git@github.com: Permission denied (publickey). fatal: Could not read from remote repository."}},
		{`{"command":"rgg x"}`, "exec:rgg: command not found", []string{"Exit code 127 /bin/bash: line 1: rgg: command not found"}},
		{`{"command":"rgg x"}`, "exec:zsh: command not found: rgg", []string{"Exit code 127 zsh: command not found: rgg"}},
		{`{"command":"poll-ready --file x && nl x"}`, "exec:nl: P: no such file or directory", []string{
			"Exit code 1 poll-ready: done after 3s nl: x/y: No such file or directory", "Exit code 1 nl: x/z: No such file or directory"}},
		// a program's name past the reach or a sentence's end opens another message; with no name, three words
		{`{"command":"ls x"}`, "exec:x: no such file or directory", []string{
			"Exit code 2 ls: " + strings.Repeat("word ", 25) + "x: No such file or directory", "Exit code 2 ls: done. x: No such file or directory"}},
		{`{"command":"run"}`, "exec:connection refused", []string{"Exit code 1 a b c d e connection refused", "Exit code 1 ok connection refused",
			"Exit code 1 x: " + strings.Repeat("word ", 25) + "connection refused"}},
		{`{"command":"ls x"}`, "exec:x: no such file or directory", []string{"Exit code 2 ls: done; x: No such file or directory",
			"Exit code 2 ls: done! x: No such file or directory", "Exit code 2 ls: done? x: No such file or directory"}},
		{`{"command":"poll-ready --file x; python3 run.py"}`, "module:yaml", []string{
			"Exit code 1 poll-ready: gave up after 60s ModuleNotFoundError: No module named 'yaml'", "Exit code 1 ModuleNotFoundError: No module named 'yaml'"}},
		{`{"command":"run"}`, "exec:sh: N: rgg: not found", []string{"Exit code 127 sh: 1: rgg: not found", "Exit code 127 sh: 7: rgg: not found"}},
	} {
		for _, out := range set.outs {
			k, ok := FailureOf("claude", "Bash", out, set.call)
			if !ok || k.String() != set.want {
				t.Errorf("%q after %s:\n got %q %v\nwant %q", out, set.call, k.String(), ok, set.want)
			}
		}
	}
	// without the call, a name in the output does not open the message: curl's is keyed by its last context
	if k, _ := FailureOf("claude", "Bash", "Exit code 7 curl: (7) Failed to connect to localhost port 8080 after 0 ms: Connection refused", ""); k.String() != "exec:ms: connection refused" {
		t.Errorf("curl's without its call: %q", k.String())
	}
	for _, pair := range [][2]string{
		{"Exit code 1 nl: a.txt: No such file or directory", "Exit code 1 diff: a.txt: No such file or directory"},
		{"Exit code 1 gh: Not Found (HTTP 404)", "Exit code 1 gh: Not Found (HTTP 403)"},
	} {
		a, _ := FailureOf("claude", "Bash", pair[0], "")
		b, _ := FailureOf("claude", "Bash", pair[1], "")
		if a == b {
			t.Errorf("two failures share a key: %q", a.String())
		}
	}
	if k, _ := FailureOf("claude", "Bash", "Exit code 1 x: no such file or directory", ""); k.Title() != "A command keeps failing: x: no such file or directory" {
		t.Errorf("title %q", k.Title())
	}
	if k, _ := FailureOf("claude", "mcp__web-tools__fetch", "error: error sending request for url (https://site-a.example/page)", ""); k.Title() !=
		"The same host keeps failing to answer through mcp-web-tools-fetch: site-a.example" {
		t.Errorf("title %q", k.Title())
	}
}

// A fetch the site answered with a 404 or a 410 is no failure: the tool worked and the URL was wrong. Another status
// is keyed by it and the host of the URL the error or its call names; with no host, by its words.
func TestAFetchsAnsweredStatusIsKeyedByItsHost(t *testing.T) {
	for _, c := range []struct{ harness, tool, text, call, want string }{
		{"opencode", "webfetch", "StatusCode: non 2xx status code (404 GET https://site-a.example/x)", "", ""},
		{"opencode", "webfetch", "StatusCode: non 2xx status code (410 GET https://site-a.example/x)", "", ""},
		{"kimi", "FetchURL", "Failed to fetch URL. Status: 404. HTTP 404 Not Found", `{"url":"https://site-a.example/x"}`, ""},
		{"claude", "WebFetch", "The server returned HTTP 404 Not Found. The response body was not retrieved.", `{"url":"https://site-a.example/x","prompt":"p"}`, ""},
		{"hermes", "mcp_web_search_fetchWebContent", `{"error": "Failed to fetch web content: Request failed with status code 404"}`, `{"url":"https://site-a.example/x"}`, ""},
		{"claude", "mcp__web-tools__fetch", "error: HTTP status client error (404 Not Found) for url (https://site-a.example/page)", "", ""},
		{"claude", "WebFetch", "The server returned HTTP 404 Not Found.", "", ""},
		// another status, by the host its words name, else its call's
		{"opencode", "webfetch", "StatusCode: non 2xx status code (403 GET https://Site-A.example:8443/x/1)", "", "host:webfetch:403 site-a.example"},
		{"opencode", "webfetch", "StatusCode: non 2xx status code (429 GET https://site-b.example/api?q=1)", "", "host:webfetch:429 site-b.example"},
		{"kimi", "FetchURL", "Failed to fetch URL. Status: 403. HTTP 403 Forbidden", `{"url":"https://site-a.example/x"}`, "host:fetchurl:403 site-a.example"},
		{"kimi", "FetchURL", "Failed to fetch URL. Status: 520. HTTP 520 <none>", `{"url":"https://site-c.example/y"}`, "host:fetchurl:520 site-c.example"},
		{"claude", "WebFetch", "The server returned HTTP 403 Forbidden. The response body was not retrieved.", `{"url":"https://site-a.example/x","prompt":"p"}`,
			"host:webfetch:403 site-a.example"},
		{"claude", "mcp__web-tools__fetch", "error: PDF text extraction failed: HTTP 403 fetching the PDF", `{"url":"https://site-d.example/a.pdf"}`,
			"host:mcp-web-tools-fetch:403 site-d.example"},
		{"claude", "mcp__web-tools__fetch", "error: HTTP status server error (502 Bad Gateway) for url (https://site-a.example/page)", "",
			"host:mcp-web-tools-fetch:502 site-a.example"},
		// no host to key it by: the words
		{"kimi", "FetchURL", "Failed to fetch URL. Status: 403. HTTP 403 Forbidden", "", "tool:fetchurl:failed to fetch url. status: N. http N forbidden"},
		{"kimi", "FetchURL", "Failed to fetch URL. Status: 403. HTTP 403 Forbidden", `{"url":"https://site-a.example/a-long-pa`,
			"tool:fetchurl:failed to fetch url. status: N. http N forbidden"},
	} {
		k, ok := FailureOf(c.harness, c.tool, c.text, c.call)
		got := k.String()
		if !ok {
			got = ""
		}
		if got != c.want {
			t.Errorf("%s %s %q:\n got %q\nwant %q", c.harness, c.tool, c.text, got, c.want)
		}
	}
	if k, _ := FailureOf("kimi", "FetchURL", "Failed to fetch URL. Status: 403. HTTP 403 Forbidden", `{"url":"https://site-a.example/x"}`); k.Title() !=
		"The same host keeps answering with an error through fetchurl: 403 site-a.example" {
		t.Errorf("title %q", k.Title())
	}
}

// An HTTP status a command printed is keyed by what its call called: gh api by its method and endpoint, with its
// values and the repository masked, a URL client by the host. A call that does not show what keeps the words.
func TestAnHTTPStatusIsKeyedByWhatTheCallCalled(t *testing.T) {
	gh404 := `Exit code 1 {"message":"Not Found","status":"404"}gh: Not Found (HTTP 404)`
	for _, c := range []struct{ call, out, want string }{
		// two endpoints are two keys; one endpoint is one key whatever its ids, its repository or its query
		{`{"command":"gh api repos/acme/widgets/issues/12 --jq .title"}`, gh404, "http:gh-api:404 GET repos/*/*/issues/*"},
		{`{"command":"gh api repos/acme/gadgets/issues/977"}`, gh404, "http:gh-api:404 GET repos/*/*/issues/*"},
		{`{"command":"gh api /repos/{owner}/{repo}/issues/$N?per_page=5"}`, gh404, "http:gh-api:404 GET repos/*/*/issues/*"},
		{`{"command":"gh api repos/acme/widgets/branches/main/protection"}`, gh404, "http:gh-api:404 GET repos/*/*/branches/main/protection"},
		{`{"command":"gh api repos/acme/widgets/check-runs/4812/rerequest --method POST"}`, gh404, "http:gh-api:404 POST repos/*/*/check-runs/*/rerequest"},
		{`{"command":"gh api orgs/acme/teams//members"}`, gh404, "http:gh-api:404 GET orgs/*/teams/*/members"},
		// gh's method: POST with a parameter or a body and no method, else what -X names
		{`{"command":"gh api notifications --paginate -f all=true"}`, gh404, "http:gh-api:404 POST notifications"},
		{`{"command":"gh api repos/acme/widgets/rulesets --input rules.json"}`, gh404, "http:gh-api:404 POST repos/*/*/rulesets"},
		{`{"command":"gh api -X GET 'search/issues?q=x' -f q=y"}`, gh404, "http:gh-api:404 GET search/issues"},
		{`{"command":"gh api -XPATCH repos/acme/widgets/issues/comments/9 -F body=@b.md"}`, gh404, "http:gh-api:404 PATCH repos/*/*/issues/comments/*"},
		{`{"command":"cd /w && timeout 30 gh api repos/acme/widgets/pulls/3/comments --jq '.[] | {id: .id}' 2>&1 | head -5"}`, gh404,
			"http:gh-api:404 GET repos/*/*/pulls/*/comments"},
		// a URL client by its URL's host
		{`{"command":"curl -sf -o /dev/null -w 'HTTP %{http_code}\\n' https://Site-A.example:8443/x/1"}`,
			"Exit code 22 HTTP 404 curl: (22) The requested URL returned error: 404", "http:curl:404 site-a.example"},
		{`{"command":"wget -q https://site-b.example/a.tgz || echo HTTP 404"}`, "Exit code 8 HTTP 404", "http:wget:404 site-b.example"},
		// a call that does not show what was called keeps the words: none, two, or one with no target it shows
		{`{"command":"./fetch.sh"}`, gh404, "exec:http 404"},
		{"", "Exit code 1 gh: Not Found (HTTP 404)", "exec:gh: not found (http 404"},
		{`{"command":"gh pr view 3 && gh api repos/acme/widgets/pulls/3/comments"}`, gh404, "exec:http 404"},
		{`{"command":"gh api repos/acme/widgets/issues/1; gh api repos/acme/widgets/labels"}`, gh404, "exec:http 404"},
		{`{"command":"curl -s $URL"}`, "Exit code 1 HTTP 404", "exec:http 404"},
		{`{"command":"gh api --jq .x"}`, gh404, "exec:http 404"},
		{`{"command":"python3 - <<'PY'\nsubprocess.run(['gh', 'api', 'repos/acme/widgets'])\nPY"}`, gh404, "exec:http 404"},
	} {
		k, ok := FailureOf("claude", "Bash", c.out, c.call)
		if !ok || k.String() != c.want {
			t.Errorf("%s:\n got %q %v\nwant %q", c.call, k.String(), ok, c.want)
		}
	}
	if k, _ := FailureOf("claude", "Bash", gh404, `{"command":"gh api repos/acme/widgets/labels"}`); k.Title() !=
		"The same HTTP call keeps failing through gh-api: 404 GET repos/*/*/labels" {
		t.Errorf("title %q", k.Title())
	}
}

// Each mark of the setup failing keys a command's output; each mark of the work failing keeps one that also holds a
// setup's mark from being keyed.
func TestEveryMarkSaysWhoseFailureItIs(t *testing.T) {
	for _, out := range []string{
		"bash: x: command not found", "x: not found in PATH", "error: no such command: x", "cat: y: No such file or directory", "sh: 1: rgg: not found",
		"error: unknown option '--x'", "error: unknown flag: --x", "flag provided but not defined: -x", "error: unrecognized arguments: --x",
		"error: invalid choice: 'x'", "usage: x [-h]", "Error: accepts 1 arg(s), received 2", "Error: requires at least 1 arg(s), only received 0",
		"fatal: not a git repository", "open x: permission denied", "rm: x: Operation not permitted", "touch: x: Read-only file system",
		"write: No space left on device", "connect: connection reset by peer", "dial: connection timed out", "curl: (7) Couldn't connect to server",
		"curl: (6) Could not resolve host: x", "Temporary failure in name resolution", "ssh: x: Name or service not known",
		"bind: address already in use", "Error: connect ETIMEDOUT 10.0.0.1:443", "Error: getaddrinfo ENOTFOUND registry.example.org",
		"Error: connect ECONNREFUSED 127.0.0.1:80", "Error: read ECONNRESET", "getaddrinfo EAI_AGAIN x", "connect EHOSTUNREACH 10.0.0.9:22",
		"connect ENETUNREACH 10.0.0.9:22", "listen EADDRINUSE: :::3000", "fork: Cannot allocate memory", "fatal error: out of memory",
		"ModuleNotFoundError: No module named 'x'", "error obtaining VCS status: exit status 128", "API rate limit exceeded",
		"429 Too Many Requests", "gh: Not Found (HTTP 404)", "x509: certificate has expired", "certificate verify failed",
		"401 Unauthorized", "403 Forbidden", "authentication failed for x", "not logged in", "token expired", "tail: option used in invalid context -- 2",
		"Error: cannot open display: :0", "spawn x ENOENT", "error: spawn failed", "mkdir: x: File exists", "Error: database is locked",
		"E: Could not get lock /var/lib/dpkg/lock", "error: could not lock config file x", "could not acquire the lease",
		"Resource temporarily unavailable", "lock on x held by pid 12",
	} {
		if _, ok := FailureOf("claude", "Bash", "Exit code 1 "+out, ""); !ok {
			t.Errorf("no key: %q", out)
		}
	}
	for _, out := range []string{
		"--- FAIL: TestDial (0.00s) dial: connection refused",
		"FAIL src/a.test.ts ● reads › open x: no such file or directory",
		"ok a 0.1s FAIL example.com/x 0.02s connection refused",
		"panic: test timed out after 10m0s running tests: TestBig (10m0s) connection refused",
		"thread 'tests::reads' panicked at 'called `Result::unwrap()` on an `Err` value: Os { code: 2, kind: NotFound, message: \"No such file or directory\" }', src/lib.rs:10:5",
		"./x.go:12:3: undefined: thing no such file or directory",
		"error[E0425]: cannot find value `x` in this scope permission denied",
		"AssertionError: expected the file, got No such file or directory",
		"2 tests failed: connection refused",
		"==== 1 failed in 0.02s ==== connection refused",
		"FAILED tests/test_net.py::test_fetch - ConnectionRefusedError: [Errno 111] Connection refused",
		"Ran 1 test in 0.001s FAILED (errors=1) FileNotFoundError: [Errno 2] No such file or directory: 'x'",
		"test x ... FAILED No such file or directory test result: FAILED. 1 passed; 1 failed; 0 ignored",
		"● reads › fails ENOENT: no such file or directory, open 'x'",
		"Tests: 1 failed, 1 total ENOENT: no such file or directory, open 'x'",
		"collected 3 items ===== FAILURES ===== ____ test_reads ____ FileNotFoundError: [Errno 2] No such file or directory: 'x'",
		"FAIL: test_reads (tests.test_io.TestIO) FileNotFoundError: [Errno 2] No such file or directory: 'x'",
		"0 passing (5ms) 1 failing 1) reads: Error: ENOENT: no such file or directory",
		"✖ reads a file (1.2ms) Error: ENOENT: no such file or directory",
		"lint error: unused variable x, no such file or directory",
	} {
		if k, ok := FailureOf("claude", "Bash", "Exit code 1 "+out, ""); ok {
			t.Errorf("the work failing keyed as the setup's: %q: %q", out, k.String())
		}
	}
	// a crash is neither's
	if k, ok := FailureOf("claude", "Bash", "Exit code 139 segmentation fault (core dumped)", ""); ok {
		t.Errorf("a crash keyed: %q", k.String())
	}
}

// The programs a call runs are the first words of its commands, past assignments and wrappers, by their base names;
// a here-document's text is no command, and a call cut short names what it holds.
func TestACallNamesItsPrograms(t *testing.T) {
	for in, want := range map[string]string{
		`{"command":"cd /x && FOO=1 nice -n 10 timeout 5m ./bin/run --flag | tee out; sudo -n rm -f y"}`:    "cd rm run tee",
		`{"cmd":"python3 - <<'EOF'\nimport os\nEOF"}`:                                                       "python3",
		`{"command":"systemd-run --user --scope -p CPUWeight=20 -- rg x $(git rev-parse --show-toplevel)"}`: "git rg",
		`{"command":"if [ -f x ]; then cat x; fi && env A=b /usr/bin/ls -l`:                                 "[ cat fi ls",
		`{"session_id":3,"chars":""}`:                                                                       "",
	} {
		var got []string
		for p := range callPrograms(in) {
			got = append(got, p)
		}
		slices.Sort(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %q, want %q", in, strings.Join(got, " "), want)
		}
	}
}

// A failure is a finding when it recurs: three sightings in two sessions in the window, each command keyed with the
// call it answers. The mistakes log's row of a failure the transcript holds in the same session, of the same tool,
// within 5 seconds, counts once whatever text each kept; a row of its own (a deny, a model's refusal, a turn's
// error) counts.
func TestFailuresAreFoundWhenTheyRecur(t *testing.T) {
	st := testStore(t)
	deny := "<tool_use_error>fence-guard: a process match on 'x' takes its own shell too"
	curl := func(ms int) string {
		return fmt.Sprintf("Exit code 7 curl: (7) Failed to connect to localhost port 8080 after %d ms: Connection refused", ms)
	}
	put(t, st, toolError("s1", "Bash", deny, t0), toolError("s1", "Bash", deny, t0.Add(time.Hour)), toolError("s2", "Bash", deny, t0.Add(2*time.Hour)),
		// one session only: no finding
		toolError("s3", "Bash", "<tool_use_error>fence-guard: a wildcard delete", t0),
		toolError("s3", "Bash", "<tool_use_error>fence-guard: a wildcard delete", t0.Add(time.Minute)),
		toolError("s3", "Bash", "<tool_use_error>fence-guard: a wildcard delete", t0.Add(2*time.Minute)),
		// two sightings in two sessions: no finding
		toolError("s4", "Bash", "<tool_use_error>fence-guard: a private link in a commit message", t0),
		toolError("s5", "Bash", "<tool_use_error>fence-guard: a private link in a commit message", t0),
		// the work failing, not the setup
		toolError("s4", "Bash", "Exit code 1 --- FAIL: TestX", t0), toolError("s5", "Bash", "Exit code 1 --- FAIL: TestX", t0), toolError("s6", "Bash", "Exit code 1 --- FAIL: TestX", t0),
		// a result that is no error
		ev(store.Transcripts, "s6", "tool_result", store.ActorTool, "Bash", deny, `{"tool_id":"y"}`, t0.Add(3*time.Hour)),
		// curl's failures, keyed with the calls they answer; a call of the same id past a day before its result is
		// another's
		call("c1", "Bash", "t1", `{"command":"curl -s localhost:8080"}`, t0), result("c1", "Bash", "t1", curl(0), t0.Add(time.Second)),
		call("c1", "Bash", "t2", `{"command":"curl -s localhost:8080"}`, t0.Add(time.Hour)), result("c1", "Bash", "t2", curl(1), t0.Add(time.Hour+time.Second)),
		call("c2", "Bash", "t3", `{"command":"curl -s localhost:8080"}`, t0.Add(2*time.Hour)), result("c2", "Bash", "t3", curl(0), t0.Add(2*time.Hour+time.Second)),
		call("c3", "Bash", "t4", `{"command":"curl -s localhost:8080"}`, t0.Add(5*time.Hour)), result("c3", "Bash", "t4", curl(0), t0.Add(30*time.Hour)),
		result("c4", "Bash", "t5", curl(0), t0), call("c4", "Bash", "t5", `{"command":"curl -s localhost:8080"}`, t0.Add(time.Minute)),
		// the window's first result, its call ten minutes before it
		call("c5", "Bash", "t6", `{"command":"curl -s localhost:8080"}`, t0.Add(-30*time.Minute)), result("c5", "Bash", "t6", curl(0), t0.Add(-20*time.Minute)),
	)
	held := "load-gate: held `make`: the machine is busy"
	put(t, st,
		// the transcript's first deny again, 3 s on, its text the same: the same sighting
		ev("mistakes", "s1", "deny", store.ActorHarness, "Bash", "Bash: "+strings.TrimPrefix(deny, "<tool_use_error>"), "", t0.Add(3*time.Second)),
		// a refusal of the model, three times in two sessions
		ev("mistakes", "s7", "refusal", store.ActorAgent, "", "The model declined this request as written", "", t0),
		ev("mistakes", "s8", "refusal", store.ActorAgent, "", "The model declined this request as written", "", t0.Add(time.Hour)),
		ev("mistakes", "s8", "refusal", store.ActorAgent, "", "The model declined this request as written", "", t0.Add(2*time.Hour)),
		// a hold of the mistakes log's own: 6 s after a failure of the transcript's, of another tool beside one, and alone;
		// and one a second after the transcript's failure of its session and tool, which is that one
		ev("mistakes", "s1", "held", store.ActorHarness, "Bash", "Bash: "+held, "", t0.Add(6*time.Second)),
		ev("mistakes", "s2", "held", store.ActorHarness, "Write", "Write: "+held, "", t0.Add(2*time.Hour+time.Second)),
		ev("mistakes", "s9", "held", store.ActorHarness, "Bash", "Bash: "+held, "", t0),
		ev("mistakes", "s2", "held", store.ActorHarness, "Bash", "Bash: "+held, "", t0.Add(2*time.Hour+time.Second)),
		// a deny of a guard of one word, which only the log's kind says is a guard's; and the turns' errors
		ev("mistakes", "s10", "deny", store.ActorHarness, "Write", "Write: ledger: this note names no source", "", t0),
		ev("mistakes", "s11", "deny", store.ActorHarness, "Write", "Write: ledger: this note names no source", "", t0),
		ev("mistakes", "s11", "deny", store.ActorHarness, "Write", "Write: ledger: this note names no source", "", t0.Add(time.Minute)),
		ev("mistakes", "s12", "turn-error", store.ActorHarness, "", "API Error: 529 overloaded", "", t0),
		ev("mistakes", "s13", "turn-error", store.ActorHarness, "", "API Error: 529 overloaded", "", t0),
		ev("mistakes", "s13", "turn-error", store.ActorHarness, "", "API Error: 529 overloaded", "", t0.Add(time.Minute)),
	)
	fs, err := Failures{}.Detect(context.Background(), st, week())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"failures/v2:exec:curl: (N) failed to connect to localhost port N after N ms: connection refused 4",
		"failures/v2:guard:fence-guard:a process match on Q takes its own shell too 3",
		"failures/v2:guard:ledger:this note names no source 3",
		"failures/v2:guard:load-gate:held Q: the machine is busy 3",
		"failures/v2:model:refusal:the model declined this request as written 3",
		"failures/v2:turn:claude:api error: N overloaded 3",
	}
	if got := signatures(fs); !slices.Equal(got, want) {
		t.Fatalf("found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if fs[1].Title != "fence-guard keeps refusing calls: a process match on Q takes its own shell too" || fs[1].Family != "failures" {
		t.Fatalf("finding %+v", fs[1])
	}
	if fs[5].Title != "Claude Code's turns keep failing: api error: N overloaded" {
		t.Fatalf("a turn's error: %q", fs[5].Title)
	}
	if !strings.HasPrefix(fs[1].Evidence[0].Ref, "ev:") || !fs[1].Evidence[0].At.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("evidence, newest first: %+v", fs[1].Evidence)
	}
}

// fileTools makes a file tool's calls and their results as the transcripts keep them, each call with an id of its
// own.
type fileTools struct {
	harness, read, write string
	n                    int
}

func (f *fileTools) pair(session, tool, input, text string, failed bool, at time.Time) []store.Event {
	f.n++
	id := fmt.Sprintf("%s-%d", tool, f.n)
	c, r := call(session, tool, id, input, at), result(session, tool, id, text, at.Add(time.Second))
	if !failed {
		r.Meta = fmt.Sprintf(`{"tool_id":%q}`, id)
	}
	c.Harness, r.Harness = f.harness, f.harness
	return []store.Event{c, r}
}

// claudeFiles are Claude Code's Read and Write.
var claudeFiles = fileTools{harness: "claude", read: "Read", write: "Write"}

const claudeMissing = "<tool_use_error>File does not exist. Note: your current working directory is /w.</tool_use_error>"

// codexMissing is Codex's read_file of a file that is not there, which names no path.
const codexMissing = "failed to read file: No such file or directory (os error 2)"

// readMissing is Claude Code's Read of a file that is not there; wrote, its Write of one.
func (f *fileTools) readMissing(session, path string, at time.Time) []store.Event {
	return f.pair(session, f.read, fmt.Sprintf(`{"file_path":%q}`, path), claudeMissing, true, at)
}

func (f *fileTools) wrote(session, path string, at time.Time) []store.Event {
	return f.pair(session, f.write, fmt.Sprintf(`{"file_path":%q,"content":"x"}`, path), "File created successfully at: "+path, false, at)
}

// A batch's sessions each read the file they are about to create: a read that found no file, of a path its own
// session then writes with success, is no failure. Each case holds such reads beside what must still count, so
// without the rule it finds more: the reads miss one path, which a not-found read is keyed by.
func TestAReadOfAFileItsSessionThenCreatesIsNoFailure(t *testing.T) {
	const x = "/w/out/x.md"
	missing := "failures/v2:miss:read:" + x
	for _, tc := range []struct {
		name   string
		events func(f *fileTools) []store.Event
		want   []string
	}{
		{"its own session writes it", func(f *fileTools) []store.Event {
			return slices.Concat(f.readMissing("s1", x, t0), f.wrote("s1", x, t0.Add(5*time.Minute)),
				f.readMissing("s1", x, t0.Add(time.Hour)), f.readMissing("s2", x, t0.Add(2*time.Hour)))
		}, nil},
		{"two sessions each write it", func(f *fileTools) []store.Event {
			return slices.Concat(f.readMissing("s1", x, t0), f.readMissing("s1", x, t0.Add(time.Minute)),
				f.wrote("s1", x, t0.Add(5*time.Minute)),
				f.readMissing("s2", x, t0), f.wrote("s2", x, t0.Add(4*time.Minute)))
		}, nil},
		{"the mistakes log keeps the reads too", func(f *fileTools) []store.Event {
			logged := func(session string, at time.Time) store.Event {
				return ev("mistakes", session, "tool-error", store.ActorHarness, "Read", "Read: "+claudeMissing, "", at.Add(3*time.Second))
			}
			return slices.Concat(f.readMissing("s1", x, t0), []store.Event{logged("s1", t0)}, f.wrote("s1", x, t0.Add(time.Minute)),
				f.readMissing("s1", x, t0.Add(time.Hour)), []store.Event{logged("s1", t0.Add(time.Hour))},
				f.wrote("s1", x, t0.Add(time.Hour+time.Minute)),
				f.readMissing("s2", x, t0), []store.Event{logged("s2", t0)}, f.wrote("s2", x, t0.Add(time.Minute)))
		}, nil},
		{"a sibling subagent writes it", func(f *fileTools) []store.Event {
			as := func(agent string, evs []store.Event) []store.Event {
				for i := range evs {
					evs[i].Agent = agent
				}
				return evs
			}
			return slices.Concat(as("a1", f.readMissing("s1", x, t0)), as("a2", f.wrote("s1", x, t0.Add(time.Minute))),
				as("a1", f.readMissing("s1", x, t0.Add(time.Hour))), as("a2", f.wrote("s1", x, t0.Add(time.Hour+time.Minute))),
				as("a1", f.readMissing("s2", x, t0)), as("a2", f.wrote("s2", x, t0.Add(time.Minute))),
				as("a3", f.readMissing("s3", x, t0)), as("a3", f.wrote("s3", x, t0.Add(time.Minute))))
		}, []string{missing + " 3"}},
		{"the parent writes its subagent's read", func(f *fileTools) []store.Event {
			as := func(agent string, evs []store.Event) []store.Event {
				for i := range evs {
					evs[i].Agent = agent
				}
				return evs
			}
			return slices.Concat(as("a1", f.readMissing("s1", x, t0)), f.wrote("s1", x, t0.Add(time.Minute)),
				as("a1", f.readMissing("s1", x, t0.Add(time.Hour))), f.wrote("s1", x, t0.Add(time.Hour+time.Minute)),
				as("a1", f.readMissing("s2", x, t0)), f.wrote("s2", x, t0.Add(time.Minute)),
				as("a3", f.readMissing("s3", x, t0)), as("a3", f.wrote("s3", x, t0.Add(time.Minute))))
		}, []string{missing + " 3"}},
		{"another session writes it", func(f *fileTools) []store.Event {
			return slices.Concat(f.readMissing("s1", x, t0), f.readMissing("s1", x, t0.Add(time.Hour)),
				f.readMissing("s2", x, t0.Add(2*time.Hour)), f.wrote("s3", x, t0.Add(150*time.Minute)),
				f.readMissing("s3", x, t0.Add(4*time.Hour)), f.wrote("s3", x, t0.Add(5*time.Hour)))
		}, []string{missing + " 3"}},
		{"access refused", func(f *fileTools) []store.Event {
			denied := func(session, path string, at time.Time) []store.Event {
				return f.pair(session, "Read", fmt.Sprintf(`{"file_path":%q}`, path), "<tool_use_error>EACCES: permission denied, open '"+path+"'</tool_use_error>", true, at)
			}
			return slices.Concat(denied("s1", "/w/out/a.md", t0), f.wrote("s1", "/w/out/a.md", t0.Add(time.Minute)),
				denied("s1", "/w/out/b.md", t0.Add(time.Hour)), f.wrote("s1", "/w/out/b.md", t0.Add(time.Hour+time.Minute)),
				denied("s2", "/w/out/c.md", t0), f.wrote("s2", "/w/out/c.md", t0.Add(time.Minute)),
				f.readMissing("s3", x, t0), f.wrote("s3", x, t0.Add(time.Minute)),
				f.readMissing("s4", x, t0), f.wrote("s4", x, t0.Add(time.Minute)),
				f.readMissing("s4", x, t0.Add(time.Hour)), f.wrote("s4", x, t0.Add(time.Hour+time.Minute)))
		}, []string{"failures/v2:tool:read:eacces: permission denied, open Q 3"}},
		{"a write at the read's own millisecond", func(f *fileTools) []store.Event {
			return slices.Concat(f.readMissing("s1", x, t0), f.wrote("s1", x, t0),
				f.readMissing("s1", x, t0.Add(2*time.Hour)), f.wrote("s1", x, t0.Add(2*time.Hour)),
				f.readMissing("s2", x, t0), f.wrote("s2", x, t0))
		}, []string{missing + " 3"}},
		// a call that names no path: the read keys nothing, whatever is written
		{"a read call that is no object", func(f *fileTools) []store.Event {
			listed := func(session, path string, at time.Time) []store.Event {
				return f.pair(session, "Read", fmt.Sprintf(`["file_path",%q]`, path), claudeMissing, true, at)
			}
			return slices.Concat(listed("s1", x, t0), f.wrote("s1", x, t0.Add(time.Minute)),
				listed("s1", x, t0.Add(time.Hour)), f.wrote("s1", x, t0.Add(time.Hour+time.Minute)),
				listed("s2", x, t0), f.wrote("s2", x, t0.Add(time.Minute)), listed("s2", x, t0.Add(2*time.Hour)))
		}, nil},
		{"a cut read and a cut write", func(f *fileTools) []store.Event {
			long := strings.Repeat("x", 240)
			cutRead := func(session string, at time.Time) []store.Event {
				return f.pair(session, "Read", `{"file_path":"/w/out/`+long+`…`, claudeMissing, true, at)
			}
			cutWrite := func(session string, at time.Time) []store.Event {
				return f.pair(session, "Write", `{"file_path":"/w/out/`+long+`…`, "File created successfully at: /w/out/"+long, false, at)
			}
			return slices.Concat(cutRead("s1", t0), cutWrite("s1", t0.Add(time.Minute)), cutRead("s1", t0.Add(time.Hour)),
				cutWrite("s1", t0.Add(time.Hour+time.Minute)), cutRead("s2", t0), cutWrite("s2", t0.Add(time.Minute)), cutRead("s2", t0.Add(2*time.Hour)))
		}, nil},
		{"the owner declines the write", func(f *fileTools) []store.Event {
			declined := func(session, path string, at time.Time) []store.Event {
				return f.pair(session, "Write", fmt.Sprintf(`{"file_path":%q,"content":"x"}`, path),
					"The user doesn't want to proceed with this tool use. The tool use was rejected (eg. if it was a file edit, the new_string was NOT written to the file).", true, at)
			}
			return slices.Concat(f.readMissing("s1", x, t0), declined("s1", x, t0.Add(time.Minute)),
				f.readMissing("s1", x, t0.Add(time.Hour)), declined("s1", x, t0.Add(time.Hour+time.Minute)),
				f.readMissing("s2", x, t0), declined("s2", x, t0.Add(time.Minute)),
				f.readMissing("s3", x, t0), f.wrote("s3", x, t0.Add(time.Minute)))
		}, []string{missing + " 3"}},
		{"the write fails", func(f *fileTools) []store.Event {
			refused := func(session, path string, at time.Time) []store.Event {
				return f.pair(session, "Write", fmt.Sprintf(`{"file_path":%q,"content":"x"}`, path), "<tool_use_error>EACCES: permission denied, open '"+path+"'</tool_use_error>", true, at)
			}
			return slices.Concat(f.readMissing("s1", x, t0), refused("s1", x, t0.Add(time.Minute)),
				f.readMissing("s1", x, t0.Add(time.Hour)), refused("s1", x, t0.Add(time.Hour+time.Minute)),
				f.readMissing("s2", x, t0), refused("s2", x, t0.Add(time.Minute)),
				f.readMissing("s3", x, t0), f.wrote("s3", x, t0.Add(time.Minute)))
		}, []string{missing + " 3", "failures/v2:tool:write:eacces: permission denied, open Q 3"}},
		{"the write came first", func(f *fileTools) []store.Event {
			return slices.Concat(f.wrote("s1", x, t0), f.readMissing("s1", x, t0.Add(time.Minute)),
				f.readMissing("s1", x, t0.Add(time.Hour)),
				f.wrote("s2", x, t0), f.readMissing("s2", x, t0.Add(time.Minute)),
				f.readMissing("s3", x, t0), f.wrote("s3", x, t0.Add(time.Minute)))
		}, []string{missing + " 3"}},
		{"a guard refuses the read", func(f *fileTools) []store.Event {
			refused := func(session, path string, at time.Time) []store.Event {
				return f.pair(session, "Read", fmt.Sprintf(`{"file_path":%q}`, path), "<tool_use_error>read-guard: path not found in the allowlist</tool_use_error>", true, at)
			}
			return slices.Concat(refused("s1", "/w/out/a.md", t0), f.wrote("s1", "/w/out/a.md", t0.Add(time.Minute)),
				refused("s1", "/w/out/b.md", t0.Add(time.Hour)), f.wrote("s1", "/w/out/b.md", t0.Add(time.Hour+3*time.Minute)),
				refused("s2", "/w/out/c.md", t0), f.wrote("s2", "/w/out/c.md", t0.Add(time.Minute)),
				f.readMissing("s3", x, t0), f.wrote("s3", x, t0.Add(time.Minute)),
				f.readMissing("s4", x, t0), f.wrote("s4", x, t0.Add(time.Minute)),
				f.readMissing("s4", x, t0.Add(time.Hour)), f.wrote("s4", x, t0.Add(time.Hour+time.Minute)))
		}, []string{"failures/v2:guard:read-guard:path not found in the allowlist 3"}},
		{"another tool's not-found error", func(f *fileTools) []store.Event {
			searched := func(session, path string, at time.Time) []store.Event {
				return f.pair(session, "Grep", fmt.Sprintf(`{"path":%q,"pattern":"x"}`, path), "<tool_use_error>Path does not exist: "+path+"</tool_use_error>", true, at)
			}
			return slices.Concat(searched("s1", "/w/out/a.md", t0), f.wrote("s1", "/w/out/a.md", t0.Add(time.Minute)),
				searched("s1", "/w/out/b.md", t0.Add(time.Hour)), f.wrote("s1", "/w/out/b.md", t0.Add(time.Hour+time.Minute)),
				searched("s2", "/w/out/c.md", t0), f.wrote("s2", "/w/out/c.md", t0.Add(time.Minute)),
				f.readMissing("s3", x, t0), f.wrote("s3", x, t0.Add(time.Minute)),
				f.readMissing("s4", x, t0), f.wrote("s4", x, t0.Add(time.Minute)),
				f.readMissing("s4", x, t0.Add(time.Hour)), f.wrote("s4", x, t0.Add(time.Hour+time.Minute)))
		}, []string{"failures/v2:tool:grep:path does not exist: P 3"}},
		{"a tool that only reads names the path", func(f *fileTools) []store.Event {
			searched := func(session, path string, at time.Time) []store.Event {
				return f.pair(session, "Grep", fmt.Sprintf(`{"path":%q,"pattern":"x"}`, path), "No matches found", false, at)
			}
			return slices.Concat(f.readMissing("s1", x, t0), searched("s1", x, t0.Add(time.Minute)),
				f.readMissing("s1", x, t0.Add(time.Hour)), searched("s1", x, t0.Add(time.Hour+time.Minute)),
				f.readMissing("s2", x, t0), searched("s2", x, t0.Add(time.Minute)),
				f.readMissing("s3", x, t0), f.wrote("s3", x, t0.Add(time.Minute)))
		}, []string{missing + " 3"}},
		{"another path", func(f *fileTools) []store.Event {
			return slices.Concat(f.readMissing("s1", x, t0), f.wrote("s1", "/w/out/./x.md", t0.Add(time.Minute)),
				f.readMissing("s1", x, t0.Add(time.Hour)), f.wrote("s1", x+".tmp", t0.Add(time.Hour+time.Minute)),
				f.readMissing("s2", x, t0), f.wrote("s2", "/w/out", t0.Add(time.Minute)),
				f.readMissing("s3", x, t0), f.wrote("s3", x, t0.Add(time.Minute)))
		}, []string{missing + " 3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testStore(t)
			f := claudeFiles
			put(t, st, tc.events(&f)...)
			fs, err := Failures{}.Detect(context.Background(), st, week())
			if err != nil {
				t.Fatal(err)
			}
			if got := signatures(fs); !slices.Equal(got, tc.want) {
				t.Fatalf("found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// A patch text the store folded onto one line names its first header's file up to a chunk's @@ too, as up to the
// patch's other next lines (TestAReadBeforeACreateAcrossHarnesses, whose rows spell a path with @).
func TestAFoldedPatchNamesItsFileUpToAChunk(t *testing.T) {
	for _, text := range []string{"*** Begin Patch *** Update File: %s @@ a +b *** End Patch", "*** Begin Patch *** Update File: /w/old *** Move to: %s @@ +x *** End Patch"} {
		st := testStore(t)
		f := fileTools{harness: "codex"}
		var evs []store.Event
		for i, session := range []string{"s1", "s1", "s2"} {
			p := "/w/out/x.md"
			at := t0.Add(time.Duration(i) * time.Hour)
			evs = append(evs, f.pair(session, "read_file", fmt.Sprintf(`{"file_path":%q}`, p), codexMissing, true, at)...)
			evs = append(evs, f.pair(session, "apply_patch", fmt.Sprintf(text, p), "Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: M "+p,
				false, at.Add(time.Minute))...)
		}
		put(t, st, evs...)
		if fs, err := (Failures{}).Detect(context.Background(), st, week()); err != nil || len(fs) != 0 {
			t.Fatalf("%q: found %v, %v", text, signatures(fs), err)
		}
	}
}

// Each harness's file tools: its read's own not-found error, of a path its session then writes, is no failure.
func TestAReadBeforeACreateAcrossHarnesses(t *testing.T) {
	for _, tc := range []struct {
		harness, read, write, readIn, missing, writeIn, wrote string
	}{
		{"claude", "Read", "Edit", `{"file_path":"/w/@"}`, claudeMissing, `{"replace_all":false,"file_path":"/w/@","old_string":"","new_string":"x"}`, "The file /w/@ has been updated successfully."},
		{"kimi", "Read", "Write", `{"path":"/w/@"}`, `"/w/@" does not exist.`, `{"content":"x","path":"/w/@"}`, "Wrote 1 bytes to /w/@"},
		{"hermes", "read_file", "write_file", `{"limit":200,"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@","content":"x"}`, `{"bytes_written": 1, "dirs_created": true}`},
		{"hermes", "read_file", "write_file", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@","content":"x"}`, `{"bytes_written": 1, "dirs_created": true, "error": null}`},
		{"hermes", "read_file", "write_file", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@","content":"x"}`, `{"bytes_written": 1, "error": false}`},
		{"hermes", "read_file", "write_file", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@","content":"x"}`, `{"bytes_written": 1, "error": ""}`},
		{"hermes", "read_file", "patch", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"mode":"replace","path":"/w/@"}`, `{"success": true, "diff": "x"}`},
		{"opencode", "read", "write", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"filePath":"/w/@","content":"x"}`, "Created file successfully: /w/@"},
		{"pi", "read", "write", `{"path":"/w/@"}`, "ENOENT: no such file or directory, access '/w/@'", `{"path":"/w/@","content":"x"}`, "Successfully wrote 1 bytes to /w/@"},
		{"pi", "read", "edit", `{"path":"/w/@"}`, "ENOENT: no such file or directory, access '/w/@'", `{"path":"/w/@","oldText":"","newText":"x"}`, "Successfully replaced text in /w/@"},
		{"pi", "read", "write", `{"path":"/w/@"}`, "ENOENT: no such file or directory, access '/w/@'", `{"path":"/w/@","content":"x"}`, "Successfully wrote to /w/@"},
		{"pi", "read", "edit", `{"path":"/w/@"}`, "ENOENT: no such file or directory, access '/w/@'", `{"path":"/w/@","edits":[]}`, "Successfully replaced 2 block(s) in /w/@."},
		{"kimi", "Read", "Write", `{"path":"/w/@"}`, `"/w/@" does not exist.`, `{"path":"/w/@","content":"x","mode":"append"}`, "Appended 5 bytes to /w/@"},
		{"hermes", "read_file", "write_file", `{"path":"/w/@"}`, `{"error": "[Errno 2] No such file or directory: '/w/@'"}`, `{"path":"/w/@","content":"x"}`, `{"bytes_written": 1}`},
		{"claude", "Read", "Write", `{"file_path":"/w/@"}`, claudeMissing, `{"file_path":"/w/@","content":"x"}`, "The file /w/@ has been updated successfully. (file state is current in your context)"},
		{"claude", "Read", "Edit", `{"file_path":"/w/@"}`, claudeMissing, `{"replace_all":true,"file_path":"/w/@"}`, "The file /w/@ has been updated. All occurrences were replaced."},
		{"claude", "Read", "Edit", `{"file_path":"/w/@"}`, claudeMissing, `{"file_path":"/w/@","new_string":"x"}`,
			"The file /w/@ has been updated. Here's the result of running `cat -n` on a snippet of the edited file: 1\t{\"error\": \"none\", \"no_change\": true}"},
		{"kimi", "Read", "Edit", `{"path":"/w/@"}`, `"/w/@" does not exist.`, `{"path":"/w/@","old":"a","new":"b"}`, "Replaced 2 occurrences in /w/@"},
		{"opencode", "read", "edit", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"filePath":"/w/@","newString":"x"}`, "Edit applied successfully."},
		{"opencode", "read", "edit", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"filePath":"/w/@","newString":"x"}`, "Edited /w/@ (1 replacement)"},
		{"opencode", "read", "write", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"filePath":"/w/@","content":"x"}`, "Wrote file successfully."},
		{"opencode", "read", "write", `{"filePath":"/w/@"}`, "Error: File not found: /w/@", `{"filePath":"/w/@","content":"x"}`, "Wrote file successfully."},
		{"opencode", "read", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Add File: /w/@\n+x\n*** End Patch"}`, "Success. Updated the following files: A /w/@"},
		{"opencode", "read", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Update File: /w/old\n*** Move to: /w/@\n@@\n+x\n*** End Patch"}`, "Success. Updated the following files: M /w/@"},
		{"opencode", "read", "patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Update File: /w/@\n@@\n+x\n*** End Patch"}`, "Success. Updated the following files: M /w/@"},
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Add File: /w/@ +x *** End Patch", "Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/@"},
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch\n*** Add File: /w/other\n+x\n*** Add File: /w/@\n+y\n*** End Patch",
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/other A /w/@"},
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch\n*** Update File: /w/old\n*** Move to: /w/@\n@@\n+x\n*** End Patch",
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: M /w/@"},
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@/my file.txt"}`, codexMissing, "*** Begin Patch *** Add File: /w/@/my file.txt +x *** End Patch",
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/@/my file.txt"},
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Add File: /w/@ *** End Patch", "Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/@"},
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Update File: /w/@ -a +b *** End Patch", "Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: M /w/@"},
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Update File: /w/old *** Move to: /w/@ -a +x *** End Patch",
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: M /w/@"},
		{"opencode", "read", "apply_patch", `{"filePath":"/w/@/my file.txt"}`, "File not found: /w/@/my file.txt", `{"patchText":"*** Begin Patch\n*** Add File: /w/@/my file.txt\n+x\n*** End Patch"}`,
			"Success. Updated the following files: A /w/@/my file.txt"},
		{"opencode", "read", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Add File:  /w/@ \n+x\n*** End Patch"}`, "Success. Updated the following files: A /w/@"},
		{"opencode", "read", "apply_patch", `{"filePath":"/w/@/my file.txt"}`, "File not found: /w/@/my file.txt",
			`{"patchText":"*** Begin Patch\n*** Update File: /w/old\n*** Move to:  /w/@/my file.txt \n@@\n+x\n*** End Patch"}`, "Success. Updated the following files: M /w/@/my file.txt"},
		{"pi", "read", "write", `{"path":"@"}`, "ENOENT: no such file or directory, access '@'", `{"path":"@","content":"x"}`, "Successfully wrote 1 bytes to @"},
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Add File: /w/@ +x", "Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/@"},
		{"opencode", "read", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Add File: /w/@\n*** Move to: /w/x\n+x\n*** End Patch"}`, "Success. Updated the following files: A /w/@"},
		// a JSON call's patch text is its field's value decoded: one with no line break in it is the folded form, one the
		// store cut is read up to the cut, and Codex's JSON function names it input
		{"opencode", "read", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch *** Add File: /w/@ +x *** End Patch"}`, "Success. Updated the following files: A /w/@"},
		{"opencode", "read", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Add File: /w/@\n+x…`, "Success. Updated the following files: A /w/@"},
		// a path to its line's end needs no list: the store may cut the result's
		{"opencode", "read", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Add File: /w/@\n+x\n*** End Patch"}`, "Success. Updated the following files: A /w/o…"},
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, `{"input":"*** Begin Patch\n*** Add File: /w/@\n+x\n*** End Patch"}`,
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/@"},
		// a raw text's backslash before an n is its content, no line break
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, `*** Begin Patch *** Add File: /w/@ +print("\n") *** End Patch`,
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/@"},
		// a folded path is a whole entry of the result's list, the next entry after it
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Add File: /w/@ +x *** Add File: /w/other +y *** End Patch",
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/@ A /w/other"},
		{"codex", "read_file", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Update File: /w/@ -a +b *** Delete File: /w/gone *** End Patch",
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: M /w/@ D /w/gone"},
		// Hermes expands a leading ~ itself: a path under the home names one file whatever its terminal's directory
		{"hermes", "read_file", "write_file", `{"path":"~/@"}`, `{"error": "File not found: /home/u/@"}`, `{"path":"~/@","content":"x"}`, `{"bytes_written": 1}`},
	} {
		t.Run(tc.harness+"/"+tc.write, func(t *testing.T) {
			st := testStore(t)
			f := fileTools{harness: tc.harness}
			var evs []store.Event
			for i, session := range []string{"s1", "s1", "s2"} {
				p := "out/x.md"
				at := t0.Add(time.Duration(i) * time.Hour)
				evs = append(evs, f.pair(session, tc.read, strings.ReplaceAll(tc.readIn, "@", p), strings.ReplaceAll(tc.missing, "@", p), true, at)...)
				evs = append(evs, f.pair(session, tc.write, strings.ReplaceAll(tc.writeIn, "@", p), strings.ReplaceAll(tc.wrote, "@", p), false, at.Add(time.Minute))...)
			}
			put(t, st, evs...)
			fs, err := Failures{}.Detect(context.Background(), st, week())
			if err != nil || len(fs) != 0 {
				t.Fatalf("found %v, %v", signatures(fs), err)
			}
			// the same reads, the write saying it failed or the store's cut leaving out its path: a failure each. A cut
			// call's result that names its file (OpenCode's write) names another one here.
			st = testStore(t)
			evs = evs[:0]
			for i, session := range []string{"s1", "s1", "s2"} {
				p := "out/x.md"
				at := t0.Add(time.Duration(i) * time.Hour)
				in, out := strings.ReplaceAll(tc.writeIn, "@", p), strings.ReplaceAll(tc.wrote, "@", p)
				if i == 0 {
					in, out = `{"content":"`+strings.Repeat("x", 240)+`…`, strings.ReplaceAll(tc.wrote, "@", "out/y.md")
				} else if strings.HasPrefix(out, "{") {
					out = `{"success": false, "error": "Could not find a match"}`
				} else {
					in = `{"command":"x"}`
				}
				evs = append(evs, f.pair(session, tc.read, strings.ReplaceAll(tc.readIn, "@", p), strings.ReplaceAll(tc.missing, "@", p), true, at)...)
				evs = append(evs, f.pair(session, tc.write, in, out, false, at.Add(time.Minute))...)
			}
			put(t, st, evs...)
			if fs, err := (Failures{}).Detect(context.Background(), st, week()); err != nil || len(fs) != 1 || len(fs[0].Evidence) != 3 {
				t.Fatalf("found %v, %v", signatures(fs), err)
			}
		})
	}
	// a write that failed in its own words, unflagged: only a harness's own success wording writes
	for _, tc := range []struct{ harness, tool, readIn, missing, writeIn, wrote string }{
		{"hermes", "write_file", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@","content":"x"}`, "Tool 'write_file' does not exist. Available tools: read_file, terminal"},
		{"hermes", "write_file", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@","content":"x"}`, "[write_file] /w/@ (120 chars result) FAILED: Permission denied"},
		{"claude", "Write", `{"file_path":"/w/@"}`, claudeMissing, `{"file_path":"/w/@","content":"x"}`, "<tool_use_error>File has been modified since read, either by the user or by a linter.</tool_use_error>"},
		{"claude", "MultiEdit", `{"file_path":"/w/@"}`, claudeMissing, `{"file_path":"/w/@","edits":[]}`, "Applied 1 edit to /w/@"},
		{"hermes", "patch", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@"}`, "[patch] replace in /w/@ (120 chars result)"},
		{"codex", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Add File: /w/@ +x *** End Patch", "Exit code: 1 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/@"},
		{"codex", "Write", `{"file_path":"/w/@"}`, codexMissing, `{"file_path":"/w/@","content":"x"}`, "File created successfully at: /w/@"},
		{"codex", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Add File: /w/@ +x *** End Patch", "Exit code: 0 Wall time: 0.1 seconds Output: patch left unapplied"},
		{"hermes", "write_file", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@","content":"x"}`, `{"bytes_written": 0, "dirs_created": false, "error": "Refusing to write internal read_file display text as file content"}`},
		{"hermes", "write_file", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@","content":"x"}`, `{"bytes_written": 0, "error": {"code": 1}}`},
		{"hermes", "patch", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"mode":"replace","path":"/w/@"}`, `{"success": true, "no_change": true, "note": "Non-exact match, No write performed"}`},
		{"hermes", "patch", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"mode":"patch","path":"/w/@","patch":"*** Begin Patch\n*** Add File: /w/@\n+x"}`, `{"success": true, "diff": "x"}`},
		{"opencode", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Delete File: /w/@\n*** End Patch"}`, "Success. Updated the following files: D /w/@"},
		{"opencode", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Add File: /w/other\n+text *** Add File: /w/@\n*** End Patch"}`, "Success. Updated the following files: A /w/other"},
		{"opencode", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Update File: /w/@\n*** Move to: /w/elsewhere\n@@\n+x\n*** End Patch"}`, "Success. Updated the following files: M /w/elsewhere"},
		{"codex", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Add File: /w/other +x *** Add File: /w/@ +y *** End Patch", "Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/other A /w/@"}, {"hermes", "patch", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@"}`, `{"success": true, "error": "the patch left the file unchanged"}`},
		{"hermes", "write_file", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@","content":"x"}`, `Refused: {"bytes_written": 1, "dirs_created": true}`},
		{"hermes", "patch", `{"path":"/w/@"}`, `{"error": "File not found: /w/@"}`, `{"path":"/w/@"}`, `Not applied: {"success": true, "diff": ""}`},
		{"grok", "write", `{"path":"/w/@"}`, "Error: /w/@ does not exist.", `{"file_path":"/w/@","content":"x"}`, `{"EditsApplied":{"absolute_path":"/w/@","edits":[]}}`},
		{"hermes", "write_file", `{"path":"@"}`, `{"error": "File not found: @"}`, `{"path":"@","content":"x"}`, `{"bytes_written": 1}`},
		{"kimi", "Write", `{"path":"/w/@"}`, `"/w/@" does not exist.`, `{"path":"/w/@","content":"x"}`, "Not saved: Wrote 3 bytes to /w/@"},
		{"kimi", "Edit", `{"path":"/w/@"}`, `"/w/@" does not exist.`, `{"path":"/w/@","old":"a","new":"b"}`, "Not saved: Replaced 1 occurrence in /w/@"},
		{"opencode", "write", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"filePath":"/w/@","content":"x"}`, "Rolled back: Wrote file successfully."},
		{"opencode", "edit", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"filePath":"/w/@","newString":"x"}`, "Rolled back: Edit applied successfully."},
		{"opencode", "patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Add File: /w/@\n+x\n*** End Patch"}`, "Rolled back: Success. Updated the following files: A /w/@"},
		{"pi", "write", `{"path":"/w/@"}`, "ENOENT: no such file or directory, access '/w/@'", `{"path":"/w/@","content":"x"}`, "Rolled back: Successfully wrote to /w/@"},
		{"pi", "edit", `{"path":"/w/@"}`, "ENOENT: no such file or directory, access '/w/@'", `{"path":"/w/@","edits":[]}`, "Rolled back: Successfully replaced 1 block(s) in /w/@."},
		{"codex", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Add File: /w/@ +x *** End Patch", "Note: Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/@"},
		{"opencode", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Add File: /w/@\n+x\n*** End Patch"}`, "patch verification failed: Failed to find expected lines in /w/@"},
		{"claude", "Edit", `{"file_path":"/w/@"}`, claudeMissing, `{"file_path":"/w/@","old_string":"a","new_string":"b"}`, "A hook said: The file /w/@ has been updated successfully. Then it reverted it."},
		// an escaped backslash before an n in a JSON call's patch text is no line break: the header after it is content
		{"opencode", "patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Add File: /w/other\n+a\\n*** Add File: /w/@\n*** End Patch"}`,
			"Success. Updated the following files: A /w/other"},
		{"opencode", "apply_patch", `{"filePath":"/w/@"}`, "File not found: /w/@", `{"patchText":"*** Begin Patch\n*** Add File: /w/other\n+a\\n*** Add File: /w/@\n+b…`,
			"Success. Updated the following files: A /w/other"},
		{"codex", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, `{"input":"*** Begin Patch\n*** Add File: /w/other\n+a\\n*** Add File: /w/@\n*** End Patch"}`,
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/other"},
		// a folded path cut short by a name that holds one of its ends: the result lists the whole name
		{"codex", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Add File: /w/@ -y.md +z *** End Patch",
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: A /w/@ -y.md"},
		{"codex", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Update File: /w/@ -a +b *** End Patch",
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: M /w/@x"},
		// the store cut the Move to's path: the result lists the new name, not the old one
		{"codex", "apply_patch", `{"file_path":"/w/@"}`, codexMissing, "*** Begin Patch *** Update File: /w/@ *** Move to: /w/moved/x…",
			"Exit code: 0 Wall time: 0.1 seconds Output: Success. Updated the following files: M /w/moved/x.md"},
		// ~ and a name is that user's home, not the owner's
		{"hermes", "write_file", `{"path":"~@"}`, `{"error": "File not found: ~@"}`, `{"path":"~@","content":"x"}`, `{"bytes_written": 1}`},
	} {
		t.Run(tc.harness+"/"+tc.tool+"/failed in its words", func(t *testing.T) {
			st := testStore(t)
			f := fileTools{harness: tc.harness}
			var evs []store.Event
			for i, session := range []string{"s1", "s1", "s2"} {
				p := "out/x.md"
				at := t0.Add(time.Duration(i) * time.Hour)
				evs = append(evs, f.pair(session, readToolOf(tc.harness), strings.ReplaceAll(tc.readIn, "@", p), strings.ReplaceAll(tc.missing, "@", p), true, at)...)
				evs = append(evs, f.pair(session, tc.tool, strings.ReplaceAll(tc.writeIn, "@", p), strings.ReplaceAll(tc.wrote, "@", p), false, at.Add(time.Minute))...)
			}
			put(t, st, evs...)
			if fs, err := (Failures{}).Detect(context.Background(), st, week()); err != nil || len(fs) != 1 || len(fs[0].Evidence) != 3 {
				t.Fatalf("found %v, %v", signatures(fs), err)
			}
		})
	}
}

// readToolOf is a harness's read tool.
func readToolOf(harness string) string {
	switch harness {
	case "hermes", "grok", "codex":
		return "read_file"
	case "opencode", "pi":
		return "read"
	}
	return "Read"
}

// shellCall is a Bash call of Kimi's and its result as the store keeps them, in cwd: the input JSON with > escaped,
// cut to 240 bytes and marked so. An input that is already JSON (it opens with {") is kept as it is.
func shellCall(f *fileTools, session, cwd, command string, failed bool, at time.Time) []store.Event {
	in := command
	if !strings.HasPrefix(command, `{"`) {
		b, _ := json.Marshal(map[string]string{"command": command})
		if len(b) > 240 {
			b = append(b[:240], "…"...)
		}
		in = string(b)
	}
	evs := f.pair(session, "Bash", in, "", failed, at)
	for i := range evs {
		evs[i].Cwd = cwd
	}
	return evs
}

// kimiReadMissing is Kimi's Read of a file that is not there.
func kimiReadMissing(f *fileTools, session, path string, at time.Time) []store.Event {
	return f.pair(session, "Read", fmt.Sprintf(`{"path":%q}`, path), fmt.Sprintf("%q does not exist.", path), true, at)
}

// A session can create the file it looked for with its shell, but only a form the whitelist holds counts: cat > FILE,
// cat >> FILE or tee [-a] FILE, one here-document at most, a single leading cd at most. Each line is spelled so one
// clause decides: a write of the read's path, or none. Three reads in two sessions, each followed by the line in its
// own session, make a finding only when the line writes no file there.
func TestAShellLineWritesOnlyInTheWhitelistedForms(t *testing.T) {
	body := "\n" + strings.Repeat(`{"id":1,"verdict":"keep"}`+"\n", 20) + "EOF"
	const x = "/w/out/x.jsonl"
	for _, tc := range []struct {
		name, cwd, path, line, result string
		failed, writes                bool
	}{
		{"cat > and a here-document", "", x, "cat > /w/out/x.jsonl <<'EOF'" + body, "", false, true},
		{"cat >> and a here-document", "", x, "cat >> /w/out/x.jsonl <<'EOF'" + body, "", false, true},
		{"the here-document first, the file quoted", "", x, `cat <<'EOF' > "/w/out/x.jsonl"` + body, "", false, true},
		{"cat > alone", "", x, "cat > /w/out/x.jsonl", "", false, true},
		{"no space before the file", "", x, "cat >/w/out/x.jsonl", "", false, true},
		{"tee and a here-document", "", x, "tee /w/out/x.jsonl <<'EOF'" + body, "", false, true},
		{"tee -a", "", x, "tee -a /w/out/x.jsonl <<'EOF'\n{\"id\":1}\nEOF", "", false, true},
		{"in the directory a leading cd enters", "/w", x, "cd /w/out && cat > x.jsonl <<'EOF'\n{\"id\":1}\nEOF", "", false, true},
		{"in the call's directory", "/w/out", x, "cat >> x.jsonl <<'EOF'\n{\"id\":1}\nEOF", "", false, true},
		{"single quotes", "", x, "cat > '/w/out/x.jsonl'", "", false, true},
		{"an escaped letter", "", x, `cat > /w/out/x\.jsonl`, "", false, true},
		{"an escaped $ in double quotes", "", "/w/out/$x.jsonl", `cat > "/w/out/\$x.jsonl"`, "", false, true},
		{"cleaned", "", x, "cat > /w/out//x.jsonl", "", false, true},
		{"a here-document whose end is indented", "", x, "cat > /w/out/x.jsonl <<-EOF\n\t{\"id\":1}\n\tEOF", "", false, true},
		{"a here-document and nothing after it", "", x, "cat > /w/out/x.jsonl <<'EOF'\n{\"id\":1}\nEOF\n", "", false, true},
		{"a blank line after the here-document", "", x, "cat > /w/out/x.jsonl <<'EOF'\n{\"id\":1}\nEOF\n   \n", "", false, true},
		{"cut in a later field", "", x, `{"command":"cat > /w/out/x.jsonl","description":"` + strings.Repeat("d", 200) + `…`, "", false, true},
		{"cut inside an escape in the here-document", "", x, `{"command":"cat > /w/out/x.jsonl <<'EOF'\n{\"a\":\"b \u00…`, "", false, true},
		{"another file's error in the result", "", x, "cat > /w/out/x.jsonl", "cat: other.txt: No such file or directory", false, true},
		{"a tab-led end does not end a << here-document", "", x, "cat > /w/out/x.jsonl <<EOF\n{\"id\":1}\n\tEOF\necho done", "", false, true},
		{"a backslash joins the end to the line before", "", x, "cat > /w/out/x.jsonl <<EOF\n{\"id\":1}\\\nEOF\necho done", "", false, true},
		{"an end with a space after it is no end", "", x, "cat > /w/out/x.jsonl <<EOF\n{\"id\":1}\nEOF \necho done", "", false, true},
		{"an escaped quote in double quotes", "", `/w/out/a"b.jsonl`, `cat > "/w/out/a\"b.jsonl"`, "", false, true},
		{"an escaped backslash in double quotes", "", `/w/out/a\b.jsonl`, `cat > "/w/out/a\\b.jsonl"`, "", false, true},
		{"an escaped backtick in double quotes", "", "/w/out/a`b.jsonl", "cat > \"/w/out/a\\`b.jsonl\"", "", false, true},
		{"a plain backslash in double quotes", "", `/w/out/a\b.jsonl`, `cat > "/w/out/a\b.jsonl"`, "", false, true},

		{"the command failed", "", x, "cat > /w/out/x.jsonl <<'EOF'" + body, "", true, false},
		{"an error opening the file", "", x, "cat > /w/out/x.jsonl", "bash: /w/out/x.jsonl: No such file or directory", false, false},
		{"a read-only file system", "", x, "cat > /w/out/x.jsonl", "bash: /w/out/x.jsonl: Read-only file system", false, false},
		{"not a directory", "", x, "cat > /w/out/x.jsonl", "bash: /w/out/x.jsonl: Not a directory", false, false},
		{"a directory", "", x, "cat > /w/out/x.jsonl", "bash: /w/out/x.jsonl: Is a directory", false, false},
		{"permission denied", "", x, "cat > /w/out/x.jsonl", "bash: /w/out/x.jsonl: Permission denied", false, false},
		{"cannot create", "", x, "cat > /w/out/x.jsonl", "sh: 1: cannot create /w/out/x.jsonl: Directory nonexistent", false, false},
		{"no space left", "", x, "tee /w/out/x.jsonl <<'EOF'\nx\nEOF", "tee: /w/out/x.jsonl: No space left on device", false, false},
		{"operation not permitted", "", x, "cat > /w/out/x.jsonl", "bash: /w/out/x.jsonl: Operation not permitted", false, false},
		{"disk quota exceeded", "", x, "tee /w/out/x.jsonl <<'EOF'\nx\nEOF", "tee: /w/out/x.jsonl: Disk quota exceeded", false, false},
		{"a file name too long", "", x, "cat > /w/out/x.jsonl", "bash: /w/out/x.jsonl: File name too long", false, false},
		{"a symbolic link loop", "", x, "cat > /w/out/x.jsonl", "bash: /w/out/x.jsonl: Too many levels of symbolic links", false, false},
		{"noclobber", "", x, "cat > /w/out/x.jsonl", "bash: /w/out/x.jsonl: cannot overwrite existing file", false, false},
		{"cancelled beside a failed call", "", x, "cat > /w/out/x.jsonl", "Cancelled: parallel tool call Bash(ls) errored", true, false},
		{"cancelled with no flag", "", x, "cat > /w/out/x.jsonl", "Tool execution cancelled by user", false, false},
		{"a comment word", "/w", "/w/#x", "tee #x", "", false, false},
		{"a comment after a cd", "/w", "/w/out/#c", "cd /w/out && tee #c", "", false, false},
		{"a command on the next line", "", x, "cat > /w/out/x.jsonl\necho ok", "", false, false},
		{"a command after the here-document", "", x, "cat > /w/out/x.jsonl <<'EOF'\n{\"id\":1}\nEOF\necho done", "", false, false},
		{"a quoted end joins no line", "", x, "cat > /w/out/x.jsonl <<'EOF'\n{\"id\":1}\\\nEOF\necho done", "", false, false},
		{"an escaped backslash joins no line", "", x, "cat > /w/out/x.jsonl <<EOF\n{\"id\":1}\\\\\nEOF\necho done", "", false, false},
		{"an end quoted by a backslash joins no line", "", x, "cat > /w/out/x.jsonl <<\\EOF\n{\"id\":1}\\\nEOF\necho done", "", false, false},
		{"an end in double quotes joins no line", "", x, "cat > /w/out/x.jsonl <<\"EOF\"\n{\"id\":1}\\\nEOF\necho done", "", false, false},
		{"an indented end, then a command", "", x, "cat > /w/out/x.jsonl <<-EOF\n\t{\"id\":1}\n\tEOF\necho done", "", false, false},
		{"the store cut right after the line", "", x, `{"command":"cat > /w/out/x.jsonl\n\u00…`, "", false, false},
		{"the store cut the line", "", x, `{"command":"cat > /w/out/x.jsonl \u00…`, "", false, false},
		{"a here-document's end, then the cut", "", x, `{"command":"cat > /w/out/x.jsonl <<'EOF'\nx\nEOF\nech…`, "", false, false},
		{"another program", "", x, "python3 gen.py > /w/out/x.jsonl", "", false, false},
		{"cat reads a file", "", x, "cat in.txt > /w/out/x.jsonl", "", false, false},
		{"a command before it", "", x, "mkdir -p /w/out && cat > /w/out/x.jsonl", "", false, false},
		{"a command after it", "", x, "cat > /w/out/x.jsonl; true", "", false, false},
		{"or", "", x, "cat > /w/out/x.jsonl || true", "", false, false},
		{"in the background", "", x, "cat > /w/out/x.jsonl &", "", false, false},
		{"a pipe into tee", "", x, "python3 gen.py | tee /w/out/x.jsonl", "", false, false},
		{"negated", "", x, "! cat > /w/out/x.jsonl", "", false, false},
		{"timed", "", x, "time -p cat > /w/out/x.jsonl", "", false, false},
		{"eval", "/w", x, "eval cd /w/out && cat > x.jsonl", "", false, false},
		{"source", "", x, "source env.sh && cat > /w/out/x.jsonl", "", false, false},
		{"a dot", "", x, ". env.sh && cat > /w/out/x.jsonl", "", false, false},
		{"exec", "", x, "exec cat > /w/out/x.jsonl", "", false, false},
		{"a subshell", "", x, "(cat > /w/out/x.jsonl)", "", false, false},
		{"a group", "", x, "{ cat > /w/out/x.jsonl; }", "", false, false},
		{"another descriptor", "", x, "cat 2> /w/out/x.jsonl", "", false, false},
		{"both outputs", "", x, "cat &> /w/out/x.jsonl", "", false, false},
		{"noclobber's >|", "", x, "cat >| /w/out/x.jsonl", "", false, false},
		{"a here-string", "", x, "cat <<< x > /w/out/x.jsonl", "", false, false},
		{"two files", "", "/w/out/y.jsonl", "cat > /w/out/x.jsonl > /w/out/y.jsonl", "", false, false},
		{"two here-documents", "", x, "cat > /w/out/x.jsonl <<A <<B\na\nA\nb\nB", "", false, false},
		{"tee and two files", "", "/w/out/y.jsonl", "tee /w/out/x.jsonl /w/out/y.jsonl", "", false, false},
		{"tee's other option", "", x, "tee -i /w/out/x.jsonl", "", false, false},
		{"tee -a twice", "", x, "tee -a -a /w/out/x.jsonl", "", false, false},
		{"tee with a redirection", "", x, "tee > /w/out/x.jsonl", "", false, false},
		{"cat with no file", "", x, "cat <<'EOF'\n> /w/out/x.jsonl\nEOF", "", false, false},
		{"a comment", "", x, "cat > /w/out/x.jsonl # note", "", false, false},
		{"a continued line", "", x, "cat \\\n> /w/out/x.jsonl", "", false, false},
		{"an open quote", "", x, "cat > '/w/out/x.jsonl", "", false, false},
		{"an open double quote", "", x, `cat > "/w/out/x.jsonl`, "", false, false},
		{"a > with nothing after it", "", x, "cat >", "", false, false},
		{"a variable", "", "/w/out/$x.jsonl", "cat > /w/out/$x.jsonl", "", false, false},
		{"a quoted variable", "", "/w/out/$x.jsonl", `cat > "/w/out/$x.jsonl"`, "", false, false},
		{"a quoted command's output", "", "/w/out/`date`.jsonl", "cat > \"/w/out/`date`.jsonl\"", "", false, false},
		{"a command's output", "", "/w/out/`date`.jsonl", "cat > /w/out/`date`.jsonl", "", false, false},
		{"a * glob", "", "/w/out/x*.jsonl", "cat > /w/out/x*.jsonl", "", false, false},
		{"a ? glob", "", "/w/out/x?.jsonl", "cat > /w/out/x?.jsonl", "", false, false},
		{"a [ glob", "", "/w/out/x[1].jsonl", "cat > /w/out/x[1].jsonl", "", false, false},
		{"a brace expansion", "", "/w/out/{a,b}.jsonl", "cat > /w/out/{a,b}.jsonl", "", false, false},
		{"home's ~", "/w", "/w/~/out/x.jsonl", "cat > ~/out/x.jsonl", "", false, false},
		{"an empty file name", "/w/out", "/w/out", "cat > ''", "", false, false},
		{"a .. in the file", "", x, "cat > /w/a/../out/x.jsonl", "", false, false},
		{"a .. in the directory", "/w", x, "cd /w/a/.. && cat > out/x.jsonl", "", false, false},
		{"a relative cd", "/w", "out/x.jsonl", "cd out && cat > x.jsonl", "", false, false},
		{"a cd with more words", "/w", x, "cd /w/out x cat > x.jsonl", "", false, false},
		{"a directory that is no whole path", "w/out", "w/out/x.jsonl", "cat > x.jsonl", "", false, false},
		{"echo", "", x, "echo > /w/out/x.jsonl", "", false, false},
		{"a here-document with no word", "", x, "cat > /w/out/x.jsonl <<", "", false, false},
		{"tee's -a after the file", "", x, "tee /w/out/x.jsonl -a", "", false, false},
		{"tee's other option alone", "/w/out", "/w/out/-i", "tee -i", "", false, false},
		{"a backslash at the line's end", "", x, "cat > /w/out/x.jsonl\\", "", false, false},
		{"a tab", "", x, "cat >\t/w/out/x.jsonl", "", false, true},
		{"a cd to a variable", "/w", "/w/$d/x.jsonl", "cd /w/$d && cat > x.jsonl", "", false, false},
		{"two cds", "/w", x, "cd /w && cd /w/out && cat > x.jsonl", "", false, false},
		{"a cd and ;", "/w", x, "cd /w/out; cat > x.jsonl", "", false, false},
		{"a pushd", "/w", x, "pushd /w/out && cat > x.jsonl", "", false, false},
		{"no directory", "", "x.jsonl", "cat > x.jsonl", "", false, false},
		{"a cd with nothing after it", "/w", "/w/out", "cd /w/out &&", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testStore(t)
			f := fileTools{harness: "kimi"}
			var evs []store.Event
			for i, session := range []string{"s1", "s1", "s2"} {
				at := t0.Add(time.Duration(i) * time.Hour)
				evs = append(evs, kimiReadMissing(&f, session, tc.path, at)...)
				call := shellCall(&f, session, tc.cwd, tc.line, tc.failed, at.Add(time.Minute))
				call[1].Summary = tc.result
				evs = append(evs, call...)
			}
			put(t, st, evs...)
			fs, err := Failures{}.Detect(context.Background(), st, week())
			if err != nil {
				t.Fatal(err)
			}
			if tc.writes && len(fs) != 0 || !tc.writes && (len(fs) != 1 || len(fs[0].Evidence) != 3) {
				t.Fatalf("writes %v, found %v", tc.writes, signatures(fs))
			}
		})
	}
}

// A relative file is read in the directory the shell call ran in: the workdir the call names, else the directory
// its session was in when it made the call, never the one its result reports. Hermes's terminal keeps a directory
// of its own, so only a workdir or a cd on the line says where it is. A background launch writes nothing.
func TestAShellRunsInItsCallsDirectory(t *testing.T) {
	const x = "/w/out/x.jsonl"
	long := "cat >> x.jsonl <<'EOF'\n" + strings.Repeat(`{"id":1,"verdict":"keep"}`+"\n", 20)
	cut, _ := json.Marshal(map[string]string{"command": long})
	cutCmd, _ := json.Marshal(map[string]string{"cmd": long})
	kc, _ := json.Marshal(map[string]string{"command": long})
	kimiCut := `{"cwd":"/w/out",` + string(kc[1:240]) + "…"
	for _, tc := range []struct {
		name, harness, tool, callCwd, resultCwd, input, result, path string
		writes                                                       bool
	}{
		{"the call's directory, not the result's", "kimi", "Bash", "/w/out", "/w/elsewhere", `{"command":"cat >> x.jsonl"}`, "", x, true},
		{"the result's directory is not the call's", "kimi", "Bash", "/w/elsewhere", "/w/out", `{"command":"cat >> x.jsonl"}`, "", x, false},
		{"a whole workdir", "opencode", "bash", "/w", "/w", `{"command":"cat >> x.jsonl","workdir":"/w/out"}`, "", x, true},
		{"a relative workdir", "opencode", "bash", "/w", "/w", `{"command":"cat >> x.jsonl","workdir":"out"}`, "", "out/x.jsonl", false},
		{"a relative workdir, not the session's directory", "opencode", "bash", "/w", "/w", `{"command":"cat >> x.jsonl","workdir":"out"}`, "", "/w/x.jsonl", false},
		{"a workdir with a ..", "opencode", "bash", "/w", "/w", `{"command":"cat >> x.jsonl","workdir":"/w/a/../out"}`, "", x, false},
		{"a Claude call cut in its here-document", "claude", "Bash", "/w/out", "/w/out", string(cut[:240]) + "…", "", x, true},
		{"Claude's background launch", "claude", "Bash", "/w/out", "/w/out", `{"command":"cat >> x.jsonl","run_in_background":true}`, "", x, false},
		{"a background launch the result tells", "claude", "Bash", "/w/out", "/w/out", `{"command":"cat >> x.jsonl"}`, "Command running in background with ID: b1", x, false},
		{"moved to the background after a timeout", "claude", "Bash", "/w/out", "/w/out", `{"command":"cat >> x.jsonl"}`,
			"Command did not complete within its 120s timeout and was moved to the background (ID: b1). Output is being written to: /w/t/b1.output.", x, false},
		{"backgrounded by hand", "claude", "Bash", "/w/out", "/w/out", `{"command":"cat >> x.jsonl"}`, "Command was manually backgrounded by user with ID: b1", x, false},
		{"Hermes's background start", "hermes", "terminal", "/w", "/w", `{"command":"cat >> x.jsonl","workdir":"/w/out"}`,
			`{"output": "Background process started", "session_id": "proc_1", "pid": 1, "exit_code": 0, "error": null}`, x, false},
		{"Hermes's yield to the background", "hermes", "terminal", "/w", "/w", `{"command":"cat >> x.jsonl","workdir":"/w/out"}`,
			`{"output": "", "exit_code": null, "error": null, "status": "yielded_to_background", "session_id": "proc_1"}`, x, false},
		{"Hermes's tracked background process", "hermes", "terminal", "/w", "/w", `{"command":"cat >> x.jsonl","workdir":"/w/out"}`,
			`{"output": "Started a tracked background process proc_1", "exit_code": 0, "error": null}`, x, false},
		{"Kimi's output naming a task_id", "kimi", "Bash", "/w", "/w", `{"command":"cat >> x.jsonl","cwd":"/w/out"}`, "Command executed successfully. task_id: t1", x, true},
		{"Kimi's background task, done already", "kimi", "Bash", "/w", "/w", `{"command":"cat >> x.jsonl","cwd":"/w/out"}`, "task_id: t1 pid: 9 description: write status: completed", x, false},
		{"Kimi's background task, notified", "kimi", "Bash", "/w", "/w", `{"command":"cat >> x.jsonl","cwd":"/w/out"}`,
			"The user moved this task to the background. automatic_notification: true", x, false},
		{"Kimi's run_in_background", "kimi", "Bash", "/w", "/w", `{"command":"cat >> x.jsonl","cwd":"/w/out","run_in_background":true}`, "", x, false},
		{"a Kimi call cut before its run_in_background", "kimi", "Bash", "/w", "/w", kimiCut,
			"task_id: t1 pid: 9 description: write status: completed automatic_notification: true", x, false},
		{"a Kimi call cut in its here-document", "kimi", "Bash", "/w", "/w", kimiCut, "Command executed successfully.", x, true},
		{"OpenCode's background", "opencode", "bash", "/w", "/w", `{"command":"cat >> x.jsonl","workdir":"/w/out","background":true}`, "", x, false},
		{"OpenCode's move to the background", "opencode", "bash", "/w", "/w", `{"command":"cat >> x.jsonl","workdir":"/w/out"}`, "Command moved to the background (shell ID: s1).", x, false},
		{"another harness's background words", "kimi", "Bash", "/w", "/w", `{"command":"cat >> x.jsonl","cwd":"/w/out"}`, "Command moved to the background (shell ID: s1).", x, true},
		{"Codex's JavaScript exec", "codex", "exec", "/w", "/w", `{"cmd":"cat >> x.jsonl","workdir":"/w/out"}`, "Process exited with code 0\nOutput:\n", x, false},
		{"a Codex call cut before its workdir", "codex", "exec_command", "/w/out", "/w/out", string(cutCmd[:240]) + "…", "Process exited with code 0\nOutput:\n", x, false},
		{"Kimi's cwd", "kimi", "Bash", "/w", "/w", `{"command":"cat >> x.jsonl","cwd":"/w/out"}`, "", x, true},
		{"a Kimi call cut before its cwd", "kimi", "Bash", "/w/out", "/w/out", string(cut[:240]) + "…", "", x, false},
		{"a pi call cut before its workdir", "pi", "bash", "/w/out", "/w/out", string(cut[:240]) + "…", "", x, false},
		{"Codex's workdir", "codex", "exec_command", "/w", "/w", `{"cmd":"cat >> x.jsonl","workdir":"/w/out"}`, "Process exited with code 0\nOutput:\n", x, true},
		{"a Codex command still running", "codex", "exec_command", "/w", "/w", `{"cmd":"cat >> x.jsonl","workdir":"/w/out"}`,
			"Chunk ID: 1\nWall time: 1.0 seconds\nProcess running with session ID 7\nOutput:\n", x, false},
		{"a cut call that may name a workdir", "opencode", "bash", "/w/out", "/w/out", string(cut[:240]) + "…", "", x, false},
		{"Hermes's terminal keeps its own directory", "hermes", "terminal", "/w/out", "/w/out", `{"command":"cat >> x.jsonl"}`, "", x, false},
		{"Hermes after a cd", "hermes", "terminal", "/w/elsewhere", "/w/elsewhere", `{"command":"cd /w/out && cat >> x.jsonl"}`, "", x, true},
		{"Hermes's workdir", "hermes", "terminal", "/w/elsewhere", "/w/elsewhere", `{"command":"cat >> x.jsonl","workdir":"/w/out"}`, "", x, true},
		{"Hermes's background launch", "hermes", "terminal", "/w", "/w", `{"command":"cat >> x.jsonl","workdir":"/w/out","background":true}`, "", x, false},
		{"a Grok foreground here-document", "grok", "bash", "/w", "/w", "{\"command\":\"cat > /w/out/x.jsonl <<'EOF'\\nx\\nEOF\"}", "", x, false},
		{"Claude's run_in_background false", "claude", "Bash", "/w/out", "/w/out", `{"command":"cat >> x.jsonl","run_in_background":false}`, "", x, true},
		{"a Codex command still running whose output names an exit code", "codex", "exec_command", "/w", "/w", `{"cmd":"tee x.jsonl","workdir":"/w/out"}`,
			"Chunk ID: 1\nWall time: 10.0 seconds\nProcess running with session ID 7\nOutput:\nexit code 0", x, false},
		{"Codex's older exit code", "codex", "exec_command", "/w", "/w", `{"cmd":"cat >> x.jsonl","workdir":"/w/out"}`, "Exit code: 0\nWall time: 0.1 seconds\nOutput:\n", x, true},
		{"PowerShell is not bash", "claude", "PowerShell", "/w/out", "/w/out", `{"command":"cat > x.jsonl"}`, "", x, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testStore(t)
			f := fileTools{harness: "kimi"}
			w := fileTools{harness: tc.harness}
			var evs []store.Event
			for i, session := range []string{"s1", "s1", "s2"} {
				at := t0.Add(time.Duration(i) * time.Hour)
				evs = append(evs, kimiReadMissing(&f, session, tc.path, at)...)
				pair := w.pair(session, tc.tool, tc.input, tc.result, false, at.Add(time.Minute))
				pair[0].Cwd, pair[1].Cwd = tc.callCwd, tc.resultCwd
				evs = append(evs, pair...)
			}
			put(t, st, evs...)
			fs, err := Failures{}.Detect(context.Background(), st, week())
			if err != nil {
				t.Fatal(err)
			}
			if tc.writes && len(fs) != 0 || !tc.writes && (len(fs) != 1 || len(fs[0].Evidence) != 3) {
				t.Fatalf("writes %v, found %v", tc.writes, signatures(fs))
			}
		})
	}
}

// The batch's own shape: each session appends to the file by its name alone, in the directory its call ran in.
func TestARelativeWriteIsReadInItsCallsDirectory(t *testing.T) {
	st := testStore(t)
	f := fileTools{harness: "kimi"}
	var evs []store.Event
	for i, session := range []string{"s1", "s2", "s3"} {
		dir := "/w/b"
		at := t0.Add(time.Duration(i) * time.Hour)
		read := kimiReadMissing(&f, session, dir+"/out.jsonl", at)
		for k := range read {
			read[k].Cwd = dir
		}
		evs = append(evs, read...)
		evs = append(evs, shellCall(&f, session, dir, "cat >> out.jsonl <<'EOF'\n{\"id\":1}\nEOF", false, at.Add(2*time.Minute))...)
	}
	put(t, st, evs...)
	if fs, err := (Failures{}).Detect(context.Background(), st, week()); err != nil || len(fs) != 0 {
		t.Fatalf("found %v, %v", signatures(fs), err)
	}
}

// A read that found no file waits an hour before it counts: a run whose window ends between the read and its
// session's write files nothing, so the case store holds no sighting the write would clear.
func TestAReadWaitsForItsWriteBeforeItCounts(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	f := claudeFiles
	const x = "/w/out/x.md"
	put(t, st, slices.Concat(f.readMissing("s1", x, t0), f.readMissing("s1", x, t0.Add(time.Hour)), f.readMissing("s2", x, t0.Add(2*time.Hour)))...)
	outs, _, err := Run(ctx, st, []Detector{Failures{}}, Window{Since: t0.Add(-24 * time.Hour), Until: t0.Add(2*time.Hour + 30*time.Minute)}, "test", false)
	if err != nil || len(outs) != 1 || len(outs[0].Filed) != 0 {
		t.Fatalf("a run before the last read settled: %+v, %v", outs, err)
	}
	put(t, st, slices.Concat(f.wrote("s1", x, t0.Add(10*time.Minute)), f.wrote("s1", x, t0.Add(time.Hour+10*time.Minute)),
		f.wrote("s2", x, t0.Add(2*time.Hour+10*time.Minute)))...)
	outs, _, err = Run(ctx, st, []Detector{Failures{}}, Window{Since: t0.Add(-24 * time.Hour), Until: t0.Add(4 * time.Hour)}, "test", false)
	if err != nil || len(outs) != 1 || len(outs[0].Filed) != 0 {
		t.Fatalf("a run that holds the writes: %+v, %v", outs, err)
	}
}

// A read is cleared only by its thread's write within the hour after it, so the verdict of a settled read is final:
// a write later than that clears nothing, and one before the read neither.
func TestAReadClearsOnlyOnAWriteWithinTheHour(t *testing.T) {
	st := testStore(t)
	f := claudeFiles
	const x = "/w/out/x.md"
	put(t, st, slices.Concat(
		f.readMissing("s1", x, t0), f.wrote("s1", x, t0.Add(time.Hour)),
		f.readMissing("s1", x, t0.Add(2*time.Hour)), f.wrote("s1", x, t0.Add(3*time.Hour+time.Minute)),
		f.readMissing("s2", x, t0), f.wrote("s2", x, t0.Add(61*time.Minute)),
		f.readMissing("s2", x, t0.Add(4*time.Hour)), f.wrote("s2", x, t0.Add(6*time.Hour)),
		// a write before the read and one within the hour; one within the hour and one long after
		f.wrote("s3", x, t0.Add(-10*time.Minute)), f.readMissing("s3", x, t0), f.wrote("s3", x, t0.Add(30*time.Minute)),
		f.readMissing("s3", x, t0), f.wrote("s3", x, t0.Add(3*time.Hour)))...)
	fs, err := Failures{}.Detect(context.Background(), st, week())
	if got, want := signatures(fs), []string{"failures/v2:miss:read:" + x + " 3"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("found %v, %v, want %v", got, err, want)
	}
}

// A read exactly an hour before the window's end still waits: its write at the hour's end would be the window's
// end, which the window does not hold.
func TestAReadAnHourBeforeTheWindowsEndStillWaits(t *testing.T) {
	st := testStore(t)
	f := claudeFiles
	put(t, st, slices.Concat(f.readMissing("s1", "/w/out/x.md", t0), f.readMissing("s1", "/w/out/x.md", t0),
		f.readMissing("s2", "/w/out/x.md", t0))...)
	edge := Window{Since: t0.Add(-time.Hour), Until: t0.Add(time.Hour + time.Second)}
	if fs, err := (Failures{}).Detect(context.Background(), st, edge); err != nil || len(fs) != 0 {
		t.Fatalf("at the hour's end: %v, %v", signatures(fs), err)
	}
	if fs, err := (Failures{}).Detect(context.Background(), st, Window{Since: edge.Since, Until: edge.Until.Add(500 * time.Microsecond)}); err != nil || len(fs) != 0 {
		t.Fatalf("under a millisecond later, which the store does not tell: %v, %v", signatures(fs), err)
	}
	if fs, err := (Failures{}).Detect(context.Background(), st, Window{Since: edge.Since, Until: edge.Until.Add(time.Millisecond)}); err != nil || len(fs) != 1 {
		t.Fatalf("a moment later: %v, %v", signatures(fs), err)
	}
}

// A not-found read whose call the store does not hold names no path, which is its key: it keys nothing, inside its
// hour or past it, so unrelated misses do not merge into one.
func TestAReadWithNoPathKeysNothing(t *testing.T) {
	st := testStore(t)
	put(t, st, result("s1", "Read", "r1", claudeMissing, t0), result("s1", "Read", "r2", claudeMissing, t0.Add(time.Minute)),
		result("s2", "Read", "r3", claudeMissing, t0.Add(2*time.Minute)))
	for _, until := range []time.Duration{30 * time.Minute, 2 * time.Hour} {
		if fs, err := (Failures{Recur: Recur{Events: 1}}).Detect(context.Background(), st, Window{Since: t0.Add(-time.Hour), Until: t0.Add(until)}); err != nil || len(fs) != 0 {
			t.Fatalf("until %v: %v, %v", until, signatures(fs), err)
		}
	}
}

// The mistakes log's own not-found read, which no transcript result holds, names no path: the log keeps no call, so
// it keys nothing, inside its hour or past it, while another of the log's rows counts at once.
func TestALoggedReadKeysNothing(t *testing.T) {
	st := testStore(t)
	logged := func(session string, at time.Time) store.Event {
		return ev("mistakes", session, "tool-error", store.ActorHarness, "Read", "Read: "+claudeMissing, "", at)
	}
	denied := func(session string, at time.Time) store.Event {
		return ev("mistakes", session, "deny", store.ActorHarness, "Write", "Write: ledger: this note names no source", "", at)
	}
	put(t, st, logged("s1", t0), logged("s1", t0.Add(time.Minute)), logged("s2", t0.Add(2*time.Minute)),
		denied("s1", t0), denied("s1", t0.Add(time.Minute)), denied("s2", t0.Add(2*time.Minute)))
	for _, until := range []time.Duration{30 * time.Minute, 2 * time.Hour} {
		fs, err := Failures{Recur: Recur{Events: 1}}.Detect(context.Background(), st, Window{Since: t0.Add(-time.Hour), Until: t0.Add(until)})
		if got, want := signatures(fs), []string{"failures/v2:guard:ledger:this note names no source 3"}; err != nil || !slices.Equal(got, want) {
			t.Fatalf("until %v: %v, %v, want %v", until, got, err, want)
		}
	}
}

// A write within the hour that the store holds late leaves a settled read a failure on the runs before it is
// stored, and the first run that holds it no longer counts the read.
func TestALateStoredWriteClearsASettledRead(t *testing.T) {
	st := testStore(t)
	f := claudeFiles
	const x = "/w/out/x.md"
	put(t, st, slices.Concat(f.readMissing("s1", x, t0), f.readMissing("s1", x, t0.Add(time.Hour)), f.readMissing("s2", x, t0.Add(2*time.Hour)))...)
	early := Window{Since: t0.Add(-time.Hour), Until: t0.Add(3*time.Hour + 2*time.Second)}
	if fs, err := (Failures{}).Detect(context.Background(), st, early); err != nil || len(fs) != 1 || len(fs[0].Evidence) != 3 {
		t.Fatalf("before the writes are stored: %v, %v", signatures(fs), err)
	}
	put(t, st, slices.Concat(f.wrote("s1", x, t0.Add(30*time.Minute)), f.wrote("s1", x, t0.Add(90*time.Minute)),
		f.wrote("s2", x, t0.Add(150*time.Minute)))...)
	if fs, err := (Failures{}).Detect(context.Background(), st, early); err != nil || len(fs) != 0 {
		t.Fatalf("once they are: %v, %v", signatures(fs), err)
	}
}

// sighting is an incident-seen event as the incidents source writes it.
func sighting(incident, text string, fresh int, first bool, firstSeen time.Time, at time.Time) store.Event {
	seq++
	m := fmt.Sprintf(`{"incident":%q,"new":%d,"status":"reported"`, incident, fresh)
	if first {
		m += `,"first":true`
		if !firstSeen.IsZero() {
			m += fmt.Sprintf(`,"first_seen":%q`, firstSeen.UTC().Format(time.RFC3339Nano))
		}
	}
	return store.Event{Source: store.Incidents, SourceKey: fmt.Sprintf("%s@%d", incident, seq), TS: at, Actor: store.ActorDetector,
		Kind: "incident-seen", Summary: text, Meta: m + "}"}
}

func incident(id, text, status string, at time.Time) store.Event {
	return store.Event{Source: store.Incidents, SourceKey: id, TS: at, Actor: store.ActorDetector, Kind: "incident", Summary: text,
		Meta: fmt.Sprintf(`{"status":%q}`, status)}
}

// An incident counts its sightings' repeats, ten in the window. One closed or resolved now, as its own event says,
// counts for nothing, whatever its sightings said; a first sighting holds the incident's whole count, which counts
// only when the incident was first seen in the window.
func TestIncidentsCountTheirSightings(t *testing.T) {
	st := testStore(t)
	dns := "httpx.ConnectError: [Errno -3] Temporary failure in name resolution"
	put(t, st,
		incident("i1", dns, "reported", t0.Add(time.Hour)),
		sighting("i1", dns, 6, true, t0.Add(-time.Hour), t0), sighting("i1", dns, 6, false, time.Time{}, t0.Add(time.Hour)),
		// open when seen, closed since
		incident("i2", "a network drops", "closed", t0.Add(time.Hour)),
		sighting("i2", "a network drops", 5, true, t0, t0), sighting("i2", "a network drops", 25, false, time.Time{}, t0.Add(time.Hour)),
		// first seen forty days ago, four hundred repeats since: seen once this week
		incident("i3", "the bot keeps reconnecting", "reported", t0),
		sighting("i3", "the bot keeps reconnecting", 400, true, t0.Add(-40*24*time.Hour), t0),
		// a first sighting that says nothing of when it was first seen
		incident("i4", "the disk fills", "reported", t0),
		sighting("i4", "the disk fills", 50, true, time.Time{}, t0),
		incident("i5", "a queue backs up", "resolved", t0.Add(time.Hour)),
		sighting("i5", "a queue backs up", 12, true, t0, t0),
		// a sighting with no incident: an older build's
		store.Event{Source: store.Incidents, SourceKey: "old@1", TS: t0, Actor: store.ActorDetector, Kind: "incident-seen", Summary: "old", Meta: `{"new":90}`},
	)
	fs, err := Failures{}.Detect(context.Background(), st, week())
	if err != nil {
		t.Fatal(err)
	}
	if got := signatures(fs); !slices.Equal(got, []string{"failures/v2:incident:httpx.connecterror: [errno -N] temporary failure in name resolution 2"}) {
		t.Fatalf("found %v", got)
	}
}

// An incident's sightings are keyed by its signature, the whole of it: two whose text opens with one long log line
// are two, and one signature seen in two incidents is one. A sighting stored before sightings kept the signature takes
// its incident's; with none on either it keeps the key of its text.
func TestIncidentsAreKeyedByTheirSignature(t *testing.T) {
	st := testStore(t)
	line := "ERROR [job-<id>] pipeline.step_runner: Step shell exited with an error after <n>s: "
	disk, dns, refused, gone := line+"No space left on device", line+"Temporary failure in name resolution", line+"Connection refused", line+"Broken pipe"
	signed := func(e store.Event, sig string) store.Event {
		e.Meta = strings.TrimSuffix(e.Meta, "}") + fmt.Sprintf(`,"signature":%q}`, sig)
		return e
	}
	put(t, st,
		incident("i1", disk, "reported", t0), signed(sighting("i1", disk, 6, false, time.Time{}, t0), disk),
		incident("i2", disk, "reported", t0), signed(sighting("i2", disk, 6, false, time.Time{}, t0.Add(time.Minute)), disk),
		incident("i3", dns, "reported", t0), signed(sighting("i3", dns, 12, false, time.Time{}, t0), dns),
		// a sighting from before: its incident's own event, read again since, has the signature
		signed(incident("i4", refused, "reported", t0), refused), sighting("i4", refused, 10, false, time.Time{}, t0),
		// neither has it
		incident("i5", gone, "reported", t0), sighting("i5", gone, 10, false, time.Time{}, t0),
	)
	fs, err := Failures{}.Detect(context.Background(), st, week())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"failures/v2:incident:error [job-<id>] pipeline.step_runner: step shell exited with an error after 1", // cut at 80, as before
		"failures/v2:incident:error [job-<id>] pipeline.step_runner: step shell exited with an error after <n>s: connection refused 1",
		"failures/v2:incident:error [job-<id>] pipeline.step_runner: step shell exited with an error after <n>s: no space left on device 2",
		"failures/v2:incident:error [job-<id>] pipeline.step_runner: step shell exited with an error after <n>s: temporary failure in name resolution 1",
	}
	if got := signatures(fs); !slices.Equal(got, want) {
		t.Fatalf("found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, f := range fs {
		if !strings.HasPrefix(f.Title, "An incident keeps recurring: error [job-<id>] pipeline.step_runner: step shell exited with an error") {
			t.Errorf("title %q", f.Title)
		}
	}
}

// A finding files at most MaxEvidence of its newest sightings on a run.
func TestAFindingFilesItsNewestEvidence(t *testing.T) {
	st := testStore(t)
	deny := "<tool_use_error>fence-guard: a process match on 'x' takes its own shell too"
	var evs []store.Event
	for i := 0; i < MaxEvidence+1; i++ {
		evs = append(evs, toolError(fmt.Sprint("s", i%2), "Bash", deny, t0.Add(time.Duration(i)*time.Minute)))
	}
	put(t, st, append(evs, caughtUp(t0.Add(5*time.Hour)))...)
	fs, err := Failures{}.Detect(context.Background(), st, week())
	if err != nil || len(fs) != 1 || len(fs[0].Evidence) != MaxEvidence {
		t.Fatalf("%d findings, %v", len(fs), err)
	}
	if !fs[0].Evidence[0].At.Equal(t0.Add(time.Duration(MaxEvidence)*time.Minute)) || !fs[0].Evidence[MaxEvidence-1].At.Equal(t0.Add(time.Minute)) {
		t.Fatalf("not the newest: %v .. %v", fs[0].Evidence[0].At, fs[0].Evidence[MaxEvidence-1].At)
	}
}

// The owner's turn is read with the agent's last words before it: what he pushes back on, hands back, says does
// not hold, nudges or says again.
func TestAnOwnerTurnIsReadWithTheAgentsLastWords(t *testing.T) {
	for _, c := range []struct{ owner, agent, want string }{
		{"i never said that, why do you think so?", "Per your rule, the reviewer must be another model.", "attribution"},
		{"you can do as you think", "I rewrote one repo. Should I rewrite the other two, or none?", "handback"},
		{"why you need me to run it?", "It is ready… To finish, please run `make deploy` in your terminal.", "handback"},
		// a result he says does not hold is not keyed: the words of a claim name a plan or a condition as often
		{"it still doesnt work, same error", "The fix is in… Both tests pass and the page is live.", ""},
		{"are you off?", "The sweep runs now… I'll report when it finishes.", "stopped"},
		{"thanks, looks good", "Both tests pass and the page is live.", ""},
		{"why is the cache this big?", "The cache holds 40 GB of wheels.", ""},
		{"continue", "Here is the plan.", ""},
	} {
		if got := OwnerClass(c.owner, c.agent, nil); got != c.want {
			t.Errorf("%q after %q: %q, want %q", c.owner, c.agent, got, c.want)
		}
	}
	if got := OwnerClass("send the build to the test phone again please", "", []string{"please send the build to the test phone"}); got != "repeat" {
		t.Errorf("a turn he repeats: %q", got)
	}
	// five words he shares with what he said are a repeat; four are not
	if got := OwnerClass("ship the beta build today", "", []string{"ship the beta build today"}); got != "repeat" {
		t.Errorf("five words again: %q", got)
	}
	if got := OwnerClass("ship the beta build", "", []string{"ship the beta build"}); got != "" {
		t.Errorf("four words again: %q", got)
	}
	// half the words in common is no repeat
	if got := OwnerClass("alpha beta gamma delta epsilon zeta", "", []string{"alpha beta gamma delta eta theta"}); got != "" {
		t.Errorf("half the words again: %q", got)
	}
}

func ownerTurn(session, text string, at time.Time) store.Event {
	return ev(store.Transcripts, session, "owner_text", store.ActorOwner, "", text, `{"input_kind":"typed"}`, at)
}

func agentSays(session, text string, at time.Time) store.Event {
	return ev(store.Transcripts, session, "agent_text", store.ActorAgent, "", text, "", at)
}

// The owner's turns of one kind in two sessions are a finding. A program's text is never his: a configured wake
// loop's, a long template sent in three sessions, the same text in two sessions within 2 s; one turn the transcript
// holds twice counts once; a subagent's thread and another actor's text are not his turns. A turn of his that opens
// with momentum's marker holds his own words after it, and a short nudge he types in three sessions is his.
func TestOwnerBurdenIsFoundInHisOwnWords(t *testing.T) {
	st := testStore(t)
	ask := "The build is ready. Should I deploy it now?"
	sub := ownerTurn("j", "why do you ask, you can decide", t0.Add(time.Minute))
	sub.Agent = "sub-1"
	other := ownerTurn("k", "why do you ask, you can decide", t0.Add(time.Minute))
	other.Actor = store.ActorHarness
	template := "scheduled pass: why do you ask me, you decide which item goes first"
	put(t, st,
		agentSays("a", ask, t0), ownerTurn("a", "why do you ask, you can decide", t0.Add(time.Minute)),
		ownerTurn("a", "why do you ask, you can decide", t0.Add(90*time.Second)), // the same turn recorded twice
		agentSays("a", ask, t0.Add(time.Hour)), ownerTurn("a", "no need to ask me that, do it", t0.Add(time.Hour+time.Minute)),
		agentSays("b", ask, t0), ownerTurn("b", "up to you, why ask", t0.Add(2*time.Minute)),
		// his words after momentum's marker
		agentSays("c", ask, t0), ownerTurn("c", "[momentum] why stop, you can decide", t0.Add(time.Minute)),
		// the same handback, typed by programs
		agentSays("d", ask, t0), ownerTurn("d", "Ping id=1 why stop, you can decide", t0.Add(time.Minute)),
		agentSays("e", ask, t0), ownerTurn("e", template, t0.Add(time.Minute)),
		agentSays("f", ask, t0), ownerTurn("f", template, t0.Add(2*time.Hour)),
		agentSays("g", ask, t0), ownerTurn("g", template, t0.Add(3*time.Hour)),
		agentSays("h", ask, t0), ownerTurn("h", "why, you decide this", t0.Add(4*time.Hour)),
		agentSays("i", ask, t0), ownerTurn("i", "why, you decide this", t0.Add(4*time.Hour+time.Second)),
		agentSays("j", ask, t0), sub, agentSays("k", ask, t0), other,
	)
	fs, err := OwnerBurden{Programs: Programs{Prefixes: []string{"Ping id="}}}.Detect(context.Background(), st, week())
	if err != nil {
		t.Fatal(err)
	}
	if got := signatures(fs); !slices.Equal(got, []string{"owner-burden/v1:handback 4"}) {
		t.Fatalf("found %v", got)
	}

	// a short nudge he types in three sessions is his, not a template
	st2 := testStore(t)
	wait := "The sweep runs now… I'll report when it finishes."
	for i, s := range []string{"x", "y", "z"} {
		put(t, st2, agentSays(s, wait, t0), ownerTurn(s, "are you off?", t0.Add(time.Duration(i+1)*time.Hour)))
	}
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st2, week()); err != nil || !slices.Equal(signatures(fs), []string{"owner-burden/v1:stopped 3"}) {
		t.Fatalf("his own nudges: %v %v", signatures(fs), err)
	}
}

// A turn of his with none of his words (an image or an attached resource he sent alone) answers the
// agent's last words as any turn does: the next turn's look back starts at it, so what the agent asked before it is
// not read again. It is never classed itself.
func TestAnEmptyOwnerTurnBoundsTheLookBack(t *testing.T) {
	ask := "The build is ready. Should I deploy it now?"
	for _, empty := range []bool{false, true} {
		st := testStore(t)
		for i, s := range []string{"a", "b", "c"} {
			at := t0.Add(time.Duration(i) * time.Hour)
			put(t, st, agentSays(s, ask, at))
			if empty {
				put(t, st, ownerTurn(s, "", at.Add(time.Minute)))
			}
			put(t, st, ownerTurn(s, "up to you, why ask", at.Add(2*time.Minute)))
		}
		var want []string
		if !empty {
			want = []string{"owner-burden/v1:handback 3"}
		}
		if fs, err := (OwnerBurden{}).Detect(context.Background(), st, week()); err != nil || !slices.Equal(signatures(fs), want) {
			t.Fatalf("with an empty turn before his answer %v: %v %v, want %v", empty, signatures(fs), err, want)
		}
	}
}

// A message another session sent into a session is stored as agent text, a harness line or by its origin, but it is
// not the agent's words. His turn after one is read with the agent's reply before it, however many came between,
// and a message alone since his turn before leaves nothing to read it with: its own words handing him a step are
// not the agent's. A reply of the model's that opens as a peer message does is the agent's words.
func TestAPeerMessageIsNotTheAgentsLastWords(t *testing.T) {
	ask := "The build is ready. Should I deploy it now?"
	peer := func(session, text, why string, at time.Time) store.Event {
		return ev(store.Transcripts, session, "agent_text", store.ActorAgent, "", text, fmt.Sprintf(`{"why":%q}`, why), at)
	}
	tag := func(name string) string { return "<" + name + " from=\"neutral\">" } // built from parts: the file holds no tag
	msgs := []struct{ text, why string }{
		{tag("cross-session-message") + "the review is posted", "harness line"},
		{tag("agent-message") + "the review is posted", "harness line"},
		{"Another Claude session sent a message: the review is posted", "harness line"},
		{"the review is posted", "origin peer"},
	}
	st := testStore(t)
	for i, s := range []string{"a", "b", "c", "d"} {
		at := t0.Add(time.Duration(i) * time.Hour)
		put(t, st, agentSays(s, ask, at), peer(s, msgs[i].text, msgs[i].why, at.Add(time.Minute)), ownerTurn(s, "up to you, why ask", at.Add(2*time.Minute)))
	}
	at := t0.Add(5 * time.Hour)
	put(t, st, agentSays("e", ask, at), ownerTurn("e", "up to you, why ask", at.Add(time.Minute)))
	for j := range 10 { // more than one read of the newest
		put(t, st, peer("e", msgs[0].text, msgs[0].why, at.Add(time.Duration(j+1)*time.Second)))
	}
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st, week()); err != nil || !slices.Equal(signatures(fs), []string{"owner-burden/v1:handback 5"}) {
		t.Errorf("his answers to the agent's asks: %v %v", signatures(fs), err)
	}
	st2 := testStore(t)
	for i, s := range []string{"x", "y", "z"} {
		at := t0.Add(time.Duration(i) * time.Hour)
		put(t, st2, ownerTurn(s, "tag the release", at), agentSays(s, "Tagging it.", at.Add(time.Minute)),
			peer(s, tag("cross-session-message")+"Should I take the release notes too?", "harness line", at.Add(2*time.Minute)),
			ownerTurn(s, "why ask me, you decide", at.Add(3*time.Minute)))
	}
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st2, week()); err != nil || len(fs) != 0 {
		t.Fatalf("a message's own words read as the agent's: %v %v", signatures(fs), err)
	}
	// With no reply of the agent's since his turn before, the message is all there is, and it is still not the agent's.
	st3 := testStore(t)
	for i, s := range []string{"x", "y", "z"} {
		at := t0.Add(time.Duration(i) * time.Hour)
		put(t, st3, ownerTurn(s, "tag the release", at),
			peer(s, tag("cross-session-message")+"Should I take the release notes too?", "harness line", at.Add(time.Minute)),
			ownerTurn(s, "why ask me, you decide", at.Add(2*time.Minute)))
	}
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st3, week()); err != nil || len(fs) != 0 {
		t.Fatalf("a message alone since his turn before read as the agent's: %v %v", signatures(fs), err)
	}
	// Only a harness line in a peer message's form is one. The model's own reply that opens the same way is its words,
	// with no meta as the store keeps a reply or with meta of its own, as it keeps a failed turn's.
	st4 := testStore(t)
	relayed := "Another Claude session sent a message, and the build is ready. Should I deploy it now?"
	for i, meta := range []string{"", `{"is_error":true}`, `{"is_error":true}`} {
		s, at := string(rune('a'+i)), t0.Add(time.Duration(i)*time.Hour)
		put(t, st4, ev(store.Transcripts, s, "agent_text", store.ActorAgent, "", relayed, meta, at), ownerTurn(s, "up to you, why ask", at.Add(time.Minute)))
	}
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st4, week()); err != nil || !slices.Equal(signatures(fs), []string{"owner-burden/v1:handback 3"}) {
		t.Fatalf("the model's reply in a peer message's form: %v %v", signatures(fs), err)
	}
}

// A turn is read with the agent's last words since his turn before it, within 6 hours: words he answered once are
// not read again, and words from longer ago are not what he answers. Three turns of one kind in one session are no
// finding; a turn he repeats a day later is read against what he said that day.
func TestAnOwnerTurnIsReadOnceAgainstWhatHeAnswers(t *testing.T) {
	st := testStore(t)
	ask := "The build is ready. Should I deploy it now?"
	put(t, st,
		// three turns after one ask: only the first answers it
		agentSays("a", ask, t0), ownerTurn("a", "why ask me", t0.Add(time.Minute)), ownerTurn("a", "just do it, you decide", t0.Add(5*time.Minute)),
		ownerTurn("a", "why do you still wait", t0.Add(20*time.Minute)),
		agentSays("b", ask, t0), ownerTurn("b", "up to you, why ask", t0.Add(2*time.Minute)),
		agentSays("c", ask, t0), ownerTurn("c", "up to you, why ask", t0.Add(7*time.Hour)), // past the look back
	)
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st, week()); err != nil || len(fs) != 0 {
		t.Fatalf("one step-in counted per turn after it: %v %v", signatures(fs), err)
	}
	// three of one kind in one session, each after its own ask, are no finding; in two sessions they are
	st1 := testStore(t)
	for i := 0; i < 3; i++ {
		at := t0.Add(time.Duration(i) * time.Hour)
		put(t, st1, agentSays("a", ask, at), ownerTurn("a", "up to you, why ask", at.Add(time.Minute)))
	}
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st1, week()); err != nil || len(fs) != 0 {
		t.Fatalf("one session's: %v %v", signatures(fs), err)
	}
	put(t, st1, agentSays("b", ask, t0.Add(30*time.Minute)), ownerTurn("b", "up to you, why ask", t0.Add(31*time.Minute)))
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st1, week()); err != nil || !slices.Equal(signatures(fs), []string{"owner-burden/v1:handback 4"}) {
		t.Fatalf("two sessions': %v %v", signatures(fs), err)
	}
	st2 := testStore(t)
	say := func(s, what string) string { return "send the " + what + " notes to the list before you tag" }
	for _, s := range []string{"x", "y"} {
		put(t, st2, ownerTurn(s, say(s, s+"-release"), t0), ownerTurn(s, say(s, s+"-release")+" it", t0.Add(20*time.Hour)))
	}
	put(t, st2, ownerTurn("z", say("z", "z-release"), t0.Add(-2*24*time.Hour)), ownerTurn("z", say("z", "z-release")+" it", t0.Add(time.Hour)))
	fs, err := OwnerBurden{}.Detect(context.Background(), st2, week())
	if err != nil || len(fs) != 0 {
		t.Fatalf("two repeats in two sessions are under three: %v %v", signatures(fs), err)
	}
	put(t, st2, ownerTurn("w", say("w", "w-release"), t0.Add(2*time.Hour)), ownerTurn("w", say("w", "w-release")+" it", t0.Add(3*time.Hour)))
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st2, week()); err != nil || !slices.Equal(signatures(fs), []string{"owner-burden/v1:repeat 3"}) {
		t.Fatalf("three repeats in three sessions, one past a day not counted: %v %v", signatures(fs), err)
	}
}

// Only the window's turns are read for what he steps in on (those before it only for what he repeats), and only a
// session's own agent's words: a subagent's words are not what he answers.
func TestOwnerBurdenReadsTheWindowsTurnsAndTheSessionsOwnWords(t *testing.T) {
	st := testStore(t)
	ask := "The build is ready. Should I deploy it now?"
	w := week()
	before := w.Since.Add(-2 * time.Hour)
	subAsk := agentSays("c", ask, t0)
	subAsk.Agent = "sub-1"
	put(t, st,
		agentSays("a", ask, before), ownerTurn("a", "up to you, why ask", before.Add(time.Minute)),
		agentSays("b", ask, t0), ownerTurn("b", "up to you, why ask", t0.Add(time.Minute)),
		subAsk, ownerTurn("c", "up to you, why ask", t0.Add(10*time.Minute)),
		agentSays("d", ask, t0), ownerTurn("d", "up to you, why ask", t0.Add(20*time.Minute)),
	)
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st, w); err != nil || len(fs) != 0 {
		t.Fatalf("a turn before the window or after a subagent's words counted: %v %v", signatures(fs), err)
	}
	put(t, st, agentSays("e", ask, t0), ownerTurn("e", "up to you, why ask", t0.Add(30*time.Minute)))
	if fs, err := (OwnerBurden{}).Detect(context.Background(), st, w); err != nil || !slices.Equal(signatures(fs), []string{"owner-burden/v1:handback 3"}) {
		t.Fatalf("three in the window: %v %v", signatures(fs), err)
	}
}

// A program's text: one turn recorded twice within 2 minutes of the one before it (the first of a run of them
// counts), a configured prefix, the same text in two sessions within 2 seconds, a long text in three sessions of the
// window (sessions before it do not count).
func TestProgramsMarkWhatAProgramTyped(t *testing.T) {
	p := Programs{Prefixes: []string{"Ping id="}}
	long := "scheduled pass: take the next item and go on with its open work"
	turns := []store.Event{
		ownerTurn("a", "go on", t0), ownerTurn("a", "go on", t0.Add(90*time.Second)), ownerTurn("a", "go on", t0.Add(210*time.Second)),
		ownerTurn("b", "Ping id=7 look at the queue", t0),
		ownerTurn("c", "is it done", t0), ownerTurn("d", "is it done", t0.Add(time.Second)), ownerTurn("e", "is it done", t0.Add(4*time.Second)),
		ownerTurn("f", long, t0.Add(-2*24*time.Hour)), ownerTurn("g", long, t0), ownerTurn("h", long, t0.Add(time.Hour)),
		ownerTurn("i", long+" now", t0), ownerTurn("j", long+" now", t0.Add(time.Hour)), ownerTurn("k", long+" now", t0.Add(2*time.Hour)),
	}
	slices.SortStableFunc(turns, func(a, b store.Event) int { return a.TS.Compare(b.TS) })
	marked := p.Of(turns, week().Since)
	var got []string
	for i, t := range turns {
		if marked[i] {
			got = append(got, fmt.Sprintf("%s@%s", t.Session, t.TS.Sub(t0)))
		}
	}
	slices.Sort(got)
	want := []string{"a@1m30s", "b@0s", "c@0s", "d@1s", "i@0s", "j@1h0m0s", "k@2h0m0s"}
	if !slices.Equal(got, want) {
		t.Fatalf("marked %v\nwant %v", got, want)
	}
}

// Supervision's own record is read for what it gave up on (a finding at once) and the messages that did not land
// or failed again; the sessions' phase events for the waits on the owner past the owner window, but an automated
// run's, and only waits on him.
func TestSessionsAreFoundInSupervisionsOwnRecord(t *testing.T) {
	st := testStore(t)
	sup := func(session, kind, meta string, at time.Time) store.Event {
		return ev(store.Supervise, session, kind, store.ActorDetector, "", "x", meta, at)
	}
	wait := func(session, from, kind string, mins int, auto bool, at time.Time) store.Event {
		return ev(store.Sessions, session, "phase", store.ActorHarness, "", "x",
			fmt.Sprintf(`{"from":%q,"to":"working","for_ms":%d,"from_ask_kind":%q,"auto":%v}`, from, mins*60_000, kind, auto), at)
	}
	put(t, st,
		sup("a", "case", `{"rule":"transient","why":"four tries without a turn that worked: the API stays down"}`, t0),
		sup("b", "case", `{"rule":"transient","going":true,"why":"4 messages did not move it; it keeps trying"}`, t0), // not a give-up
		sup("a", "outcome", `{"rule":"promise","result":"failed again"}`, t0), sup("b", "outcome", `{"rule":"promise","result":"failed again"}`, t0),
		sup("b", "outcome", `{"rule":"promise","result":"failed again"}`, t0.Add(time.Hour)),
		// the transient rule's failed again is the provider's, not a finding; its message that did not land is one
		sup("a", "outcome", `{"rule":"transient","result":"failed again"}`, t0), sup("b", "outcome", `{"rule":"transient","result":"failed again"}`, t0),
		sup("b", "outcome", `{"rule":"transient","result":"failed again"}`, t0.Add(time.Hour)),
		sup("a", "outcome", `{"rule":"transient","result":"not delivered"}`, t0), sup("b", "outcome", `{"rule":"transient","result":"not delivered"}`, t0),
		sup("b", "outcome", `{"rule":"transient","result":"not delivered"}`, t0.Add(time.Hour)),
		sup("c", "outcome", `{"rule":"promise","result":"worked"}`, t0), sup("d", "outcome", `{"rule":"promise","result":"worked"}`, t0),
		sup("e", "outcome", `{"rule":"promise","result":"worked"}`, t0),
		wait("a", "needs_you", "permission", 40, false, t0), wait("b", "needs_you", "permission", 20, false, t0),
		wait("b", "needs_you", "permission", 90, false, t0.Add(time.Hour)),
		wait("c", "needs_you", "question", 40, true, t0), wait("d", "needs_you", "question", 40, true, t0), wait("e", "needs_you", "question", 40, true, t0),
		wait("f", "needs_you", "plan", 5, false, t0), wait("g", "needs_you", "plan", 5, false, t0), wait("h", "needs_you", "plan", 5, false, t0),
		wait("i", "idle", "plan", 60, false, t0), wait("j", "idle", "plan", 60, false, t0), wait("k", "idle", "plan", 60, false, t0),
	)
	fs, err := Sessions{}.Detect(context.Background(), st, week())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"sessions/v1:gave-up:transient:four-tries-without-a-turn-that-worked 1", "sessions/v1:outcome:promise:failed-again 3",
		"sessions/v1:outcome:transient:not-delivered 3", "sessions/v1:waited:permission 3"}
	if got := signatures(fs); !slices.Equal(got, want) {
		t.Fatalf("found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// An access wait (a usage limit with a stated reset) that supervision held and resumed on its first try is not a
// case, though the phase scan kept the session in needs_you for hours. A stop its rule resumed on a later try, or
// whose message did not work, still is one.
func TestSessionsWaitResolvedOnFirstTryIsNotACase(t *testing.T) {
	st := testStore(t)
	stopAt := t0
	wait := func(session string, start time.Time, mins int) store.Event {
		return ev(store.Sessions, session, "phase", store.ActorHarness, "", "x",
			fmt.Sprintf(`{"from":"needs_you","to":"needs_you","for_ms":%d,"from_ask_kind":"error","auto":false}`, mins*60_000), start.Add(time.Duration(mins)*time.Minute))
	}
	rule := "access"
	act := func(session string, try int, at time.Time) store.Event {
		e := ev(store.Supervise, session, "act", store.ActorAgent, "", "x",
			fmt.Sprintf(`{"rule":%q,"try":%d,"stop_at":%d}`, rule, try, stopAt.UnixMilli()), at)
		return e
	}
	outcome := func(of store.Event, result string, at time.Time) store.Event {
		return ev(store.Supervise, of.Session, "outcome", store.ActorDetector, "", "x",
			fmt.Sprintf(`{"of":%q,"rule":%q,"result":%q}`, of.SourceKey, rule, result), at)
	}
	var evs []store.Event
	for _, s := range []string{"a", "b", "c", "d"} {
		for i := 0; i < 6; i++ {
			evs = append(evs, wait(s, stopAt.Add(time.Duration(i)*30*time.Minute), 30))
		}
	}
	sent := stopAt.Add(3 * time.Hour)
	aa, ab, ac := act("a", 1, sent), act("b", 1, sent), act("c", 2, sent)
	evs = append(evs, aa, ab, ac, outcome(aa, "worked", sent.Add(time.Minute)), outcome(ab, "failed again", sent.Add(time.Minute)),
		outcome(ac, "worked", sent.Add(time.Minute)))
	rule = "transient"      // the one rule with this outcome
	ad := act("d", 1, sent) // its turn did work before it met the error again: the message ended this stop
	evs = append(evs, ad, outcome(ad, "worked, then failed again", sent.Add(time.Minute)))
	put(t, st, evs...)
	fs, err := Sessions{}.Detect(context.Background(), st, week())
	if err != nil {
		t.Fatal(err)
	}
	// only b (its first try failed) and c (resolved on the second try) count: 6 waits each, in two sessions
	for _, f := range fs {
		if f.Signature != "sessions/v1:waited:error" || len(f.Evidence) != 12 {
			t.Fatalf("unexpected finding %s with %d events", f.Signature, len(f.Evidence))
		}
	}
	if len(fs) != 1 {
		t.Fatalf("found %d findings, want the one for b and c", len(fs))
	}
}

// accessWait is the access rule's wait event for a stop as the last supervise run that held the stop, at seen, left
// it: every run rewrites the one event of a stop and try. at is when the rule resumes the stop.
func accessWait(session, errText string, stopAt, at, seen time.Time) store.Event {
	return accessWaitTry(session, errText, 1, stopAt, at, seen)
}

// accessWaitTry is accessWait for the stop of a later try.
func accessWaitTry(session, errText string, try int, stopAt, at, seen time.Time) store.Event {
	m, _ := json.Marshal(map[string]any{"rule": "access", "try": try, "why": "x", "stop_at": stopAt.UnixMilli(), "at": at.UnixMilli(),
		"error": errText})
	return store.Event{Source: store.Supervise, SourceKey: fmt.Sprintf("%s@%d#%s#%s#%d", session, stopAt.UnixMilli(), "access", "wait", try),
		TS: seen, Session: session, Harness: "claude", Actor: store.ActorDetector, Kind: "wait", Summary: "x", Meta: string(m)}
}

// needsYou is the phase event that saw a session's wait on its owner end: in needs_you, asking kind, from start to
// end, and then in phase to.
func needsYou(session, kind, to string, start, end time.Time) store.Event {
	return ev(store.Sessions, session, "phase", store.ActorHarness, "", "x",
		fmt.Sprintf(`{"from":"needs_you","to":%q,"for_ms":%d,"from_ask_kind":%q}`, to, end.Sub(start).Milliseconds(), kind), end)
}

// limitHit is the error of a usage limit that states when it resets.
func limitHit(reset time.Time) string {
	return "You've hit your weekly limit · resets " + reset.UTC().Format("Jan 2, 3:04pm") + " (UTC)"
}

// heldStops are n stops of a session on a usage limit that each wakeup of its loop meets again, every half hour
// from start: each a piece in needs_you of its own, and the access wait the last run before the next stop left.
func heldStops(session, limit string, start time.Time, n int, at time.Time) []store.Event {
	var evs []store.Event
	for i := range n {
		stop := start.Add(time.Duration(i) * 30 * time.Minute)
		next := stop.Add(30 * time.Minute)
		evs = append(evs, needsYou(session, "error", "needs_you", stop, next), accessWait(session, limit, stop, at, next.Add(-time.Minute)))
	}
	return evs
}

// A usage limit that states a reset four days away stops two sessions, every wakeup of their loops meets it again,
// and the access rule holds each stop for the reset with no message: nothing waits on the owner, before a restart
// ends the last stop or after it.
func TestSessionsStopHeldForAStatedResetIsNotACase(t *testing.T) {
	st := testStore(t)
	reset := t0.Add(4 * 24 * time.Hour)
	limit, at := limitHit(reset), reset.Add(time.Minute)
	const n = 8
	last := t0.Add(n * 30 * time.Minute) // the stop the restart ends
	for _, s := range []string{"a", "b"} {
		put(t, st, heldStops(s, limit, t0, n, at)...)
		put(t, st, accessWait(s, limit, last, at, last.Add(10*time.Minute)))
	}
	none := func(when string) {
		t.Helper()
		fs, err := Sessions{}.Detect(context.Background(), st, week())
		if err != nil {
			t.Fatal(err)
		}
		if len(fs) > 0 {
			t.Fatalf("%s: found %v, want nothing", when, signatures(fs))
		}
	}
	none("before the restart")
	restart := last.Add(20 * time.Minute)
	for _, s := range []string{"a", "b"} {
		put(t, st, accessWait(s, limit, last, at, restart.Add(-time.Minute)), needsYou(s, "error", "working", last, restart))
	}
	none("after the restart")
}

// What a hold does not cover still counts, and only that: a stop still held when the reset came and still stopped
// past it with no message (a, b), one whose message at the reset failed again (c) or did not land (d), a stop on
// another error after a restart ended the held one, before the reset (e), and a login's wait whose time a new login
// set (f). A hold begins at its stop: a question that waited on the owner before a wakeup met a limit days out (g),
// and the stop whose message failed again before a later try's held stop (h), still count. An access wait on a
// limit that states no reset, with a time a probe gave (i), or on an organization block whose text names a reset
// time (j), holds nothing. The held pieces before them are not evidence.
func TestSessionsWaitPastAHoldStillCounts(t *testing.T) {
	st := testStore(t)
	reset := t0.Add(3 * time.Hour)
	limit, at := limitHit(reset), reset.Add(time.Minute)
	last := t0.Add(5 * 30 * time.Minute) // the stop the reset comes in
	var want []string
	names := map[string]string{} // a counted piece's session, for the message
	counted := func(e store.Event) store.Event {
		var m struct {
			Kind string `json:"from_ask_kind"`
		}
		_ = json.Unmarshal([]byte(e.Meta), &m)
		want = append(want, m.Kind+" ev:"+e.ID())
		names[m.Kind+" ev:"+e.ID()] = e.Session
		return e
	}
	for _, s := range []string{"a", "b", "c", "d"} {
		put(t, st, heldStops(s, limit, t0, 5, at)...)
		put(t, st, accessWait(s, limit, last, at, at.Add(-time.Minute)))
	}
	for _, s := range []string{"a", "b"} {
		put(t, st, counted(needsYou(s, "error", "working", last, at.Add(2*time.Hour))))
	}
	sent := at.Add(time.Minute)
	for s, result := range map[string]string{"c": "failed again", "d": "not delivered"} {
		a := ev(store.Supervise, s, "act", store.ActorAgent, "", "x", fmt.Sprintf(`{"rule":"access","try":1,"stop_at":%d}`, last.UnixMilli()), sent)
		put(t, st, a, ev(store.Supervise, s, "outcome", store.ActorDetector, "", "x", fmt.Sprintf(`{"of":%q,"rule":"access","result":%q}`, a.SourceKey, result),
			sent.Add(3*time.Minute)), counted(needsYou(s, "error", "working", last, sent.Add(time.Minute))))
	}
	restart := t0.Add(70 * time.Minute)
	put(t, st, heldStops("e", limit, t0, 2, at)...)
	put(t, st, accessWait("e", limit, t0.Add(time.Hour), at, restart.Add(-time.Minute)), needsYou("e", "error", "working", t0.Add(time.Hour), restart),
		counted(needsYou("e", "error", "working", restart.Add(10*time.Minute), restart.Add(70*time.Minute))))
	login := t0.Add(2 * time.Hour)
	put(t, st, accessWait("f", "OAuth token has expired · Please run /login", t0, login.Add(15*time.Minute), login.Add(5*time.Minute)),
		counted(needsYou("f", "error", "working", t0, login.Add(6*time.Minute))))
	far := t0.Add(4 * 24 * time.Hour)
	farLimit, farAt := limitHit(far), far.Add(time.Minute)
	wake := t0.Add(2 * time.Hour)
	put(t, st, counted(needsYou("g", "question", "needs_you", t0, wake)), accessWait("g", farLimit, wake, farAt, wake.Add(30*time.Minute)),
		needsYou("g", "error", "working", wake, wake.Add(31*time.Minute)))
	a := ev(store.Supervise, "h", "act", store.ActorAgent, "", "x", fmt.Sprintf(`{"rule":"access","try":1,"stop_at":%d}`, t0.UnixMilli()), sent)
	again := sent.Add(2 * time.Minute) // the turn the message opened meets a limit again
	put(t, st, accessWait("h", limit, t0, at, at.Add(-time.Minute)), a,
		ev(store.Supervise, "h", "outcome", store.ActorDetector, "", "x", fmt.Sprintf(`{"of":%q,"rule":"access","result":"failed again"}`, a.SourceKey),
			sent.Add(3*time.Minute)), counted(needsYou("h", "error", "working", t0, sent.Add(time.Minute))),
		accessWaitTry("h", farLimit, 2, again, farAt, again.Add(29*time.Minute)), needsYou("h", "error", "working", again, again.Add(30*time.Minute)))
	back := t0.Add(2 * time.Hour) // when a probe saw access work again
	org := "Your organization has disabled Claude subscription access for Claude Code · resets " + reset.UTC().Format("Jan 2, 3:04pm") + " (UTC)"
	for s, errText := range map[string]string{"i": "You've hit your usage limit", "j": org} {
		put(t, st, accessWait(s, errText, t0, back, back.Add(-time.Minute)), counted(needsYou(s, "error", "working", t0, back.Add(time.Minute))))
	}
	// every occurrence is a finding here, one alone too: the test is which pieces count, not how often
	fs, err := Sessions{Recur: Recur{Events: 1, Sessions: 1}}.Detect(context.Background(), st, week())
	if err != nil {
		t.Fatal(err)
	}
	var got, others []string
	for _, f := range fs {
		kind, ok := strings.CutPrefix(f.Signature, "sessions/v1:waited:")
		if !ok {
			others = append(others, f.Signature)
			continue
		}
		for _, e := range f.Evidence {
			got = append(got, kind+" "+e.Ref)
		}
	}
	if want := []string{"sessions/v1:outcome:access:failed-again", "sessions/v1:outcome:access:not-delivered"}; !slices.Equal(others, want) {
		t.Fatalf("found %v beside the waits, want the outcomes %v", others, want)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		var missing, extra []string
		for _, w := range want {
			if !slices.Contains(got, w) {
				missing = append(missing, names[w]+": "+w)
			}
		}
		for _, g := range got {
			if !slices.Contains(want, g) {
				extra = append(extra, g)
			}
		}
		t.Fatalf("evidence %d events, want %d: missing %v, extra %v", len(got), len(want), missing, extra)
	}
}

// stopped puts a session that stopped on asking the owner, and his nudge an hour on.
func stopped(t *testing.T, st *store.Store, harness, session string, at time.Time) {
	t.Helper()
	evs := []store.Event{ownerTurn(session, "build the release", at),
		agentSays(session, "The release is built. Do you want me to publish it now?", at.Add(time.Minute)),
		ownerTurn(session, "continue", at.Add(time.Hour))}
	for i := range evs {
		evs[i].Harness = harness
	}
	put(t, st, evs...)
}

// apiStop puts a session whose turn ended on an API error the transient rule resumes, and his nudge 40 minutes on:
// the rule would have acted first.
func apiStop(t *testing.T, st *store.Store, session string, at time.Time) {
	t.Helper()
	put(t, st, ownerTurn(session, "deploy it", at), agentSays(session, "Deploying.", at.Add(10*time.Second)),
		ev(store.Transcripts, session, "harness_text", store.ActorHarness, "", "API Error: 503 the provider is unable to process your request, a server-side issue",
			`{"is_error":true,"why":"api error"}`, at.Add(time.Minute)),
		ownerTurn(session, "continue", at.Add(40*time.Minute)))
}

// The owner nudging stopped sessions that no rule would continue is a finding, keyed by why none would: the replay
// of the rules over the store's history. A stop a rule would have acted on first is no such nudge; neither is one a
// program typed into two sessions at once, nor an answer. A Hermes conversation's platform comes from Hermes.
func TestTheNudgesNoRuleCoversAreFound(t *testing.T) {
	st := testStore(t)
	for si, s := range []string{"n1", "n2"} {
		stopped(t, st, "claude", s, t0.Add(time.Duration(si)*10*time.Minute))
		stopped(t, st, "claude", s, t0.Add(time.Duration(si)*10*time.Minute+3*time.Hour))
	}
	// a nudge a program typed into two sessions at once; an answer that is no nudge; stops the transient rule would
	// have resumed before his nudge, three in two sessions
	for _, s := range []string{"p1", "p2"} {
		put(t, st, ownerTurn(s, "build the release", t0), agentSays(s, "The release is built. Do you want me to publish it now?", t0.Add(time.Minute)),
			ownerTurn(s, "continue", t0.Add(2*time.Hour)))
	}
	put(t, st, ownerTurn("q", "build the release", t0), agentSays("q", "The release is built. Do you want me to publish it now?", t0.Add(time.Minute)),
		ownerTurn("q", "yes, publish it to the beta channel", t0.Add(time.Hour)))
	apiStop(t, st, "r1", t0)
	apiStop(t, st, "r1", t0.Add(3*time.Hour))
	apiStop(t, st, "r2", t0.Add(10*time.Minute))
	fs, err := Sessions{}.Detect(context.Background(), st, week())
	if err != nil {
		t.Fatal(err)
	}
	if got := signatures(fs); !slices.Equal(got, []string{"sessions/v1:nudged:its-last-words-ask-the-owner 4"}) {
		t.Fatalf("found %v", got)
	}
	// Hermes conversations in its terminal are supervised as any session; ones whose platform is unknown are not
	st2 := testStore(t)
	stopped(t, st2, "hermes", "h1", t0)
	stopped(t, st2, "hermes", "h1", t0.Add(3*time.Hour))
	stopped(t, st2, "hermes", "h2", t0.Add(10*time.Minute))
	platforms := func(context.Context) (map[string]string, error) {
		return map[string]string{"h1": "cli", "h2": "cli"}, nil
	}
	if fs, err := (Sessions{Platforms: platforms}).Detect(context.Background(), st2, week()); err != nil ||
		!slices.Equal(signatures(fs), []string{"sessions/v1:nudged:its-last-words-ask-the-owner 3"}) {
		t.Fatalf("Hermes in its terminal: %v %v", signatures(fs), err)
	}
}

// Each part of the sessions detector stands when another fails: supervision's record that cannot be read leaves
// the nudges found, and the error comes back beside them; a replay that cannot run says so too.
func TestEachSessionsPartStandsWhenAnotherFails(t *testing.T) {
	broken := func(context.Context) (map[string]string, error) { return nil, fmt.Errorf("no hermes") }
	if _, err := (Sessions{Platforms: broken}).Detect(context.Background(), testStore(t), week()); err == nil {
		t.Fatal("a replay that could not run came back as read")
	}
	path := filepath.Join(t.TempDir(), "m.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for si, s := range []string{"n1", "n2"} {
		stopped(t, st, "claude", s, t0.Add(time.Duration(si)*10*time.Minute))
		stopped(t, st, "claude", s, t0.Add(time.Duration(si)*10*time.Minute+3*time.Hour))
	}
	put(t, st, ev(store.Supervise, "a", "case", store.ActorDetector, "", "x", `{"rule":"transient","why":"four tries"}`, t0))
	// a row of supervision's that does not read
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE events SET heuristic = 'x' WHERE source = ?`, store.Supervise); err != nil {
		t.Fatal(err)
	}
	db.Close()
	fs, err := Sessions{}.Detect(context.Background(), st, week())
	if err == nil || !slices.Equal(signatures(fs), []string{"sessions/v1:nudged:its-last-words-ask-the-owner 4"}) {
		t.Fatalf("found %v, %v", signatures(fs), err)
	}
}

// Run files what the detectors find: a case opens for a new signature, a second run finds it again, a dry run files
// nothing, and a detector that fails is named while the others still file theirs.
func TestRunFilesFindingsIntoCases(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	deny := "<tool_use_error>fence-guard: a process match on 'x' takes its own shell too"
	put(t, st, toolError("s1", "Bash", deny, t0), toolError("s1", "Bash", deny, t0.Add(time.Hour)), toolError("s2", "Bash", deny, t0.Add(2*time.Hour)),
		caughtUp(t0.Add(3*time.Hour)))
	w := week()
	dry, _, err := Run(ctx, st, []Detector{Failures{}}, w, "test", true)
	if err != nil || len(dry) != 1 || len(dry[0].Filed) != 1 || dry[0].Filed[0].Observed != "" {
		t.Fatalf("dry %+v %v", dry, err)
	}
	if cs, _ := st.Cases(ctx, store.CaseFilter{All: true}); len(cs) != 0 {
		t.Fatalf("a dry run filed %d cases", len(cs))
	}
	out, _, err := Run(ctx, st, []Detector{failing{}, Failures{}}, w, "test", false)
	if err != nil {
		t.Fatal(err)
	}
	if out[0].Err == nil || out[1].Err != nil || len(out[1].Filed) != 1 || out[1].Filed[0].Observed != store.Opened {
		t.Fatalf("run %+v", out)
	}
	again, _, err := Run(ctx, st, []Detector{Failures{}}, w, "test", false)
	if err != nil || again[0].Filed[0].Observed != store.Unchanged || again[0].Filed[0].Case.ID != out[1].Filed[0].Case.ID {
		t.Fatalf("again %+v %v", again, err)
	}
	c := out[1].Filed[0].Case
	if c.Family != "failures" || c.Evidence != 3 || c.Title != "fence-guard keeps refusing calls: a process match on Q takes its own shell too" {
		t.Fatalf("case %+v", c)
	}
}

type failing struct{ family string }

func (f failing) Family() string { return firstOf(f.family, "outside") }
func (failing) Detect(context.Context, *store.Store, Window) ([]store.Finding, error) {
	return nil, fmt.Errorf("no source")
}

// partial finds two findings, one the case store refuses, and fails after them.
type partial struct{}

func (partial) Family() string { return "failures" }
func (partial) Detect(context.Context, *store.Store, Window) ([]store.Finding, error) {
	return []store.Finding{{Family: "failures", Signature: "bad\nsignature", Title: "x"},
		{Family: "failures", Signature: "failures/v1:good", Title: "good", Evidence: []store.Evidence{{Ref: "file:/t/g", At: t0}}}}, fmt.Errorf("the replay failed")
}

// What a detector found before it failed is filed, and a finding the store refuses does not keep the next one
// from being filed: each is named, the refusal on its finding and the detector's failure on its run.
func TestRunFilesWhatItCanAndNamesTheRest(t *testing.T) {
	st := testStore(t)
	out, _, err := Run(context.Background(), st, []Detector{partial{}}, week(), "test", false)
	if err != nil {
		t.Fatal(err)
	}
	o := out[0]
	if len(o.Filed) != 2 || o.Filed[0].Err == nil || !strings.Contains(o.Filed[0].Err.Error(), "bad case") || o.Filed[1].Observed != store.Opened ||
		o.Err == nil || o.Err.Error() != "the replay failed" || o.Refused() != 1 {
		t.Fatalf("run %+v", o)
	}
}

// The sweep closes the cases unseen past their retention only of the families whose detector read the window: a
// family whose detector failed, or did not run, was not looked at.
func TestTheSweepTakesOnlyTheFamiliesItLookedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	var ids []string
	for _, family := range []string{"failures", "owner-burden", "sessions"} {
		c, _, err := st.ObserveCase(ctx, store.Finding{Family: family, Signature: family + "/v1:old", Title: "an old one",
			Evidence: []store.Evidence{{Ref: "file:/t/" + family, At: time.Now().Add(-40 * 24 * time.Hour)}}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.ID)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-40 * 24 * time.Hour).UnixMilli()
	if _, err := db.Exec(`UPDATE cases SET opened = ?, seen = ?`, old, old); err != nil {
		t.Fatal(err)
	}
	db.Close()
	now := Window{Since: time.Now().Add(-DefaultWindow), Until: time.Now()}
	_, swept, err := Run(ctx, st, []Detector{failing{family: "failures"}, Sessions{}}, now, "test", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(swept) != 1 || swept[0].ID != ids[2] {
		t.Fatalf("swept %+v", swept)
	}
	if c, _ := st.CaseByID(ctx, ids[0]); c.Status == store.CaseClosed {
		t.Fatalf("a family whose detector failed was swept")
	}
	if _, swept, err := Run(ctx, st, []Detector{failing{family: "failures"}}, now, "test", false); err != nil || len(swept) != 0 {
		t.Fatalf("nothing looked at, swept %v %v", swept, err)
	}
	hour := Window{Since: time.Now().Add(-time.Hour), Until: time.Now()}
	if _, swept, err := Run(ctx, st, []Detector{OwnerBurden{}}, hour, "test", false); err != nil || len(swept) != 0 {
		t.Fatalf("an hour's look swept %v %v", swept, err)
	}
	if _, swept, err := Run(ctx, st, []Detector{OwnerBurden{}}, now, "test", false); err != nil || len(swept) != 1 || swept[0].ID != ids[1] {
		t.Fatalf("a week's look: %v %v", swept, err)
	}
}

// An /exit ends its session's stop: the owner's input that reopens it is no nudge a rule could have spared him.
func TestANudgeThatReopensAnExitedSessionIsNoFinding(t *testing.T) {
	st := testStore(t)
	for si, s := range []string{"e1", "e2", "e3"} {
		at := t0.Add(time.Duration(si) * 10 * time.Minute)
		put(t, st, ownerTurn(s, "build the release", at), agentSays(s, "The release is built. Do you want me to publish it now?", at.Add(time.Minute)),
			ev(store.Transcripts, s, "harness_text", store.ActorHarness, "", "<command-name>/exit</command-name> <command-message>exit</command-message> <command-args></command-args>",
				`{"input_kind":"slash","why":"local command"}`, at.Add(2*time.Minute)),
			ev(store.Transcripts, s, "harness_text", store.ActorHarness, "", "<local-command-stdout>Bye!</local-command-stdout>", `{"input_kind":"typed","why":"harness text"}`, at.Add(2*time.Minute)),
			ownerTurn(s, "continue", at.Add(2*time.Hour)))
	}
	// opened again with a local command first (claude -c, then /model), then the owner's "continue"
	for si, s := range []string{"m1", "m2", "m3"} {
		at := t0.Add(time.Duration(si)*10*time.Minute + 5*time.Minute)
		put(t, st, ownerTurn(s, "build the release", at), agentSays(s, "The release is built. Do you want me to publish it now?", at.Add(time.Minute)),
			ev(store.Transcripts, s, "harness_text", store.ActorHarness, "", "<command-name>/exit</command-name> <command-message>exit</command-message> <command-args></command-args>",
				`{"input_kind":"slash","why":"local command"}`, at.Add(2*time.Minute)),
			ev(store.Transcripts, s, "harness_text", store.ActorHarness, "", "<command-name>/model</command-name> <command-message>model</command-message> <command-args></command-args>",
				`{"input_kind":"slash","why":"local command"}`, at.Add(2*time.Hour)),
			ownerTurn(s, "continue", at.Add(2*time.Hour+time.Minute)))
	}
	fs, err := Sessions{}.Detect(context.Background(), st, week())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range signatures(fs) {
		if strings.Contains(s, "nudged") {
			t.Fatalf("a reopening after /exit read as a nudge: %v", signatures(fs))
		}
	}
}

// taskNotice is Claude Code's notification of a background task, built from parts: the file holds no tag.
func taskNotice(id, status, summary string) string {
	tag := func(name string) string { return "<" + name + ">" }
	closing := func(name string) string { return "</" + name + ">" }
	return tag("task-notification") + tag("task-id") + id + closing("task-id") + tag("status") + status + closing("status") +
		tag("summary") + summary + closing("summary") + closing("task-notification")
}

// reopenedMidTask puts a session whose process died while a call ran, and Claude Code's notices as the owner
// reopened it at the time given: what ran did not finish before the previous session ended. words are the agent's
// last before the end.
func reopenedMidTask(t *testing.T, st *store.Store, session, words string, at, reopen time.Time) {
	t.Helper()
	put(t, st, ownerTurn(session, "run the soak", at), agentSays(session, words, at.Add(10*time.Second)),
		call(session, "Bash", "tc1", `{"command":"go test ./soak"}`, at.Add(20*time.Second)),
		ev(store.Transcripts, session, "harness_text", store.ActorHarness, "", taskNotice("b1", "stopped", "Background shell command didn't finish "+"before the previous session ended"),
			`{"why":"origin task-notification"}`, reopen),
		ev(store.Transcripts, session, "harness_text", store.ActorHarness, "", taskNotice("__orphan_summary__", "stopped", "1 background task didn't finish "+"before the previous session ended"),
			`{"why":"origin task-notification"}`, reopen.Add(time.Second)))
}

// reopenedOnACutCall puts a session whose process died while a call ran, and Claude Code's records as it was
// reopened at the time given: the call's result that says the end interrupted it, and the synthetic reply that closes
// the turn. No input opens a turn there.
func reopenedOnACutCall(t *testing.T, st *store.Store, session, words string, at, reopen time.Time) {
	t.Helper()
	put(t, st, ownerTurn(session, "run the soak", at), agentSays(session, words, at.Add(10*time.Second)),
		call(session, "Bash", "tc1", `{"command":"go test ./soak"}`, at.Add(20*time.Second)),
		ev(store.Transcripts, session, "tool_result", store.ActorTool, "Bash", "[Tool call interrupted: the session ended before this call's result was recorded]",
			`{"tool_id":"tc1","is_error":true}`, reopen),
		ev(store.Transcripts, session, "harness_text", store.ActorHarness, "", "No response requested.", `{"why":"synthetic message"}`, reopen.Add(time.Second)))
}

// soakAsks are last words that ask the owner, which keep the reopened rule off.
const soakAsks = "The soak runs in the background. Do you want me to publish the release when it passes?"

// nudgedAt are the times of the owner's turns the sessions detector keeps as nudges, every occurrence a finding.
func nudgedAt(t *testing.T, st *store.Store) map[int64]bool {
	t.Helper()
	fs, err := Sessions{Recur: Recur{Events: 1, Sessions: 1}}.Detect(context.Background(), st, week())
	if err != nil {
		t.Fatal(err)
	}
	at := map[int64]bool{}
	for _, f := range fs {
		if strings.Contains(f.Signature, ":nudged:") {
			for _, e := range f.Evidence {
				at[e.At.UnixMilli()] = true
			}
		}
	}
	return at
}

// A session reopened after it ended mid-task (a crash, a restart, a usage limit) has a stop nothing has happened
// since: the owner types to resume the work, before any rule's time, and that input is no nudge a rule could have
// spared him, whoever reopened it. So too on a reopening by a call the end interrupted, which opens no turn, and when
// the agent's last words before the end asked him, which keep the reopened rule off, up to the owner window's end
// after the reopening's last notice.
func TestTheInputThatResumesAReopenedSessionIsNoNudge(t *testing.T) {
	reopen := t0.Add(40 * time.Minute)
	for _, row := range []struct {
		name, words string
		after       time.Duration
		cut         bool // reopened on a call the end interrupted, not on the notices
	}{
		{"10 seconds on", "Starting the soak.", 10 * time.Second, false},
		{"10 seconds on, its words asked him", soakAsks, 10 * time.Second, false},
		{"14 minutes on, its words asked him", soakAsks, 14 * time.Minute, false},
		{"5 seconds on, reopened on an interrupted call", "Starting the soak.", 5 * time.Second, true},
		// the reopening's last notice is a second after reopen
		{"at the owner window's end, its words asked him", soakAsks, time.Second + supervise.DefaultParams.OwnerWindow, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			st := testStore(t)
			if row.cut {
				reopenedOnACutCall(t, st, "o", row.words, t0, reopen)
			} else {
				reopenedMidTask(t, st, "o", row.words, t0, reopen)
			}
			put(t, st, ownerTurn("o", "continue", reopen.Add(row.after)))
			if at := nudgedAt(t, st); len(at) > 0 {
				t.Fatalf("the input that resumes a reopened session read as a nudge: %v", at)
			}
		})
	}
}

// His input at a reopening is his restart step only while nothing has happened since and his window has not passed.
// A nudge still counts after the session worked again: after a prompt of his or supervision's message, the agent
// working and stopping on asking him; after another input opened a turn (a loop's tick, another session's message,
// a task's notification after an API error); after an API error, which shows the session ran a turn again, with no
// other input since; and past the owner window after a reopened stop whose last words asked him, from a second past
// it.
func TestANudgeAfterAReopeningStillCounts(t *testing.T) {
	reopen := t0.Add(40 * time.Minute)
	tick := func(at time.Time) store.Event {
		return ev(store.Transcripts, "w", "harness_text", store.ActorHarness, "", "# Autonomous loop tick", `{"why":"meta line"}`, at)
	}
	apiErr := func(at time.Time) store.Event {
		return ev(store.Transcripts, "w", "harness_text", store.ActorHarness, "", "API Error: 503 the provider is unable to process your request, a server-side issue",
			`{"is_error":true,"why":"api error"}`, at)
	}
	peerTag := func(name string) string { return "<" + name + " from=\"neutral\">" } // built from parts: the file holds no tag
	worked := func(resume store.Event) []store.Event {
		return []store.Event{resume, call("w", "Bash", "tc2", `{"command":"go test ./soak"}`, resume.TS.Add(10*time.Second)),
			ev(store.Transcripts, "w", "tool_result", store.ActorTool, "Bash", "ok", `{"tool_id":"tc2"}`, resume.TS.Add(time.Minute)),
			agentSays("w", "The soak passed. Do you want me to publish the release now?", resume.TS.Add(70*time.Second))}
	}
	for _, row := range []struct {
		name, words string
		since       []store.Event // what came after the reopening
		nudge       time.Time
	}{
		{"after his input, the agent worked", "Starting the soak.", worked(ownerTurn("w", "continue", reopen.Add(10*time.Second))), reopen.Add(8*time.Minute + 10*time.Second)},
		{"after supervision's message, the agent worked", "Starting the soak.",
			worked(ev(store.Transcripts, "w", "harness_text", store.ActorHarness, "", supervise.Marker+" This session was reopened after it ended mid-task. Continue where you left off.",
				`{"input_kind":"typed","why":"momentum supervise"}`, reopen.Add(2*time.Minute))), reopen.Add(10 * time.Minute)},
		{"after a loop tick and an API error", "Starting the soak.", []store.Event{tick(reopen.Add(time.Minute)), apiErr(reopen.Add(90 * time.Second))}, reopen.Add(2 * time.Minute)},
		{"after a loop tick, an API error and a task's notification", "Starting the soak.", []store.Event{tick(reopen.Add(20 * time.Second)), apiErr(reopen.Add(30 * time.Second)),
			ev(store.Transcripts, "w", "harness_text", store.ActorHarness, "", taskNotice("b2", "completed", "Background command finished"), `{"why":"origin task-notification"}`,
				reopen.Add(40*time.Second))}, reopen.Add(time.Minute)},
		{"after a loop tick", "Starting the soak.", []store.Event{tick(reopen.Add(20 * time.Second))}, reopen.Add(time.Minute)},
		{"after an API error", "Starting the soak.", []store.Event{apiErr(reopen.Add(30 * time.Second))}, reopen.Add(time.Minute)},
		{"after another session's message", "Starting the soak.", []store.Event{ev(store.Transcripts, "w", "agent_text", store.ActorAgent, "",
			peerTag("cross-session-message")+"the review is posted", `{"why":"harness line"}`, reopen.Add(20*time.Second))}, reopen.Add(time.Minute)},
		{"16 minutes on, its words asked him", soakAsks, nil, reopen.Add(16 * time.Minute)},
		// the reopening's last notice is a second after reopen
		{"a second past the owner window, its words asked him", soakAsks, nil, reopen.Add(2*time.Second + supervise.DefaultParams.OwnerWindow)},
		{"3 hours on, its words asked him", soakAsks, nil, reopen.Add(3 * time.Hour)},
	} {
		t.Run(row.name, func(t *testing.T) {
			st := testStore(t)
			reopenedMidTask(t, st, "w", row.words, t0, reopen)
			put(t, st, append(row.since, ownerTurn("w", "continue", row.nudge))...)
			if at := nudgedAt(t, st); !at[row.nudge.UnixMilli()] {
				t.Fatalf("the nudge at %v did not count: nudges at %v", row.nudge, at)
			}
		})
	}
}

// transcript writes a session's records to a file, each line's place the Ref of the event it is given to.
type transcript struct {
	t    *testing.T
	path string
	off  int64
}

func newTranscript(t *testing.T, session string) *transcript {
	return &transcript{t: t, path: filepath.Join(t.TempDir(), session+".jsonl")}
}

// line writes a record dated at and returns the event with that record's place as its Ref.
func (x *transcript) line(e store.Event, v map[string]any) store.Event {
	x.t.Helper()
	v["timestamp"] = e.TS.Format(time.RFC3339Nano)
	b, err := json.Marshal(v)
	if err != nil {
		x.t.Fatal(err)
	}
	f, err := os.OpenFile(x.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		x.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		x.t.Fatal(err)
	}
	e.Ref = fmt.Sprintf("%s@%d#0", x.path, x.off)
	x.off += int64(len(b) + 1)
	return e
}

// A nudge the owner queued while a turn ran is no nudge to a stopped session: the harness showed the turn running.
// So it goes for one queued while the model owed its reply to a tool's result, for one the turn's end delivered at
// once, as a turn that ended on an API error sends a message queued behind its retries, for one Claude Code
// delivered into the turn as a queued command's attachment, and for a message steered into a running Codex turn,
// which Codex alone marks queued. Claude Code also passes an input it takes while idle through its queue: queued
// minutes after the turn ended, at a stop whose last words asked him, it is his nudge, and so are the same words
// typed while the model owed its reply, one queued into a turn whose request waited past StallFloor, and one he
// queued and sent with an Escape, in either order, read with the Escape first at the stop the Escape ended.
func TestAQueuedNudgeIsNone(t *testing.T) {
	queued := func(session, text string, at time.Time) store.Event {
		return ev(store.Transcripts, session, "owner_text", store.ActorOwner, "", text, `{"input_kind":"queued"}`, at)
	}
	escape := func(at time.Time) store.Event {
		return ev(store.Transcripts, "q", "harness_text", store.ActorHarness, "", "[Request interrupted by user]", "", at)
	}
	nudge := t0.Add(5 * time.Minute)
	for _, row := range []struct {
		name   string
		evs    func(t *testing.T) []store.Event
		counts bool
	}{
		{"queued while the model owed its reply", func(*testing.T) []store.Event {
			return []store.Event{ownerTurn("q", "run the soak", t0), call("q", "Bash", "tc1", `{"command":"go test ./soak"}`, t0.Add(10*time.Second)),
				ev(store.Transcripts, "q", "tool_result", store.ActorTool, "Bash", "ok", `{"tool_id":"tc1"}`, t0.Add(time.Minute)), queued("q", ".", nudge)}
		}, false},
		{"queued behind a turn that ended on an API error", func(*testing.T) []store.Event {
			return []store.Event{ownerTurn("q", "deploy it", t0), agentSays("q", "Deploying.", t0.Add(10*time.Second)),
				ev(store.Transcripts, "q", "harness_text", store.ActorHarness, "", "API Error: 503 the provider is unable to process your request, a server-side issue",
					`{"is_error":true,"why":"api error"}`, nudge.Add(-100*time.Millisecond)), queued("q", ".", nudge)}
		}, false},
		{"delivered into the turn as a queued command", func(t *testing.T) []store.Event {
			x := newTranscript(t, "q")
			return []store.Event{x.line(ownerTurn("q", "run the soak", t0), map[string]any{"type": "user", "message": map[string]any{"content": "run the soak"}}),
				x.line(agentSays("q", "The soak runs.", t0.Add(10*time.Second)), map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "The soak runs."}}}}),
				x.line(queued("q", ".", nudge), map[string]any{"type": "attachment", "attachment": map[string]any{"type": "queued_command", "prompt": "."}})}
		}, false},
		{"steered into a running Codex turn", func(*testing.T) []store.Event {
			evs := []store.Event{ownerTurn("q", "fix the flaky test", t0), agentSays("q", "Looking at the test logs first.", t0.Add(10*time.Second)), queued("q", "continue", nudge)}
			for i := range evs {
				evs[i].Harness = "codex"
			}
			return evs
		}, false},
		{"queued at a stopped session", func(*testing.T) []store.Event {
			return []store.Event{ownerTurn("q", "build the release", t0), agentSays("q", "The release is built. Do you want me to publish it now?", t0.Add(time.Minute)),
				queued("q", ".", t0.Add(time.Hour))}
		}, true},
		{"typed while the model owed its reply", func(*testing.T) []store.Event {
			return []store.Event{ownerTurn("q", "run the soak", t0), call("q", "Bash", "tc1", `{"command":"go test ./soak"}`, t0.Add(10*time.Second)),
				ev(store.Transcripts, "q", "tool_result", store.ActorTool, "Bash", "ok", `{"tool_id":"tc1"}`, t0.Add(time.Minute)),
				ev(store.Transcripts, "q", "owner_text", store.ActorOwner, "", ".", `{"input_kind":"typed"}`, nudge)}
		}, true},
		{"queued into a stalled request", func(t *testing.T) []store.Event {
			x := newTranscript(t, "q")
			first := x.line(ownerTurn("q", "check the lab", t0), map[string]any{"type": "user", "message": map[string]any{"content": "check the lab"}})
			x.line(store.Event{TS: t0.Add(time.Second)}, map[string]any{"type": "api-request"})
			return []store.Event{first, x.line(queued("q", ".", nudge), map[string]any{"type": "user", "promptSource": "queued", "message": map[string]any{"content": "."}})}
		}, true},
		{"queued, then an Escape", func(*testing.T) []store.Event {
			return []store.Event{ownerTurn("q", "check the lab", t0), queued("q", ".", nudge), escape(nudge.Add(50 * time.Millisecond))}
		}, true},
		{"an Escape, then queued", func(*testing.T) []store.Event {
			return []store.Event{ownerTurn("q", "check the lab", t0), escape(nudge.Add(-50 * time.Millisecond)), queued("q", ".", nudge)}
		}, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			st := testStore(t)
			evs := row.evs(t)
			put(t, st, evs...)
			var at time.Time // the nudge's
			for _, e := range evs {
				if e.Kind == "owner_text" && supervise.Nudge(e.Summary) {
					at = e.TS
				}
			}
			if got := nudgedAt(t, st)[at.UnixMilli()]; got != row.counts {
				t.Fatalf("the nudge counted %v, want %v (nudges at %v)", got, row.counts, nudgedAt(t, st))
			}
		})
	}
}

// Claude Code's WebFetch names only the address a site refused: refusals from different hosts share no key, the
// same host twice does, and a refusal whose call names no host is keyed by nothing, not by its masked words. The
// addresses and hosts are synthetic: built from numbers, and hosts with no domain.
func TestAWebFetchRefusalIsKeyedByItsHost(t *testing.T) {
	addr := func(a, b, c, d, port int) string { return fmt.Sprintf("%d.%d.%d.%d:%d", a, b, c, d, port) }
	refused := func(a, b, c, d, port int) string { return "connect ECONNREFUSED " + addr(a, b, c, d, port) }
	call := func(host, path string) string { return `{"url":"https://` + host + `/` + path + `","prompt":"p"}` }
	for _, c := range []struct{ tool, text, call, want string }{
		{"WebFetch", refused(10, 1, 2, 3, 443), call("sitea", "x"), "host:webfetch:sitea"},
		{"WebFetch", "connect ECONNREFUSED [2001:db8::1]:443", call("[2001:db8::1]:8443", "x"), "host:webfetch:2001:db8::1"},
		{"WebFetch", "<tool_use_error>" + refused(10, 1, 2, 3, 443) + "</tool_use_error>", call("sitea", "x"), "host:webfetch:sitea"},
		{"WebFetch", "<tool_use_error>read ECONNRESET</tool_use_error>", call("siteb", "x"), "host:webfetch:siteb"},
		{"WebFetch", refused(10, 1, 2, 3, 443), call("SiteA", "other"), "host:webfetch:sitea"},
		{"WebFetch", refused(10, 4, 5, 6, 443), call("siteb", ""), "host:webfetch:siteb"},
		{"WebFetch", "connect ETIMEDOUT " + addr(10, 7, 8, 9, 443), call("sitec", "y"), "host:webfetch:sitec"},
		{"WebFetch", refused(127, 0, 0, 1, 443), call("sited", ""), "host:webfetch:sited"},
		{"WebFetch", refused(10, 1, 2, 3, 443), "", ""},
		{"WebFetch", refused(10, 1, 2, 3, 443), `{"url":"https://site`, ""},
		// another tool's refusal is a local service's that went down: its words
		{"mcp__web-tools__fetch", refused(127, 0, 0, 1, 8080), "", "mcp:web-tools:connect econnrefused N:N"},
	} {
		k, ok := FailureOf("claude", c.tool, c.text, c.call)
		got := k.String()
		if !ok {
			got = ""
		}
		if got != c.want {
			t.Errorf("%s %q %q:\n got %q\nwant %q", c.tool, c.text, c.call, got, c.want)
		}
	}
	// the mistakes log keeps no call for a tool error: two sites' refusals there share no key, as none gets one
	for _, s := range []string{"WebFetch: " + refused(10, 1, 2, 3, 443), "WebFetch: " + refused(10, 4, 5, 6, 443), "WebFetch: " + refused(127, 0, 0, 1, 443)} {
		if k, ok := MistakeKey("tool-error", "WebFetch", s); ok {
			t.Errorf("mistakes row %q with no URL keyed %q", s, k.String())
		}
	}
	// its other errors of no response: by the call's host, else their words as before
	for _, c := range []struct{ text, call, want string }{
		{"read ECONNRESET", call("sitee", "a"), "host:webfetch:sitee"},
		{"timeout of 60000ms exceeded", call("sitef", ""), "host:webfetch:sitef"},
		{"Socket is closed", call("siteg", ""), "host:webfetch:siteg"},
		{"getaddrinfo ENOTFOUND siteh", call("siteh", ""), "host:webfetch:siteh"},
		{"read ECONNRESET", "", "tool:webfetch:read econnreset"},
		{"timeout of 60000ms exceeded", "", "tool:webfetch:timeout of Nms exceeded"},
	} {
		k, ok := FailureOf("claude", "WebFetch", c.text, c.call)
		got := k.String()
		if !ok {
			got = ""
		}
		if got != c.want {
			t.Errorf("WebFetch %q %q:\n got %q\nwant %q", c.text, c.call, got, c.want)
		}
	}
}
