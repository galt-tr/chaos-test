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
