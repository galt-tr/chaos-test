// Package audit checks chain integrity from outside the nodes, through their RPC: every node
// must hold the same chain, and every merkle proof the broadcaster hands out must hold on every
// node. It reads nothing from node stores, so teranodes and SV nodes are audited the same way.
package audit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/bsv-regtest/teranode"
	"github.com/bsv-blockchain/chaos-test/internal/arcade"
)

// maxListed caps the divergences and failures a report spells out; the counts stay exact.
const maxListed = 10

// Proofs reads the broadcaster's records fetchWorkers at a time, each call bounded by
// fetchTimeout: one at a time, a nightly's ~7,000 transactions take most of a step's deadline.
const (
	fetchWorkers = 16
	fetchTimeout = 10 * time.Second
)

// Caller is a Bitcoin-style JSON-RPC client (teranode and bitcoin-sv speak the same wire format).
type Caller interface {
	Call(ctx context.Context, method string, params []any, out any) error
}

// Node is one chain participant to audit.
type Node struct {
	Name string
	RPC  Caller
}

// header is getblockheader's verbose answer. teranode.BlockHeader is the asset API's, which
// carries no merkle root.
type header struct {
	Hash       string `json:"hash"`
	Height     uint32 `json:"height"`
	PrevHash   string `json:"previousblockhash"`
	MerkleRoot string `json:"merkleroot"`
	Time       int64  `json:"time"`
}

// Broadcaster is a third party whose view of the chain is audited alongside the nodes' (the
// broadcaster's chaintracks): Tip is the height it has reached, HashAt the block it holds at
// a height.
type Broadcaster struct {
	Tip    func(ctx context.Context) (uint32, error)
	HashAt func(ctx context.Context, height uint32) (string, error)
}

// ChainReport is the result of Chain.
type ChainReport struct {
	From        uint32            `json:"from"`
	To          uint32            `json:"to"`
	Heights     int               `json:"heights"`
	Nodes       []string          `json:"nodes"`
	Tips        map[string]uint32 `json:"tips"`
	Divergences int               `json:"divergences"`
	Listed      []string          `json:"listed,omitempty"`
	// StaleTips and DeepestFork count the valid forks getchaintips reports that reach from or
	// above. teranode caches getchaintips for up to 5 minutes (rpc_cache_enabled), so on a
	// teranode they can miss a fork made in the last few minutes.
	StaleTips   int    `json:"staleTips"`
	DeepestFork uint32 `json:"deepestFork"`
	// Settled counts the heights that disagreed on the first pass and agreed when read again
	// after the settle delay: a block still propagating, or a tip race the nodes resolved.
	// They are not divergences.
	Settled int `json:"settled"`
	// Compared counts the heights held by at least two of the nodes and the broadcaster, the
	// ones where a divergence could have been seen at all.
	Compared int `json:"compared"`
	// BroadcasterTo is the highest height the broadcaster was compared at (0 when it was not
	// audited or has not reached from).
	BroadcasterTo uint32 `json:"broadcasterTo,omitempty"`
}

func (r *ChainReport) diverge(format string, a ...any) {
	r.Divergences++
	if len(r.Listed) < maxListed {
		r.Listed = append(r.Listed, fmt.Sprintf(format, a...))
	}
}

// Summary is a one-line account of the report.
func (r *ChainReport) Summary() string {
	s := fmt.Sprintf("%d heights (%d-%d, %d compared) on %d nodes, %d divergence(s), %d stale tip(s), deepest fork %d",
		r.Heights, r.From, r.To, r.Compared, len(r.Nodes), r.Divergences, r.StaleTips, r.DeepestFork)
	if r.BroadcasterTo > 0 {
		s += fmt.Sprintf(", broadcaster compared to %d", r.BroadcasterTo)
	}
	if r.Settled > 0 {
		s += fmt.Sprintf(", %d height(s) settled on recheck", r.Settled)
	}
	if len(r.Listed) > 0 {
		s += ": " + strings.Join(r.Listed, "; ")
	}
	return s
}

