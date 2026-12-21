package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/bsv-regtest/teranode"
	"github.com/bsv-blockchain/chaos-test/internal/arcade"
)

// fakeNode serves getbestblockhash, getblockheader, getblockhash and getchaintips from an
// in-memory chain.
type fakeNode struct {
	byHash   map[string]header
	byHeight map[uint32]string
	tip      string
	tips     []teranode.ChainTip
	tipReads int
	fail     string // a method that errors, as a stopped or invalidated node would
}

func newChain(n uint32, fork uint32, tag string) *fakeNode {
	f := &fakeNode{byHash: map[string]header{}, byHeight: map[uint32]string{}}
	prev := ""
	for h := uint32(0); h <= n; h++ {
		id := fmt.Sprintf("%064d", h)
		if fork > 0 && h >= fork {
			id = fmt.Sprintf("%s%060d", tag, h)
		}
		f.byHash[id] = header{Hash: id, Height: h, PrevHash: prev, MerkleRoot: "root-" + id}
		f.byHeight[h] = id
		prev, f.tip = id, id
	}
	f.tips = []teranode.ChainTip{{Height: n, Status: "active"}}
	return f
}

func (f *fakeNode) Call(_ context.Context, method string, params []any, out any) error {
	var v any
	if method == f.fail {
		return fmt.Errorf("%s: connection refused", method)
	}
	switch method {
	case "getbestblockhash":
		f.tipReads++
		v = f.tip
	case "getblockheader":
		h, ok := f.byHash[params[0].(string)]
		if !ok {
			return fmt.Errorf("block not found")
		}
		v = h
	case "getblockhash":
		v = f.byHeight[params[0].(uint32)]
	case "getchaintips":
		v = f.tips
	default:
		return fmt.Errorf("unexpected %s", method)
	}
	b, _ := json.Marshal(v)
	return json.Unmarshal(b, out)
}

