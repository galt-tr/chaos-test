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
// skipped: a typo must not quietly shrink what the audit compares.
func (x *executor) auditNodes(w map[string]any) ([]audit.Node, error) {
	var out []audit.Node
	for _, name := range nodes(x, w, "nodes") {
		n, err := x.rpcNode(name)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// rpcNode resolves a node name to its JSON-RPC client: an SV node's or a teranode's.
func (x *executor) rpcNode(name string) (audit.Node, error) {
	f := x.e.d.Fleet
	if sv := f.SV(name); sv != nil {
		return audit.Node{Name: name, RPC: sv.RPCClient}, nil
	}
	if rpc := f.RPC(name); rpc != nil {
		return audit.Node{Name: name, RPC: rpc}, nil
	}
	return audit.Node{}, fmt.Errorf("%q is not a node with RPC in the inventory", name)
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
		if !x.e.d.Fleet.IsSV(n.Name) && x.e.d.Fleet.RPC(n.Name) != nil {
			return n.Name
		}
	}
	return ""
}

// auditTxs collects the transactions proof_audit checks: `txids`, or with `source: wallet`
// the wallet tracker's rows sent through the broadcaster and created at or after `since`.
// Only rows the harness sent through arcade count: rows with no target come from the wallet's
// ListActions sweep (a wallet_topup's funding tx, say), never went through arcade, and carry
// the sweep's time as CreatedAt, so `since` cannot place them.
func (x *executor) auditTxs(w map[string]any) ([]audit.Tx, error) {
	var txs []audit.Tx
	for _, id := range stringList(w["txids"]) {
		txs = append(txs, audit.Tx{ID: id})
	}
	if str(w, "source") != "wallet" {
		return nonEmpty(txs, w)
	}
	var since time.Time
	if s := str(w, "since"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, fmt.Errorf("bad since: %w", err)
		}
		since = t
	}
	rows, err := x.e.d.API.WalletRows()
	if err != nil {
		return nil, err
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
		txs = append(txs, audit.Tx{ID: r.TxID, Submitted: created})
	}
	return nonEmpty(txs, w)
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