// Chain walks each node's chain from its tip back to height from, following previousblockhash
// (which also proves each chain is linked), and requires the nodes that hold a height to hold
// the same block hash and merkle root there, up to the highest tip. The broadcaster, when
// given, must agree at every height up to its own tip that some node holds. A node or a
// broadcaster that lags is left out of the heights it has not reached instead of capping the
// audit, which would hide a divergence between the others above it.
//
// A height that disagrees is read again after settle (getblockhash, which teranode does not
// cache), from the nodes that held it and the broadcaster, and counts as a divergence only if
// it still disagrees: a block still propagating, or a tip race the nodes resolve moments
// later, is not a split. settle 0 reports the first pass as it is.
//
// An audit that compares nothing is an error, not a pass: a height counts as compared only
// when at least two of the nodes and the broadcaster hold it.
//
// Stale tips from getchaintips are counted, not treated as divergence: a resolved fork is
// normal; disagreement about the active chain is not.
func Chain(ctx context.Context, nodes []Node, from uint32, b *Broadcaster, settle time.Duration) (*ChainReport, error) {
	if len(nodes) == 0 {
		return nil, errors.New("no nodes to audit")
	}
	r := &ChainReport{From: from, Tips: map[string]uint32{}}
	walks, err := walkAll(ctx, nodes, from)
	if err != nil {
		return nil, err
	}
	highest := uint32(0)
	for i, n := range nodes {
		w := walks[i]
		r.Nodes = append(r.Nodes, n.Name)
		r.Tips[n.Name] = w.tip
		highest = max(highest, w.tip)
		for _, msg := range w.breaks {
			r.diverge("%s", msg)
		}
		r.StaleTips += w.staleTips
		r.DeepestFork = max(r.DeepestFork, w.deepestFork)
	}
	if highest < from {
		return nil, fmt.Errorf("from %d is above every node's tip (highest %d)", from, highest)
	}
	r.To = highest
	// The broadcaster's tip is read once, after the walks: a block it receives during the
	// audit is left for the next one.
	var bTip uint32
	if b != nil {
		if bTip, err = b.Tip(ctx); err != nil {
			return nil, fmt.Errorf("broadcaster tip: %w", err)
		}
	}
	// bHash reads the broadcaster at h when it is audited there: it has reached h and some
	// node holds h to compare it with.
	bHash := func(h uint32, held int) (string, bool, error) {
		if b == nil || held == 0 || h > bTip {
			return "", false, nil
		}
		c, err := b.HashAt(ctx, h)
		if err != nil {
			return "", false, fmt.Errorf("broadcaster hash at %d: %w", h, err)
		}
		return c, true, nil
	}
	var split []uint32
	found := map[uint32][]string{}
	for h := from; h <= highest; h++ {
		var hs []held
		for i, n := range nodes {
			if got, ok := walks[i].chain[h]; ok {
				hs = append(hs, held{n.Name, got})
			}
		}
		r.Heights++
		c, withB, err := bHash(h, len(hs))
		if err != nil {
			return nil, err
		}
		if withB {
			r.BroadcasterTo = h
		}
		msgs, holders := compare(h, hs, c, withB)
		if holders >= 2 {
			r.Compared++
		}
		if len(msgs) > 0 {
			split, found[h] = append(split, h), msgs
		}
	}
	if r.Compared == 0 {
		who := strings.Join(r.Nodes, ", ")
		if b != nil {
			who += " and the broadcaster"
		}
		return nil, fmt.Errorf("nothing to compare from %d: no height is held by two or more of %s", from, who)
	}
	if len(split) > 0 && settle > 0 {
		select {
		case <-time.After(settle):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		for _, h := range split {
			var hs []held
			for i, n := range nodes {
				if _, ok := walks[i].chain[h]; !ok {
					continue
				}
				got, err := canonicalHeader(ctx, n, h)
				if err != nil {
					return nil, fmt.Errorf("recheck: %w", err)
				}
				hs = append(hs, held{n.Name, got})
			}
			c, withB, err := bHash(h, len(hs))
			if err != nil {
				return nil, fmt.Errorf("recheck: %w", err)
			}
			if msgs, _ := compare(h, hs, c, withB); len(msgs) > 0 {
				found[h] = msgs
			} else {
				delete(found, h)
				r.Settled++
			}
		}
	}
	for _, h := range split {
		for _, msg := range found[h] {
			r.diverge("%s", msg)
		}
	}
	return r, nil
}

// held is the block one node holds at a height.
type held struct {
	node string
	h    header
}

// compare checks every block held at height against the first, and the broadcaster's hash c
// (when withB) against the first too. It returns the disagreements and how many hold height.
func compare(height uint32, hs []held, c string, withB bool) (msgs []string, holders int) {
	if len(hs) == 0 {
		return nil, 0
	}
	ref := hs[0]
	for _, o := range hs[1:] {
		if o.h.Hash != ref.h.Hash || o.h.MerkleRoot != ref.h.MerkleRoot {
			msgs = append(msgs, fmt.Sprintf("height %d: %s has %s (root %s), %s has %s (root %s)", height,
				ref.node, short(ref.h.Hash), short(ref.h.MerkleRoot), o.node, short(o.h.Hash), short(o.h.MerkleRoot)))
		}
	}
	holders = len(hs)
	if withB {
		holders++
		if c != ref.h.Hash {
			msgs = append(msgs, fmt.Sprintf("height %d: broadcaster has %s, %s has %s", height, short(c), ref.node, short(ref.h.Hash)))
		}
	}
	return msgs, holders
}

// nodeWalk is one node's chain as walk read it.
type nodeWalk struct {
	chain       map[uint32]header
	tip         uint32
	breaks      []string
	staleTips   int
	deepestFork uint32
}

// walkAll walks every node at once: one at a time would take a header round trip per height
// per node in sequence, and widen the window in which a reorg between two walks reads as a
// divergence.
func walkAll(ctx context.Context, nodes []Node, from uint32) ([]nodeWalk, error) {
	out := make([]nodeWalk, len(nodes))
	errs := make([]error, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := walk(ctx, n, from)
			if err == nil {
				err = forks(ctx, n, from, &w)
			}
			out[i], errs[i] = w, err
		}()
	}
	wg.Wait()
	return out, errors.Join(errs...)
}