func TestChainAgrees(t *testing.T) {
	nodes := []Node{{"a", newChain(20, 0, "")}, {"b", newChain(20, 0, "")}, {"sv1", newChain(20, 0, "")}}
	r, err := Chain(context.Background(), nodes, 0, broadcaster(20, func(_ context.Context, h uint32) (string, error) {
		return fmt.Sprintf("%064d", h), nil
	}), 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.Divergences != 0 || r.Heights != 21 || r.To != 20 || r.BroadcasterTo != 20 {
		t.Fatalf("want 21 agreeing heights, got %s", r.Summary())
	}
}

func TestChainDivergenceNamesHeightAndNode(t *testing.T) {
	nodes := []Node{{"a", newChain(20, 0, "")}, {"c", newChain(20, 15, "cccc")}}
	r, err := Chain(context.Background(), nodes, 0, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.Divergences != 6 {
		t.Fatalf("want 6 divergent heights (15-20), got %s", r.Summary())
	}
	if !strings.Contains(r.Listed[0], "height 15") || !strings.Contains(r.Listed[0], "c has") {
		t.Fatalf("first divergence should name height 15 and node c: %s", r.Listed[0])
	}
}

func TestChainLowestTipAndStaleForks(t *testing.T) {
	behind := newChain(18, 0, "")
	behind.tips = append(behind.tips, teranode.ChainTip{Height: 12, BranchLen: 3, Status: "valid-fork"})
	r, err := Chain(context.Background(), []Node{{"a", newChain(20, 0, "")}, {"b", behind}}, 0, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.To != 20 || r.Divergences != 0 || r.StaleTips != 1 || r.DeepestFork != 3 {
		t.Fatalf("want audit to the highest tip with one stale fork of 3, got %s", r.Summary())
	}
}

// A node whose getchaintips fails (teranode can time out on it after a deep fork) is named,
// its stale tips left uncounted, and the chain is still audited.
func TestChainGetChainTipsFailureIsNamed(t *testing.T) {
	slow := newChain(20, 0, "")
	slow.fail = "getchaintips"
	other := newChain(20, 0, "")
	other.tips = append(other.tips, teranode.ChainTip{Height: 15, BranchLen: 2, Status: "valid-fork"})
	r, err := Chain(context.Background(), []Node{{"a", other}, {"b", slow}}, 0, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.Divergences != 0 || r.StaleTips != 1 || len(r.NoTips) != 1 || r.NoTips[0] != "b" {
		t.Fatalf("want b named in NoTips and a's one stale tip counted, got %s", r.Summary())
	}
	if !strings.Contains(r.Summary(), "no getchaintips from b") {
		t.Fatalf("summary does not name b: %s", r.Summary())
	}
}

// A lagging node must not hide a divergence between the others above its tip (seen on the
// multinode stack: B one block behind while A and C split at the next height).
func TestChainLaggingNodeDoesNotHideDivergence(t *testing.T) {
	nodes := []Node{{"a", newChain(5, 0, "")}, {"b", newChain(4, 0, "")}, {"c", newChain(5, 5, "cccc")}}
	r, err := Chain(context.Background(), nodes, 0, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.Divergences != 1 || !strings.Contains(r.Listed[0], "height 5") {
		t.Fatalf("want the split at height 5 found despite b at 4, got %s", r.Summary())
	}
}

func TestChainBroadcasterDisagrees(t *testing.T) {
	r, err := Chain(context.Background(), []Node{{"a", newChain(5, 0, "")}}, 0, broadcaster(5, func(_ context.Context, h uint32) (string, error) {
		if h == 3 {
			return "other", nil
		}
		return fmt.Sprintf("%064d", h), nil
	}), 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.Divergences != 1 || !strings.Contains(r.Listed[0], "broadcaster") {
		t.Fatalf("want one broadcaster divergence, got %s", r.Summary())
	}
}

func broadcaster(tip uint32, hashAt func(context.Context, uint32) (string, error)) *Broadcaster {
	return &Broadcaster{Tip: func(context.Context) (uint32, error) { return tip, nil }, HashAt: hashAt}
}

// A broadcaster a block behind the nodes is compared up to its own tip, not asked for a
// height it has not reached (which chaintracks answers with an error).
func TestChainBroadcasterBehind(t *testing.T) {
	r, err := Chain(context.Background(), []Node{{"a", newChain(5, 0, "")}}, 0, broadcaster(4, func(_ context.Context, h uint32) (string, error) {
		if h > 4 {
			return "", fmt.Errorf("no header at %d", h)
		}
		return fmt.Sprintf("%064d", h), nil
	}), 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.Divergences != 0 || r.To != 5 || r.BroadcasterTo != 4 {
		t.Fatalf("want nodes audited to 5 and the broadcaster to 4, got %s", r.Summary())
	}
}

// Captured on the multinode stack (2026-11-03): tx f9808a6e… mined in block 1102.
const (
	txID      = "f9808a6e504b8b73157e76dbcace710b31cef6e63c4c044af64bd4beda396cb0"
	bump      = "fd4e0401020102b06c39dabed44bf64a044c3ce6f6ce310b71cecadb767e15738b4b506e8a80f900007b5a0e56f6d10be812d909d9d2d3aef8678adffddc566a737745b0671eaf439c"
	root      = "5e56ad8da6ce15477a19c7ee2217f25a27328064fcfdb25e333af0b745656b2e"
	blockHash = "35e429e778b2d44fc4944c2e479daeb2c54303a676853bf46bb87ea4742467bd"
)

// minedAt is block 1102's header time in these fixtures.
var minedAt = time.Date(2026, 11, 3, 8, 4, 0, 0, time.UTC)

func nodeWithBlock(hash, merkleRoot string) *fakeNode {
	return &fakeNode{
		byHash:   map[string]header{hash: {Hash: hash, Height: 1102, MerkleRoot: merkleRoot, Time: minedAt.Unix()}},
		byHeight: map[uint32]string{1102: hash},
		tip:      hash,
	}
}

// nodeAt1101 is a node whose tip is one block below the proof's block.
func nodeAt1101() *fakeNode {
	h := strings.Repeat("1", 64)
	return &fakeNode{
		byHash:   map[string]header{h: {Hash: h, Height: 1101}},
		byHeight: map[uint32]string{1101: h},
		tip:      h,
	}
}

func getter(recs map[string]*arcade.TxRecord) GetTx {
	return func(_ context.Context, id string) (*arcade.TxRecord, error) {
		if r, ok := recs[id]; ok {
			return r, nil
		}
		return nil, arcade.ErrTxNotFound
	}
}

func TestProofs(t *testing.T) {
	submitted := minedAt.Add(-10 * time.Second)
	// arcade's timestamp is its last update, an hour on for a tx long since IMMUTABLE; the
	// latency must come from the block's time, not from it.
	recs := map[string]*arcade.TxRecord{
		txID:      {TxID: txID, Status: arcade.StatusImmutable, BlockHash: blockHash, MerklePath: bump, Timestamp: minedAt.Add(time.Hour).Format(time.RFC3339Nano)},
		"pending": {TxID: "pending", Status: arcade.StatusSeenOnNetwork},
	}
	good := []Node{{"a", nodeWithBlock(blockHash, root)}, {"sv1", nodeWithBlock(blockHash, root)}}
	r, err := Proofs(context.Background(), []Tx{{ID: txID, Submitted: submitted}, {ID: "pending"}, {ID: "gone"}}, getter(recs), good)
	if err != nil {
		t.Fatal(err)
	}
	if r.Proven != 1 || r.Unproven != 2 || r.Mismatched != 0 || r.LatencyMax != "10s" {
		t.Fatalf("want 1 proven (10s), 2 unproven, got %s", r.Summary())
	}
}

func TestProofsMismatchOnOneNode(t *testing.T) {
	recs := map[string]*arcade.TxRecord{txID: {TxID: txID, Status: arcade.StatusMined, BlockHash: blockHash, MerklePath: bump}}
	cases := map[string]*fakeNode{
		"wrong root":          nodeWithBlock(blockHash, strings.Repeat("0", 64)),
		"other block at 1102": nodeWithBlock(strings.Repeat("e", 64), root),
	}
	for name, sv := range cases {
		nodes := []Node{{"a", nodeWithBlock(blockHash, root)}, {"sv1", sv}}
		r, err := Proofs(context.Background(), []Tx{{ID: txID}}, getter(recs), nodes)
		if err != nil {
			t.Fatal(err)
		}
		if r.Mismatched != 1 || !strings.Contains(r.Listed[0], "sv1") {
			t.Fatalf("%s: want a mismatch naming sv1, got %s", name, r.Summary())
		}
	}
}

func TestProofsNeedNodes(t *testing.T) {
	recs := map[string]*arcade.TxRecord{txID: {TxID: txID, Status: arcade.StatusMined, BlockHash: blockHash, MerklePath: bump}}
	if _, err := Proofs(context.Background(), []Tx{{ID: txID}}, getter(recs), nil); err == nil {
		t.Fatal("an audit with no nodes passed instead of failing")
	}
}

// The last transactions of a run are often in a block an SV node has not received yet: that
// node is skipped for the proof, not allowed to abort the audit.
func TestProofsSkipNodeBehind(t *testing.T) {
	recs := map[string]*arcade.TxRecord{txID: {TxID: txID, Status: arcade.StatusMined, BlockHash: blockHash, MerklePath: bump}}
	nodes := []Node{{"a", nodeWithBlock(blockHash, root)}, {"sv1", nodeAt1101()}}
	r, err := Proofs(context.Background(), []Tx{{ID: txID}}, getter(recs), nodes)
	if err != nil {
		t.Fatal(err)
	}
	if r.Proven != 1 || r.Partial != 1 || r.Mismatched != 0 {
		t.Fatalf("want 1 proven on fewer nodes, got %s", r.Summary())
	}

	r, err = Proofs(context.Background(), []Tx{{ID: txID}}, getter(recs), []Node{{"sv1", nodeAt1101()}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Proven != 0 || r.Unproven != 1 || !strings.Contains(r.Listed[0], "no node has reached") {
		t.Fatalf("a proof no node could check must not count as proven, got %s", r.Summary())
	}
}

// A lagging node's tip is read again once per height it lacks, not once per transaction.
func TestProofsReadLaggingTipOncePerHeight(t *testing.T) {
	recs := map[string]*arcade.TxRecord{txID: {TxID: txID, Status: arcade.StatusMined, BlockHash: blockHash, MerklePath: bump}}
	txs := make([]Tx, 50) // 50 audits of the same tx: one block height, like a busy block
	for i := range txs {
		txs[i] = Tx{ID: txID}
	}
	behind := nodeAt1101()
	r, err := Proofs(context.Background(), txs, getter(recs), []Node{{"a", nodeWithBlock(blockHash, root)}, {"sv1", behind}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Proven != 50 || r.Partial != 50 || behind.tipReads != 1 {
		t.Fatalf("want 50 proven on a alone and sv1's tip read once, got %s and %d reads", r.Summary(), behind.tipReads)
	}
}

// An SV node stalled far below the others must not stop the broadcaster being compared at
// the heights the others hold.
func TestChainBroadcasterComparedAboveLaggingNode(t *testing.T) {
	nodes := []Node{{"a", newChain(10, 0, "")}, {"sv1", newChain(2, 0, "")}}
	r, err := Chain(context.Background(), nodes, 5, broadcaster(10, func(_ context.Context, h uint32) (string, error) {
		if h == 8 {
			return "fork", nil
		}
		return fmt.Sprintf("%064d", h), nil
	}), 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.BroadcasterTo != 10 || r.Divergences != 1 || !strings.Contains(r.Listed[0], "height 8") {
		t.Fatalf("want the broadcaster's fork at 8 found with sv1 at 2, got %s", r.Summary())
	}
}

func TestChainComparingNothingFails(t *testing.T) {
	if _, err := Chain(context.Background(), []Node{{"a", newChain(10, 0, "")}}, 0, nil, 0); err == nil {
		t.Fatal("a one-node audit with no broadcaster compared nothing and passed")
	}
	if _, err := Chain(context.Background(), []Node{{"a", newChain(10, 0, "")}, {"b", newChain(10, 0, "")}}, 20, nil, 0); err == nil {
		t.Fatal("an audit from above every tip passed")
	}
}

// Read on the multinode stack right after a mine: c already on a rival block at 5, which it
// drops for a's moments later. The recheck after settle sees them agree, so it is no split.
func TestChainSettledOnRecheck(t *testing.T) {
	c := newChain(5, 5, "cccc")
	agreed := fmt.Sprintf("%064d", 5)
	c.byHash[agreed] = header{Hash: agreed, Height: 5, PrevHash: fmt.Sprintf("%064d", 4), MerkleRoot: "root-" + agreed}
	c.byHeight[5] = agreed // its active chain by the time the recheck asks
	nodes := []Node{{"a", newChain(5, 0, "")}, {"c", c}}

	r, err := Chain(context.Background(), nodes, 0, nil, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if r.Divergences != 0 || r.Settled != 1 {
		t.Fatalf("want the race at 5 settled on recheck, got %s", r.Summary())
	}

	r, err = Chain(context.Background(), nodes, 0, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.Divergences != 1 || r.Settled != 0 {
		t.Fatalf("settle 0 must report the first pass, got %s", r.Summary())
	}
}

// A split that is still there on the recheck is reported, broadcaster included.
func TestChainPersistentSplitSurvivesRecheck(t *testing.T) {
	nodes := []Node{{"a", newChain(20, 0, "")}, {"c", newChain(20, 15, "cccc")}}
	r, err := Chain(context.Background(), nodes, 0, broadcaster(20, func(_ context.Context, h uint32) (string, error) {
		if h == 3 {
			return "other", nil
		}
		return fmt.Sprintf("%064d", h), nil
	}), time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if r.Divergences != 7 || r.Settled != 0 {
		t.Fatalf("want 6 node splits and 1 broadcaster split kept, got %s", r.Summary())
	}
}

// Only valid forks reaching the audited window count: not an invalidated block, not a
// headers-only branch, not a fork from an earlier scenario far below from.
func TestChainStaleTipsScopedToWindow(t *testing.T) {
	a := newChain(20, 0, "")
	a.tips = append(a.tips,
		teranode.ChainTip{Height: 3, BranchLen: 2, Status: "valid-fork"},    // below from
		teranode.ChainTip{Height: 15, BranchLen: 1, Status: "invalid"},      // refused
		teranode.ChainTip{Height: 16, BranchLen: 4, Status: "headers-only"}, // never had the blocks
		teranode.ChainTip{Height: 12, BranchLen: 2, Status: "valid-headers"},
	)
	r, err := Chain(context.Background(), []Node{{"a", a}, {"b", newChain(20, 0, "")}}, 10, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.StaleTips != 1 || r.DeepestFork != 2 {
		t.Fatalf("want only the valid-headers fork at 12 counted, got %s", r.Summary())
	}
}

// A broadcaster that fails a call is retried once; one that keeps failing makes that tx
// unproven instead of throwing the report away.
func TestProofsFetchErrorCountsUnproven(t *testing.T) {
	good := &arcade.TxRecord{TxID: txID, Status: arcade.StatusMined, BlockHash: blockHash, MerklePath: bump}
	var mu sync.Mutex
	calls := map[string]int{}
	get := func(_ context.Context, id string) (*arcade.TxRecord, error) {
		mu.Lock()
		calls[id]++
		n := calls[id]
		mu.Unlock()
		switch {
		case id == txID && n == 1:
			return nil, errors.New("connection reset") // transient: the retry gets it
		case id == txID:
			return good, nil
		default:
			return nil, errors.New("502 bad gateway")
		}
	}
	r, err := Proofs(context.Background(), []Tx{{ID: txID}, {ID: "down"}}, get, []Node{{"a", nodeWithBlock(blockHash, root)}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Proven != 1 || r.Unproven != 1 || r.FetchErrors != 1 || calls["down"] != 2 {
		t.Fatalf("want 1 proven after a retry and 1 fetch error after 2 tries, got %s (%d tries)", r.Summary(), calls["down"])
	}
}

// A step deadline mid-audit still yields a report: the txs left count as fetch errors.
func TestProofsDeadlineKeepsReport(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	recs := map[string]*arcade.TxRecord{txID: {TxID: txID, Status: arcade.StatusMined, BlockHash: blockHash, MerklePath: bump}}
	r, err := Proofs(ctx, []Tx{{ID: txID}, {ID: txID}}, getter(recs), []Node{{"a", nodeWithBlock(blockHash, root)}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Checked != 2 || r.FetchErrors != 2 {
		t.Fatalf("want 2 checked and 2 fetch errors, got %s", r.Summary())
	}
}

func TestPercentileNearestRank(t *testing.T) {
	lat := []time.Duration{5 * time.Second, 60 * time.Second}
	if p := percentile(lat, 0.95); p != "1m0s" {
		t.Fatalf("p95 of [5s 1m] is 1m0s by nearest rank, got %s", p)
	}
	if p := percentile(lat, 0.5); p != "5s" {
		t.Fatalf("p50 of [5s 1m] is 5s, got %s", p)
	}
	hundred := make([]time.Duration, 100)
	for i := range hundred {
		hundred[i] = time.Duration(i+1) * time.Second
	}
	if p := percentile(hundred, 0.95); p != "1m35s" {
		t.Fatalf("p95 of 1..100s is 95s, got %s", p)
	}
}

// A node that stops answering after the records were fetched stops the audit, which still
// returns the report with why it stopped.
func TestProofsLateNodeErrorKeepsReport(t *testing.T) {
	recs := map[string]*arcade.TxRecord{txID: {TxID: txID, Status: arcade.StatusMined, BlockHash: blockHash, MerklePath: bump}}
	down := nodeWithBlock(blockHash, root)
	down.fail = "getblockhash"
	r, err := Proofs(context.Background(), []Tx{{ID: txID}, {ID: "gone"}}, getter(recs), []Node{{"a", nodeWithBlock(blockHash, root)}, {"sv1", down}})
	if err == nil || r == nil {
		t.Fatalf("want an error and a report, got %v, %v", r, err)
	}
	if r.Checked != 0 || !strings.Contains(r.Aborted, "stopped after 0 of 2") || !strings.Contains(r.Summary(), "connection refused") {
		t.Fatalf("want the stop recorded, got %s", r.Summary())
	}
}

func TestProveOn(t *testing.T) {
	good := &arcade.TxRecord{TxID: txID, Status: arcade.StatusMined, BlockHash: blockHash, BlockHeight: 1102, MerklePath: bump}
	if ok, why := ProveOn(context.Background(), Node{"a", nodeWithBlock(blockHash, root)}, txID, good); !ok {
		t.Fatalf("want the proof to hold: %s", why)
	}
	wrongHeight := *good
	wrongHeight.BlockHeight = 1101
	stale := Node{"a", nodeWithBlock(strings.Repeat("e", 64), root)} // the active chain has another block at 1102
	behind := Node{"a", nodeAt1101()}
	behind.RPC.(*fakeNode).byHeight = map[uint32]string{} // getblockhash 1102 has nothing
	behind.RPC.(*fakeNode).fail = "getblockhash"
	cases := map[string]struct {
		n    Node
		rec  *arcade.TxRecord
		want string
	}{
		"path at another height than the record": {Node{"a", nodeWithBlock(blockHash, root)}, &wrongHeight, "at height 1102 but the record has"},
		"stale block":                            {stale, good, "a has eeeeeeeeeeee"},
		"node not there yet":                     {behind, good, "has no block at 1102"},
		"no path":                                {Node{"a", nodeWithBlock(blockHash, root)}, &arcade.TxRecord{TxID: txID, Status: arcade.StatusMined}, "no merklePath"},
	}
	for name, c := range cases {
		ok, why := ProveOn(context.Background(), c.n, txID, c.rec)
		if ok || !strings.Contains(why, c.want) {
			t.Errorf("%s: want a failure containing %q, got %v %q", name, c.want, ok, why)
		}
	}
}

// The count and the blame must not depend on where the forked node is listed.
func TestChainDivergenceIndependentOfNodeOrder(t *testing.T) {
	agree := func(_ context.Context, h uint32) (string, error) { return fmt.Sprintf("%064d", h), nil }
	for _, order := range [][]string{{"c", "a", "b"}, {"a", "b", "c"}, {"a", "c", "b"}} {
		var nodes []Node
		for _, name := range order {
			if name == "c" {
				nodes = append(nodes, Node{name, newChain(20, 15, "cccc")})
			} else {
				nodes = append(nodes, Node{name, newChain(20, 0, "")})
			}
		}
		r, err := Chain(context.Background(), nodes, 0, broadcaster(20, agree), 0)
		if err != nil {
			t.Fatal(err)
		}
		if r.Divergences != 6 || !strings.HasPrefix(r.Listed[0], "height 15: c has") {
			t.Fatalf("order %v: want 6 divergences blaming c, got %s", order, r.Summary())
		}
	}
}

// A node that cannot answer the recheck (stopped, or reorged below the height) settles
// nothing: the split from the first pass is reported, with why the recheck failed.
func TestChainRecheckFailureKeepsSplit(t *testing.T) {
	c := newChain(5, 5, "cccc")
	c.fail = "getblockhash"
	r, err := Chain(context.Background(), []Node{{"a", newChain(5, 0, "")}, {"c", c}}, 0, nil, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if r.Divergences != 1 || r.Settled != 0 || !strings.Contains(r.Listed[0], "recheck failed") {
		t.Fatalf("want the split kept with the recheck failure, got %s", r.Summary())
	}
}
