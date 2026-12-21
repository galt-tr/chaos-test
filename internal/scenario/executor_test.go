package scenario

import (
	"context"
	"strings"
	"testing"
	"time"
)

// An assertion message names results: ${...} in it resolves, and one that does not resolve is
// kept as written, so the failure still reads.
func TestAssertMessageResolves(t *testing.T) {
	x := &executor{e: &Engine{}, r: &Run{Vars: map[string]any{"proofs": map[string]any{"summary": "3 of 4 proven"}}}}
	for _, tc := range []struct{ msg, want string }{
		{"nothing lost (${proofs.summary})", "nothing lost (3 of 4 proven): "},
		{"typo (${proofz.summary})", "typo (${proofz.summary}): "},
	} {
		res := x.assert(context.Background(), Assertion{Check: "expr", With: map[string]any{"left": "a", "right": "b"}, Message: tc.msg}, 0)
		if res.Passed || !strings.HasPrefix(res.Detail, tc.want) {
			t.Fatalf("message %q: detail = %q, want prefix %q", tc.msg, res.Detail, tc.want)
		}
	}
}

// An assertion timeout can name a param: "${wait}" resolves to the param, not the 30s default.
func TestAssertTimeoutResolves(t *testing.T) {
	x := &executor{e: &Engine{}, r: &Run{Params: map[string]any{"wait": "600s"}}}
	if got := parseDuration(x.text("${wait}"), 30*time.Second); got != 600*time.Second {
		t.Fatalf("timeout = %s, want 600s", got)
	}
}