func walk(ctx context.Context, n Node, from uint32) (nodeWalk, error) {
	w := nodeWalk{chain: map[uint32]header{}}
	var hash string
	if err := n.RPC.Call(ctx, "getbestblockhash", nil, &hash); err != nil {
		return w, fmt.Errorf("%s: getbestblockhash: %w", n.Name, err)
	}
	for first := true; ; first = false {
		var h header
		if err := n.RPC.Call(ctx, "getblockheader", []any{hash, true}, &h); err != nil {
			return w, fmt.Errorf("%s: getblockheader %s: %w", n.Name, short(hash), err)
		}
		if first {
			w.tip = h.Height
		} else if want := w.tip - uint32(len(w.chain)); h.Height != want {
			w.breaks = append(w.breaks, fmt.Sprintf("%s: block %s at height %d is the parent of height %d",
				n.Name, short(h.Hash), h.Height, want+1))
			return w, nil
		}
		w.chain[h.Height] = h
		if h.Height <= from || h.PrevHash == "" {
			return w, nil
		}
		hash = h.PrevHash
	}
}

// forks counts the node's valid forks whose blocks reach from or above. The active tip is the
// chain itself; an invalid tip is a block the node refused (an invalidateblock, say) and a
// headers-only one a chain it never had the blocks for, neither a fork it followed.
func forks(ctx context.Context, n Node, from uint32, w *nodeWalk) error {
	var tips []teranode.ChainTip
	if err := n.RPC.Call(ctx, "getchaintips", nil, &tips); err != nil {
		return fmt.Errorf("%s: getchaintips: %w", n.Name, err)
	}
	for _, t := range tips {
		if (t.Status != "valid-fork" && t.Status != "valid-headers") || t.Height < from {
			continue
		}
		w.staleTips++
		w.deepestFork = max(w.deepestFork, t.BranchLen)
	}
	return nil
}

// Tx is a transaction to audit: its id and, when known, when it was submitted.
type Tx struct {
	ID        string
	Submitted time.Time
}

// GetTx reads the broadcaster's record of a transaction.
type GetTx func(ctx context.Context, txid string) (*arcade.TxRecord, error)

// ProofReport is the result of Proofs.
type ProofReport struct {
	Checked    int `json:"checked"`
	Proven     int `json:"proven"`
	Unproven   int `json:"unproven"`
	Mismatched int `json:"mismatched"`
	// Partial counts proven transactions that at least one node could not check because it
	// had not reached the block's height yet; they were checked on every node that had.
	Partial int `json:"partial"`
	// FetchErrors counts the transactions whose record the broadcaster failed to return
	// (after one retry); they count as unproven.
	FetchErrors int      `json:"fetchErrors"`
	Listed      []string `json:"listed,omitempty"`
	LatencyP50  string   `json:"latencyP50,omitempty"`
	LatencyP95  string   `json:"latencyP95,omitempty"`
	LatencyMax  string   `json:"latencyMax,omitempty"`
}

