package detect

import "testing"

// The rulebook mod's hold of a memory note that a Write saves is the review loop working, not a failing Write: it
// has no key, whichever way the reviewer judged and at whatever round. A Write's other errors still are keyed. The
// note texts here are made up.
func TestARulebookHoldOfAWriteIsNoFailure(t *testing.T) {
	for _, text := range []string{
		"rulebook: a reviewer checked this memory note against the conversation and could not confirm it (round 1): The quote holds, but the note widens it. Nothing was written: save it again.",
		"rulebook: a reviewer checked this memory note against the conversation and found it wrong (round 1): The note says a step ran that did not.",
		"rulebook: a reviewer checked this memory note against the conversation and could not confirm it (round 3): The note still states a relay as a ruling.",
	} {
		for _, msg := range []string{text, "<tool_use_error>" + text + "</tool_use_error>"} {
			if k, ok := FailureOf("claude", "Write", msg, `{"file_path":"/w/memory/note.md"}`); ok {
				t.Errorf("%q: keyed %q, want no key", msg, k.String())
			}
		}
		for _, kind := range []string{"deny", "held"} {
			if k, ok := MistakeKey(kind, "Write", "Write: "+text); ok {
				t.Errorf("%s: keyed %q, want no key", kind, k.String())
			}
		}
	}
	for _, c := range []struct{ text, want string }{
		{"rulebook: a reviewer is down", "tool:write:rulebook: a reviewer is down"},
		{"<tool_use_error>rulebook: a reviewer is down</tool_use_error>", "guard:rulebook:a reviewer is down"},
	} {
		k, ok := FailureOf("claude", "Write", c.text, `{"file_path":"/w/memory/note.md"}`)
		if !ok || k.String() != c.want {
			t.Errorf("%q: keyed %q (%v), want %q", c.text, k.String(), ok, c.want)
		}
	}
}
