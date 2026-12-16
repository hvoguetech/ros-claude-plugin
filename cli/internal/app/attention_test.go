package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestAttentionPassesTheServersAnswerThroughAsJSON(t *testing.T) {
	h := newHarness(t)
	h.signIn(time.Hour)
	h.srv.Attention = map[string]any{"needs_you": 3, "running": 1,
		"events": []any{map[string]any{"kind": "task_finished", "title": "Ship it", "path": "/?project=p1&screen=task&id=t1"}}}

	code, out, errOut := h.run("", "attention", "--json", "--since", "2026-12-16T09:00:00Z")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got["needs_you"] != float64(3) || got["ros_url"] != h.srv.URL || len(got["events"].([]any)) != 1 {
		t.Fatalf("unexpected answer: %v", got)
	}
	if h.srv.AttentionCalls[0] != "2026-12-16T09:00:00Z" {
		t.Fatalf("cursor not sent: %v", h.srv.AttentionCalls)
	}

	// first poll: no cursor, no events; plain output is readable
	code, out, _ = h.run("", "attention")
	if code != 0 || !strings.Contains(out, "Needs you:  3") || strings.Contains(out, "Ship it") {
		t.Fatalf("plain output: %d %q", code, out)
	}
}

func TestAttentionSaysWhyWhenItCannotAnswer(t *testing.T) {
	h := newHarness(t)
	code, out, _ := h.run("", "attention", "--json")
	if code != 1 || !strings.Contains(out, `"error":"signed_out"`) {
		t.Fatalf("signed out: %d %q", code, out)
	}
	code, out, _ = h.run("", "attention", "--json", "--nope")
	if code != 1 || !strings.Contains(out, `"error":"unavailable"`) {
		t.Fatalf("bad flag: %d %q", code, out)
	}
	h.signIn(time.Hour)
	h.srv.LocalAgentDisabled = true
	code, out, _ = h.run("", "attention", "--json")
	if code != 1 || !strings.Contains(out, `"error":"local_agent_disabled"`) {
		t.Fatalf("disabled: %d %q", code, out)
	}
}