// ProvenRatio is the share of checked transactions with a proof that held everywhere.
func (r *ProofReport) ProvenRatio() float64 {
	if r.Checked == 0 {
		return 0
	}
	return float64(r.Proven) / float64(r.Checked)
}

// Summary is a one-line account of the report.
func (r *ProofReport) Summary() string {
	s := fmt.Sprintf("%d tx checked: %d proven, %d unproven, %d mismatched", r.Checked, r.Proven, r.Unproven, r.Mismatched)
	if r.Partial > 0 {
		s += fmt.Sprintf(" (%d proven on fewer than all nodes, the others behind)", r.Partial)
	}
	if r.FetchErrors > 0 {
		s += fmt.Sprintf(" (%d unproven because the broadcaster did not answer)", r.FetchErrors)
	}
	if r.LatencyP50 != "" {
		s += fmt.Sprintf("; submit to block time p50 %s, p95 %s, max %s (whole seconds)", r.LatencyP50, r.LatencyP95, r.LatencyMax)
	}
	if len(r.Listed) > 0 {
		s += ": " + strings.Join(r.Listed, "; ")
	}
	return s
}

func (r *ProofReport) fail(mismatch bool, format string, a ...any) {
	if mismatch {
		r.Mismatched++
	} else {
		r.Unproven++
	}
	if len(r.Listed) < maxListed {
		r.Listed = append(r.Listed, fmt.Sprintf(format, a...))
	}
}

// Proofs requires each transaction to be MINED (or IMMUTABLE) with a merkle path that proves
// it against the header merkle root, at the same height, of the block every node holds at that
// height. Unproven means the broadcaster has no proof yet, or no node has reached its block;
// mismatched means the proof it hands out is wrong for at least one node, which is an
// integrity failure. A node that has not reached a proof's height is skipped for that proof
// (counted in Partial) rather than failing the audit: the last transactions of a run are often
// in a block an SV node has not received yet.
//
// The records are fetched concurrently up front; a fetch that fails twice counts the
// transaction as unproven (FetchErrors) instead of discarding the whole report.
func Proofs(ctx context.Context, txs []Tx, get GetTx, nodes []Node) (*ProofReport, error) {
	if len(nodes) == 0 {
		return nil, errors.New("no nodes to audit")
	}
	r := &ProofReport{}
	type key struct {
		node   string
		height uint32
	}
	canon := map[key]header{}
	tips := map[string]uint32{}
	refreshed := map[key]bool{}
	// reached reports whether n holds height. A node's tip is read again only the first time
	// a height above the cached one comes up, so a node that catches up during the audit is
	// checked from then on, and a lagging node costs one tip read per height it lacks, not one
	// per transaction. (teranode does not implement getblockcount, so a tip read is two calls.)
	reached := func(n Node, height uint32) (bool, error) {
		tip, ok := tips[n.Name]
		if ok && height <= tip {
			return true, nil
		}
		if refreshed[key{n.Name, height}] {
			return false, nil
		}
		refreshed[key{n.Name, height}] = true
		tip, err := tipHeight(ctx, n)
		if err != nil {
			return false, err
		}
		tips[n.Name] = tip
		return height <= tip, nil
	}
	var lat []time.Duration
	recs := fetchAll(ctx, txs, get)
	for i, tx := range txs {
		r.Checked++
		rec, err := recs[i].rec, recs[i].err
		switch {
		case errors.Is(err, arcade.ErrTxNotFound):
			r.fail(false, "%s: broadcaster has no record", short(tx.ID))
			continue
		case err != nil:
			r.FetchErrors++
			r.fail(false, "%s: get: %v", short(tx.ID), err)
			continue
		case !arcade.IsGood(rec.Status):
			r.fail(false, "%s: %s", short(tx.ID), rec.Status)
			continue
		case rec.MerklePath == "":
			r.fail(false, "%s: %s without a merklePath", short(tx.ID), rec.Status)
			continue
		}
		root, height, err := arcade.ProofRoot(rec.MerklePath, tx.ID)
		if err != nil {
			r.fail(true, "%s: %v", short(tx.ID), err)
			continue
		}
		bad, checked, minedAt := "", 0, int64(0)
		for _, n := range nodes {
			k := key{n.Name, height}
			h, ok := canon[k]
			if !ok {
				in, err := reached(n, height)
				if err != nil {
					return nil, err
				}
				if !in {
					continue
				}
				if h, err = canonicalHeader(ctx, n, height); err != nil {
					return nil, err
				}
				canon[k] = h
			}
			checked++
			minedAt = h.Time
			if h.Hash != rec.BlockHash || h.MerkleRoot != root {
				bad = fmt.Sprintf("%s: proof for block %s at %d proves root %s, %s has %s (root %s) there",
					short(tx.ID), short(rec.BlockHash), height, short(root), n.Name, short(h.Hash), short(h.MerkleRoot))
				break
			}
		}
		if bad != "" {
			r.fail(true, "%s", bad)
			continue
		}
		if checked == 0 {
			r.fail(false, "%s: no node has reached block %s at %d", short(tx.ID), short(rec.BlockHash), height)
			continue
		}
		if checked < len(nodes) {
			r.Partial++
		}
		r.Proven++
		// Latency runs to the block's header time, not arcade's record timestamp, which is its
		// last update (much later for a tx already IMMUTABLE). Both ends are whole seconds.
		if mined := time.Unix(minedAt, 0); minedAt > 0 && !tx.Submitted.IsZero() && !mined.Before(tx.Submitted) {
			lat = append(lat, mined.Sub(tx.Submitted))
		}
	}
	if len(lat) > 0 {
		sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
		r.LatencyP50, r.LatencyP95 = percentile(lat, 0.5), percentile(lat, 0.95)
		r.LatencyMax = lat[len(lat)-1].Round(time.Millisecond).String()
	}
	return r, nil
}

