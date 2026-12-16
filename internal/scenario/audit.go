package scenario

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/bsv-blockchain/chaos-test/internal/audit"
	"github.com/bsv-blockchain/chaos-test/internal/walletsvc"
)

// auditNodes resolves `nodes` (roles or names; default the whole inventory, SV nodes
// included) to RPC clients for the audit package. A name that is not a node is an error, not
// skipped: a typo must not quietly shrink what the audit compares. A node named twice (a role
// and its node's name, say) is audited once: a node agrees with itself, so a second copy would
// make an audit of one node look like a comparison.
func (x *executor) auditNodes(w map[string]any) ([]audit.Node, error) {
	var out []audit.Node
	seen := map[string]bool{}
	for _, name := range nodes(x, w, "nodes") {
		if seen[name] {
			continue
		}
		seen[name] = true
		n, err := x.rpcNode(name)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// rpcNode resolves a node name to its JSON-RPC client. The fleet holds one for every
// inventory node, SV nodes included: both speak the same wire format.
func (x *executor) rpcNode(name string) (audit.Node, error) {
	if rpc := x.e.d.Fleet.RPC(name); rpc != nil {
		return audit.Node{Name: name, RPC: rpc}, nil
	}
	return audit.Node{}, fmt.Errorf("%q is not a node in the inventory", name)
}

// defaultNode is the node a check reads when the scenario names none: role A when the
// scenario defines it, otherwise the inventory's first teranode.
func (x *executor) defaultNode() string {
	x.r.mu.Lock()
	n, ok := x.r.Roles["A"]
	x.r.mu.Unlock()
	if ok {
		return n
	}
	for _, n := range x.e.d.Inventory.Nodes {
		if !x.e.d.Fleet.IsSV(n.Name) {
			return n.Name
		}
	}
	return ""
}

// txSet is what auditTxs found besides the transactions themselves.
type txSet struct {
	// evicted is how many auditable rows the tracker's cap dropped, when that may have cut
	// into the audited set (no `since`).
	evicted int
	// failed is how many rows in the window were skipped as failed sends.
	failed int
}

// auditTxs collects the transactions proof_audit checks: `txids`, or with `source: wallet`
// the wallet tracker's rows sent through the broadcaster and created at or after `since`, each
// once. Only rows the harness sent through arcade count: rows with no target come from the
// wallet's ListActions sweep (a wallet_topup's funding tx, say), never went through arcade,
// and carry the sweep's time as CreatedAt, so `since` cannot place them. A send the wallet
// reports failed was never broadcast, so it is skipped (and counted) unless arcade has
// reported it mined anyway.
//
// The tracker keeps a bounded number of rows. With a `since`, an auditable row created at or
// after it having been dropped is an error, as the window asked for can no longer be audited
// whole; without one, the drop is reported. The rows and the drop count are read under one
// lock, and the times compared in whole seconds, as CreatedAt and `since` are.
func (x *executor) auditTxs(w map[string]any) (txs []audit.Tx, set txSet, err error) {
	at := map[string]int{}
	add := func(t audit.Tx) {
		if i, ok := at[t.ID]; ok {
			if txs[i].Submitted.IsZero() {
				txs[i].Submitted = t.Submitted
			}
			return
		}
		at[t.ID] = len(txs)
		txs = append(txs, t)
	}
	for _, id := range stringList(w["txids"]) {
		add(audit.Tx{ID: id})
	}
	if str(w, "source") != "wallet" {
		txs, err = nonEmpty(txs, w)
		return txs, set, err
	}
	var since time.Time
	if s := str(w, "since"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, set, fmt.Errorf("bad since: %w", err)
		}
		since = t.Truncate(time.Second)
	}
	rows, n, newest, err := x.e.d.API.WalletSnapshot()
	if err != nil {
		return nil, set, err
	}
	if n > 0 && since.IsZero() {
		set.evicted = n
	} else if n > 0 && !newest.Before(since) {
		return nil, set, fmt.Errorf("the wallet tracker dropped %d row(s) sent through arcade, the newest created %s, at or after since %s: raise its cap or audit a shorter window",
			n, newest.UTC().Format(time.RFC3339), str(w, "since"))
	}
	for _, r := range rows {
		// An all-zero txid is a send that produced no transaction, not one to audit.
		if strings.Trim(r.TxID, "0") == "" || r.Target != walletsvc.TargetArcade {
			continue
		}
		created, err := time.Parse(time.RFC3339, r.CreatedAt)
		if err == nil && created.Before(since) {
			continue
		}
		if !walletsvc.Auditable(r) {
			set.failed++
			continue
		}
		add(audit.Tx{ID: r.TxID, Submitted: created})
	}
	txs, err = nonEmpty(txs, w)
	return txs, set, err
}

// nonEmpty fails an audit with nothing to check, which would otherwise report mismatched=0
// and pass an assertion on it without auditing anything (a `txids` that resolved to nothing,
// say).
func nonEmpty(txs []audit.Tx, w map[string]any) ([]audit.Tx, error) {
	if len(txs) == 0 {
		return nil, fmt.Errorf("no transactions to audit (txids %v, source %q, since %q)", w["txids"], str(w, "source"), str(w, "since"))
	}
	return txs, nil
}

// report turns an audit report into a step output map, so its fields can be asserted on
// (${audit.divergences}) and land in the run record.
func report(r any, summary string) (map[string]any, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	out["summary"] = summary
	return out, nil
}
