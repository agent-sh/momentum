package source

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"regexp"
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
// all the rows a catch-up read sees. A row read while the copied display was still
// current cannot have supplied a later change. Past that observation, even rows
// already ingested can share the new display. With no observation, check every row.
func kimiClientDisplayOffset(wire, display string, importedAt, observedThrough int64) int64 {
	f, err := evidence.Open(wire)
	if err != nil {
		return -1
	}
	defer f.Close()
	rd := bufio.NewReaderSize(f, 64<<10)
	matched := int64(-1)
	// For a longer display the importer itself cannot have supplied it.
	couldBeCopied := observedThrough < 0 && kimiUTF16Prefix(display, 200) == display
	// A cut surrogate in the imported string has already decoded as U+FFFD.
	// The original wire text still contains the full character instead.
	if couldBeCopied && strings.ContainsRune(display, '\uFFFD') {
		return -1
	}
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
					if couldBeCopied && (strings.Contains(text, display) || strings.Contains(importedImageLines.ReplaceAllString(text, ""), display) ||
						strings.Contains(text, "[Earlier source text omitted:") ||
						strings.Contains(text, "are below and earlier turns are only in the full history.")) {
						return -1
					}
				} else if (kind == "turn.prompt" || kind == "turn.steer") && offset > observedThrough && number(row, "time") >= importedAt {
					text, known := kimiWireDisplay(row)
					if !known || text == display && matched >= 0 {
						return -1
					}
					if text == display {
						matched = offset
					}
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

// Kimi Code 2.5.2 promptMetadataText.ts, mediaRef.ts and image-compress.ts determine
// the displayed text. Redaction happens before whitespace folding and UTF-16 clipping.
// An unrecoverable row is a possible match, so it prevents crediting another row.
const kimiJSWhitespace = `[\t-\r \x{00a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]`
const kimiJSNonspace = `[^\t-\r \x{00a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]`

// The upstream /i expressions lack the /u flag. Only ASCII upper/lowercase
// pairs match these key names (Go's (?i) would also accept e.g. the Kelvin sign).
var kimiPrivateDisplay = regexp.MustCompile(`(?s)-----[bB][eE][gG][iI][nN] [^-]*[pP][rR][iI][vV][aA][tT][eE] [kK][eE][yY]-----.*?-----[eE][nN][dD] [^-]*[pP][rR][iI][vV][aA][tT][eE] [kK][eE][yY]-----`)
var kimiBearerDisplay = regexp.MustCompile(`\b([aA][uU][tT][hH][oO][rR][iI][zZ][aA][tT][iI][oO][nN])` + kimiJSWhitespace + `*:` + kimiJSWhitespace + `*[bB][eE][aA][rR][eE][rR]` + kimiJSWhitespace + `+` + kimiJSNonspace + `+`)
var kimiSecretDisplay = regexp.MustCompile(`\b([aA][pP][iI][_-]?[kK][eE][yY]|[tT][oO][kK][eE][nN]|[sS][eE][cC][rR][eE][tT]|[pP][aA][sS][sS][wW][oO][rR][dD]|[pP][aA][sS][sS][wW][dD]|[pP][wW][dD])\b` + kimiJSWhitespace + `*[:=]` + kimiJSWhitespace + `*(?:"[^"]*"|'[^']*'|` + kimiJSNonspace + `+)`)
var kimiAPIKeyDisplay = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{12,}\b`)
var kimiTokenDisplay = regexp.MustCompile(`\b[A-Za-z0-9][A-Za-z0-9+/=_-]{39,}\b`)
var kimiMediaDisplay = regexp.MustCompile(`^<(image|video|audio|file)\b[^>]*?\bpath="[^"]*"[^>]*>(?:</(image|video|audio|file)>)?$`)
var kimiCaptionDisplay = regexp.MustCompile(`(?s)` + regexp.QuoteMeta(kimiNoteOpen) + `.*?</system>`)
var importedImageLines = regexp.MustCompile(`(?m)^(?:\[Imported image reference: [^\r\n\x{2028}\x{2029}]*\]|<image name=[^\r\n\x{2028}\x{2029}]*>|</image>)$`)

func kimiWireDisplay(row map[string]any) (string, bool) {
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
		parts, ok := row["input"].([]any)
		if !ok {
			plain, ok := row["input"].(string)
			if !ok {
				return "", false
			}
			parts = []any{map[string]any{"type": "text", "text": plain}}
		}
		for _, entry := range parts {
			p := object(entry)
			if generated, marked := object(p["meta"])["source"]; marked {
				if generated == kimiSkillSource || generated == kimiHookSource {
					continue
				}
				return "", false
			}
			switch str(p, "type") {
			case "text":
				t, ok := p["text"].(string)
				if !ok {
					return "", false
				}
				media := kimiMediaDisplay.FindStringSubmatch(strings.TrimFunc(t, func(r rune) bool {
					return unicode.IsSpace(r) && r != '\u0085' || r == '\uFEFF'
				}))
				if media != nil && (media[2] == "" || media[1] == media[2]) {
					continue
				}
				text = append(text, kimiCaptionDisplay.ReplaceAllString(t, ""))
			case "image_url":
				text = append(text, "[image]")
			case "audio_url":
				text = append(text, "[audio]")
			case "video_url":
				text = append(text, "[video]")
			case "think":
				continue
			default:
				return "", false
			}
		}
	}
	raw := kimiPrivateDisplay.ReplaceAllString(strings.Join(text, "\n"), "[redacted]")
	raw = kimiBearerDisplay.ReplaceAllString(raw, "${1}: Bearer [redacted]")
	raw = kimiSecretDisplay.ReplaceAllString(raw, "${1}=[redacted]")
	raw = kimiAPIKeyDisplay.ReplaceAllString(raw, "[redacted]")
	raw = kimiTokenDisplay.ReplaceAllString(raw, "[redacted]")
	words := strings.FieldsFunc(raw, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r == '\uFEFF'
	})
	return kimiUTF16Prefix(strings.Join(words, " "), 4000), true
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
