package source

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/agent-sh/tacit/client/pkg/evidence"
)

// The 2.5.2 print client sends one text part with a bare user origin. A user steer or
// a client-supplied attachment, skill, or display record identifies the client on the wire.
func kimiClientInput(row map[string]any) bool {
	if str(row, "type") == "turn.steer" {
		return true
	}
	origin := object(row["origin"])
	for _, key := range []string{"clientMetadata", "attachments", "skillActivations"} {
		if values, _ := origin[key].([]any); len(values) != 0 {
			return true
		}
	}
	return false
}

// A session holds one latest client display. It can attest to one numbered prompt, not to
// all the rows a catch-up read sees. Read the wire including its already-ingested prefix:
// an identical earlier display or a clipped collision makes the two senders indistinguishable.
func kimiClientDisplayOffset(wire, display string, importedAt int64, observedCopiedDisplay bool) int64 {
	f, err := evidence.Open(wire)
	if err != nil {
		return -1
	}
	defer f.Close()
	rd := bufio.NewReaderSize(f, 64<<10)
	matched := int64(-1)
	// For a longer display the importer itself cannot have supplied it.
	couldBeCopied := !observedCopiedDisplay && kimiUTF16Prefix(display, 200) == display
	sawCopiedPrompt := false
	for offset := int64(0); ; {
		line, err := rd.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return -1
		}
		if bytes.Contains(line, []byte(`"turn.prompt"`)) || bytes.Contains(line, []byte(`"turn.steer"`)) {
			var row map[string]any
			if json.Unmarshal(line, &row) == nil && str(object(row["origin"]), "kind") == "user" {
				kind := str(row, "type")
				_, numbered := row["turnId"]
				if kind == "turn.prompt" && !numbered {
					sawCopiedPrompt = true
					// The importer clips its source display to 200 UTF-16 units. Its wire
					// may wrap that text in a rendered history, or omit it under its token budget.
					text := nativeText(row["input"])
					if couldBeCopied && (strings.Contains(text, display) || strings.Contains(text, "[Earlier source text omitted:") ||
						strings.Contains(text, "are below and earlier turns are only in the full history.")) {
						return -1
					}
				} else if (kind == "turn.prompt" || kind == "turn.steer") && number(row, "time") >= importedAt &&
					kimiWireDisplay(row) == display {
					if matched >= 0 {
						return -1
					}
					matched = offset
				}
			}
		}
		if err == io.EOF {
			if couldBeCopied && !sawCopiedPrompt {
				return -1
			}
			return matched
		}
		offset += int64(len(line))
	}
}

// Match the ordinary display a client writes before it submits text. A marked skill or
// hook body is added later. Kimi folds whitespace and clips at 4000 JavaScript string
// units. A sanitized or client-transformed display that cannot be matched stays unknown.
func kimiWireDisplay(row map[string]any) string {
	var text []string
	origin := object(row["origin"])
	if meta, _ := origin["clientMetadata"].([]any); len(meta) != 0 {
		for _, entry := range meta {
			t, ok := object(entry)["display_text"].(string)
			if !ok {
				text = nil
				break
			}
			text = append(text, t)
		}
	}
	if text == nil {
		parts, _ := row["input"].([]any)
		for _, entry := range parts {
			p := object(entry)
			if _, generated := object(p["meta"])["source"]; generated {
				continue
			}
			switch str(p, "type") {
			case "text":
				text = append(text, str(p, "text"))
			case "image_url":
				text = append(text, "[image]")
			case "audio_url":
				text = append(text, "[audio]")
			case "video_url":
				text = append(text, "[video]")
			}
		}
	}
	words := strings.FieldsFunc(strings.Join(text, "\n"), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r == '\uFEFF'
	})
	return kimiUTF16Prefix(strings.Join(words, " "), 4000)
}

func kimiUTF16Prefix(text string, limit int) string {
	units := 0
	for i, r := range text {
		if units == limit {
			return text[:i]
		}
		units += utf16.RuneLen(r)
		if units > limit {
			// JSON decoding represents a lone surrogate at the cut as a replacement rune.
			return text[:i] + "\uFFFD"
		}
	}
	return text
}
