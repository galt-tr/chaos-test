package scenario

import (
	"testing"

	"github.com/bsv-blockchain/chaos-test/internal/arcade"
)

func TestArcadeTxStatusAlternatives(t *testing.T) {
	cases := []struct {
		status string
		want   string
		ok     bool
	}{
		{arcade.StatusImmutable, "MINED|IMMUTABLE", true},
		{arcade.StatusMined, "MINED|IMMUTABLE", true},
		{arcade.StatusSeenOnNetwork, "MINED|IMMUTABLE", false},
		{arcade.StatusMined, "MINED", true},
		{arcade.StatusImmutable, "MINED", false},
	}
	for _, c := range cases {
		w := map[string]any{"status": c.want}
		ok, detail := arcadeTxMatches(&arcade.TxRecord{TxID: "t", Status: c.status}, statusAlternatives(w))
		if ok != c.ok {
			t.Errorf("%s against %q: got %v (%s), want %v", c.status, c.want, ok, detail, c.ok)
		}
		if w["status"] != c.want {
			t.Errorf("statusAlternatives changed the step's own map: %v", w)
		}
	}
}

func TestStatusAlternativesTrimAndMerge(t *testing.T) {
	w := map[string]any{"status": "MINED | IMMUTABLE", "statusIn": []any{"SEEN_ON_NETWORK"}}
	got := stringList(statusAlternatives(w)["statusIn"])
	want := []string{"SEEN_ON_NETWORK", "MINED", "IMMUTABLE"}
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	for _, st := range []string{arcade.StatusImmutable, arcade.StatusSeenOnNetwork} {
		if ok, detail := arcadeTxMatches(&arcade.TxRecord{TxID: "t", Status: st}, statusAlternatives(w)); !ok {
			t.Errorf("%s should match: %s", st, detail)
		}
	}
}

// A single status with statusIn is one more alternative, as with "MINED|", not an extra
// condition no record can meet.
func TestStatusAlternativesSingleStatusJoinsStatusIn(t *testing.T) {
	w := map[string]any{"status": "MINED", "statusIn": []any{"IMMUTABLE"}}
	for _, st := range []string{arcade.StatusMined, arcade.StatusImmutable} {
		if ok, detail := arcadeTxMatches(&arcade.TxRecord{TxID: "t", Status: st}, statusAlternatives(w)); !ok {
			t.Errorf("%s should match status MINED with statusIn [IMMUTABLE]: %s", st, detail)
		}
	}
	if ok, _ := arcadeTxMatches(&arcade.TxRecord{TxID: "t", Status: arcade.StatusSeenOnNetwork}, statusAlternatives(w)); ok {
		t.Error("SEEN_ON_NETWORK matched neither alternative but passed")
	}
}

func TestHeightRejectsNegative(t *testing.T) {
	for _, v := range []any{int64(-10), "-10", float64(-1), int64(1) << 33, "abc"} {
		if _, err := height(map[string]any{"from": v}, "from"); err == nil {
			t.Errorf("from %v: want an error", v)
		}
	}
	for v, want := range map[any]uint32{nil: 0, "400": 400, float64(12): 12} {
		m := map[string]any{}
		if v != nil {
			m["from"] = v
		}
		if got, err := height(m, "from"); err != nil || got != want {
			t.Errorf("from %v: got %d, %v, want %d", v, got, err, want)
		}
	}
}