// percentile is the nearest-rank percentile of sorted: the smallest value with at least p of
// the sample at or below it.
func percentile(sorted []time.Duration, p float64) string {
	i := max(int(math.Ceil(p*float64(len(sorted))))-1, 0)
	return sorted[i].Round(time.Millisecond).String()
}

type fetched struct {
	rec *arcade.TxRecord
	err error
}

// fetchAll reads every transaction's record, fetchWorkers at a time, each call bounded by
// fetchTimeout and retried once unless the broadcaster said it has no record. Once ctx is done
// the rest fail at once with its error rather than each waiting out a call.
func fetchAll(ctx context.Context, txs []Tx, get GetTx) []fetched {
	out := make([]fetched, len(txs))
	sem := make(chan struct{}, fetchWorkers)
	var wg sync.WaitGroup
	for i, tx := range txs {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			for try := 0; try < 2; try++ {
				if err := ctx.Err(); err != nil {
					out[i] = fetched{err: err}
					return
				}
				cctx, cancel := context.WithTimeout(ctx, fetchTimeout)
				rec, err := get(cctx, tx.ID)
				cancel()
				out[i] = fetched{rec, err}
				if err == nil || errors.Is(err, arcade.ErrTxNotFound) {
					return
				}
			}
		}()
	}
	wg.Wait()
	return out
}

func tipHeight(ctx context.Context, n Node) (uint32, error) {
	var hash string
	if err := n.RPC.Call(ctx, "getbestblockhash", nil, &hash); err != nil {
		return 0, fmt.Errorf("%s: getbestblockhash: %w", n.Name, err)
	}
	var h header
	if err := n.RPC.Call(ctx, "getblockheader", []any{hash, true}, &h); err != nil {
		return 0, fmt.Errorf("%s: getblockheader %s: %w", n.Name, short(hash), err)
	}
	return h.Height, nil
}

func canonicalHeader(ctx context.Context, n Node, height uint32) (header, error) {
	var hash string
	if err := n.RPC.Call(ctx, "getblockhash", []any{height}, &hash); err != nil {
		return header{}, fmt.Errorf("%s: getblockhash %d: %w", n.Name, height, err)
	}
	var h header
	if err := n.RPC.Call(ctx, "getblockheader", []any{hash, true}, &h); err != nil {
		return header{}, fmt.Errorf("%s: getblockheader %s: %w", n.Name, short(hash), err)
	}
	return h, nil
}

func short(h string) string {
	if len(h) > 12 {
		return h[:12] + "…"
	}
	return h
}
