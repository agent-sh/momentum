package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	tacit "github.com/agent-sh/tacit/client/pkg/evidence"

	"github.com/agent-sh/momentum/internal/store"
)

// Bind a complete interactive history entry to the raw turn at the persisted event's
// offset. Neither a normalized store summary nor an arbitrary maximum logging delay
// identifies a submission. Repeated indistinguishable commands in a session stay unresolved.
func noteDecision(e store.Event, command string, raised time.Time) (*store.NoteDecision, error) {
	if e.Source != store.Transcripts || e.Actor != store.ActorOwner || e.Kind != "owner_text" || e.Session == "" ||
		e.Agent != "" || e.Experiment != "" || e.Heuristic || (e.Harness != "claude" && e.Harness != "codex") {
		return nil, nil
	}
	var meta struct {
		Input string `json:"input_kind"`
	}
	if json.Unmarshal([]byte(e.Meta), &meta) != nil || meta.Input != "typed" && meta.Input != "queued" {
		return nil, nil
	}
	path, off, ok := placeOf(e.Ref)
	if !ok || off < 0 {
		return nil, nil
	}
	rootName := "projects"
	if e.Harness == "codex" {
		rootName = "sessions"
	}
	var history, profile string
	for dir := filepath.Dir(path); filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		if filepath.Base(dir) == rootName || e.Harness == "codex" && filepath.Base(dir) == "archived_sessions" {
			profile = filepath.Dir(dir)
			history = filepath.Join(profile, "history.jsonl")
			break
		}
	}
	configDir := "CLAUDE_CONFIG_DIR"
	if e.Harness == "codex" {
		configDir = "CODEX_HOME"
	}
	if configured := os.Getenv(configDir); configured != "" && within(path, configured) {
		history = filepath.Join(configured, "history.jsonl")
	} else if profile != "" && filepath.Base(profile) != "."+e.Harness {
		// An intermediate project or date folder may itself be named "projects"/"sessions".
		for dir := filepath.Dir(profile); filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
			if filepath.Base(dir) == "."+e.Harness {
				history = filepath.Join(dir, "history.jsonl")
				break
			}
		}
	}
	if history == "" {
		return nil, nil
	}
	submitted, err := noteSubmission(history, e, command, raised)
	if err != nil || submitted.IsZero() || submitted.After(e.TS) {
		return nil, err
	}
	ok, err = noteTranscriptCommand(path, off, e, command, submitted)
	if err != nil || !ok {
		return nil, err
	}
	return &store.NoteDecision{Event: e, Command: command, Submitted: submitted}, nil
}

func noteSubmission(path string, e store.Event, command string, raised time.Time) (time.Time, error) {
	var found time.Time
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return found, nil
	}
	if err != nil {
		return found, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return found, err
	}
	rd := bufio.NewReader(f)
	for {
		line, err := rd.ReadBytes('\n')
		var h struct {
			Session       string                     `json:"session_id"`
			ClaudeSession string                     `json:"sessionId"`
			Text          string                     `json:"text"`
			Display       string                     `json:"display"`
			Time          int64                      `json:"ts"`
			Timestamp     int64                      `json:"timestamp"`
			Pastes        map[string]json.RawMessage `json:"pastedContents"`
		}
		var at time.Time
		if json.Unmarshal(line, &h) == nil {
			if e.Harness == "codex" && h.Session == e.Session && h.Text == command && h.Time > 0 {
				at = time.Unix(h.Time, 0)
			} else if e.Harness == "claude" && h.ClaudeSession == e.Session && h.Display == command && h.Timestamp > 0 && len(h.Pastes) == 0 {
				at = time.UnixMilli(h.Timestamp)
			}
		}
		// Older occurrences and later submissions cannot be the command behind
		// this event. A coarse timestamp straddling the issue still fails closed.
		if !at.IsZero() && at.After(raised) && !at.After(e.TS) {
			if !found.IsZero() {
				return time.Time{}, nil
			}
			found = at
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return found, nil
			}
			return time.Time{}, err
		}
	}
}

func noteTranscriptCommand(path string, off int64, e store.Event, command string, submitted time.Time) (bool, error) {
	f, packed, err := openRecord(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return false, err
	}
	var br *bufio.Reader
	if packed != "" {
		var stream copyReader
		defer stream.close()
		br, err = stream.at(f, info, 0)
		if err != nil {
			return false, err
		}
	} else {
		defer f.Close()
		br = bufio.NewReader(f)
	}
	found, codexSession := false, false
	for pos := int64(0); ; {
		raw, err := br.ReadBytes('\n')
		var row map[string]any
		if json.Unmarshal(raw, &row) == nil {
			if e.Harness == "codex" && row["type"] == "session_meta" {
				meta, _ := row["payload"].(map[string]any)
				codexSession = (meta["id"] == e.Session || meta["session_id"] == e.Session) &&
					tacit.SessionWho(path, raw, tacit.Codex).Who == tacit.Owner
			} else if noteRawCommand(row, raw, e, command, codexSession) {
				ts, _ := row["timestamp"].(string)
				at, parseErr := time.Parse(time.RFC3339Nano, ts)
				if parseErr == nil && !at.Truncate(time.Millisecond).Before(submitted) {
					if found || pos != off || at.UnixMilli() != e.TS.UnixMilli() {
						return false, nil
					}
					found = true
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return found, nil
			}
			return false, err
		}
		pos += int64(len(raw))
	}
}

func noteRawCommand(row map[string]any, raw []byte, e store.Event, command string, codexSession bool) bool {
	var content any
	partType := "text"
	if e.Harness == "claude" {
		if row["sessionId"] != e.Session {
			return false
		}
		if texts, typed, _, queued := tacit.ClaudeQueuedLine(raw); queued {
			if !typed || len(texts) != 1 || texts[0] != command {
				return false
			}
			attachment, _ := row["attachment"].(map[string]any)
			content = attachment["prompt"]
		} else {
			typed, _ := tacit.ClaudeTyped(tacit.ClaudeMarksOf(row))
			message, _ := row["message"].(map[string]any)
			if !typed || message["role"] != "user" {
				return false
			}
			content = message["content"]
		}
	} else {
		payload, _ := row["payload"].(map[string]any)
		if !codexSession || row["type"] != "response_item" || payload["type"] != "message" || payload["role"] != "user" {
			return false
		}
		content, partType = payload["content"], "input_text"
	}
	if text, ok := content.(string); ok {
		return e.Harness == "claude" && text == command
	}
	parts, _ := content.([]any)
	if len(parts) != 1 {
		return false
	}
	part, _ := parts[0].(map[string]any)
	text, _ := part["text"].(string)
	return part["type"] == partType && text == command
}
