package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/agent-sh/momentum/internal/paths"
	"github.com/agent-sh/momentum/internal/store"
)

// Claude Code and Codex write their interactive prompt history independently of
// transcripts. Match the entire original prompt, so a pasted handoff, a question,
// a generated launcher prompt or a clipped transcript cannot authorize a closure.
func noteHistoryCommand(e store.Event) (bool, error) {
	if e.Session == "" || (e.Harness != "claude" && e.Harness != "codex") {
		return false, nil
	}
	f, err := os.Open(filepath.Join(paths.Home(), "."+e.Harness, "history.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	rd := bufio.NewReader(f)
	for {
		line, err := rd.ReadBytes('\n')
		if bytes.Contains(line, []byte(e.Session)) {
			var h struct {
				Session       string                     `json:"session_id"`
				ClaudeSession string                     `json:"sessionId"`
				Text          string                     `json:"text"`
				Display       string                     `json:"display"`
				Time          int64                      `json:"ts"`
				Timestamp     int64                      `json:"timestamp"`
				Pastes        map[string]json.RawMessage `json:"pastedContents"`
			}
			if json.Unmarshal(line, &h) == nil && len(h.Pastes) == 0 {
				if e.Harness == "codex" && h.Session == e.Session && h.Text == e.Summary && h.Time == e.TS.Unix() {
					return true, nil
				}
				if e.Harness == "claude" && h.ClaudeSession == e.Session && h.Display == e.Summary && time.UnixMilli(h.Timestamp).Unix() == e.TS.Unix() {
					return true, nil
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			return false, err
		}
	}
}
