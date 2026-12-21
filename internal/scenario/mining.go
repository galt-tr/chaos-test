package scenario

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"

	"github.com/bsv-blockchain/bsv-regtest/teranode"
)

// externalMine mines one block the way an external miner does, through block assembly's
// public mining API rather than `generate`:
//
//	with: { node: A, mode: valid|badNonce|stale|duplicate, staleBy: B }
//
// getminingcandidate (with the candidate's own coinbase) -> merkle root from the coinbase and
// merkleProof -> grind a nonce against nBits -> submitminingsolution. Modes:
//   - valid: submit a solution that meets the target; it must be accepted.
//   - badNonce: submit a nonce whose header misses the target; it must be refused.
//   - stale: after taking the candidate, `staleBy` mines a block (default: node itself), then the
//     solution is submitted. Its parent is no longer the tip, but it is still a valid block: teranode
//     accepts it as a competing sibling (staleBlock is the block that moved the tip).
//   - duplicate: submit a valid solution twice; the second must be refused.
//
// The action does not judge: it returns { accepted, error, ... } (and secondAccepted/secondError
// for duplicate) for expr checks, and fails only when the node cannot be asked at all.
func (x *executor) externalMine(ctx context.Context, w map[string]any) (any, error) {
	node := x.node(str(w, "node"))
	client := x.e.d.Fleet.RPC(node)
	if client == nil {
		return nil, fmt.Errorf("external_mine: no RPC client for node %q", node)
	}
	mode := str(w, "mode")
	if mode == "" {
		mode = "valid"
	}

	var cand struct {
		ID          string   `json:"id"`
		PrevHash    string   `json:"prevhash"`
		Version     uint32   `json:"version"`
		NBits       string   `json:"nBits"`
		Time        uint32   `json:"time"`
		Height      uint32   `json:"height"`
		NumTx       uint32   `json:"num_tx"`
		MerkleProof []string `json:"merkleProof"`
		Coinbase    string   `json:"coinbase"`
		CoinbaseVal uint64   `json:"coinbaseValue"`
	}
	if err := client.Call(ctx, "getminingcandidate", []any{true}, &cand); err != nil {
		return nil, fmt.Errorf("getminingcandidate: %w", err)
	}

	header, err := candidateHeader(cand.Version, cand.PrevHash, cand.Coinbase, cand.MerkleProof, cand.Time, cand.NBits)
	if err != nil {
		return nil, err
	}
	target, err := targetFromBits(cand.NBits)
	if err != nil {
		return nil, err
	}
	nonce, hash, err := grind(ctx, header, target, mode != "badNonce")
	if err != nil {
		return nil, err
	}

	out := map[string]any{"node": node, "mode": mode, "id": cand.ID, "height": cand.Height, "numTx": cand.NumTx,
		"hash": hash, "nonce": nonce, "prevhash": cand.PrevHash}

	if mode == "stale" {
		by := x.node(str(w, "staleBy"))
		if by == "" {
			by = node
		}
		hashes, err := x.e.d.Fleet.RPC(by).Generate(ctx, 1)
		if err != nil {
			return nil, fmt.Errorf("stale: %s could not mine: %w", by, err)
		}
		out["staleBlock"] = hashes
	}

	solution := map[string]any{"id": cand.ID, "nonce": nonce, "coinbase": cand.Coinbase, "time": cand.Time, "version": cand.Version}
	accepted, msg := submitSolution(ctx, client, solution)
	out["accepted"], out["error"] = accepted, msg
	if mode == "duplicate" {
		accepted2, msg2 := submitSolution(ctx, client, solution)
		out["secondAccepted"], out["secondError"] = accepted2, msg2
	}
	return out, nil
}

func submitSolution(ctx context.Context, client *teranode.RPCClient, solution map[string]any) (bool, string) {
	var ok any
	if err := client.Call(ctx, "submitminingsolution", []any{solution}, &ok); err != nil {
		return false, err.Error()
	}
	return true, ""
}

// candidateHeader builds the 76-byte header prefix (everything but the nonce).
func candidateHeader(version uint32, prevHash, coinbaseHex string, proof []string, t uint32, nBits string) ([]byte, error) {
	if coinbaseHex == "" {
		return nil, errors.New("candidate has no coinbase (getminingcandidate true)")
	}
	coinbase, err := hex.DecodeString(coinbaseHex)
	if err != nil {
		return nil, fmt.Errorf("coinbase: %w", err)
	}
	root := dsha(coinbase)
	for _, p := range proof {
		h, err := internalHash(p)
		if err != nil {
			return nil, fmt.Errorf("merkleProof: %w", err)
		}
		root = dsha(append(root[:], h[:]...))
	}
	prev, err := internalHash(prevHash)
	if err != nil {
		return nil, fmt.Errorf("prevhash: %w", err)
	}
	bits, err := strconv.ParseUint(nBits, 16, 32)
	if err != nil {
		return nil, fmt.Errorf("nBits %q: %w", nBits, err)
	}
	h := make([]byte, 0, 80)
	h = binary.LittleEndian.AppendUint32(h, version)
	h = append(h, prev[:]...)
	h = append(h, root[:]...)
	h = binary.LittleEndian.AppendUint32(h, t)
	h = binary.LittleEndian.AppendUint32(h, uint32(bits))
	return h, nil
}

// grind finds a nonce whose header hash meets the target (want true) or misses it (want false),
// returning the nonce and the block hash in display order.
func grind(ctx context.Context, prefix []byte, target *big.Int, want bool) (uint32, string, error) {
	hdr := make([]byte, 80)
	copy(hdr, prefix)
	for nonce := uint32(0); ; nonce++ {
		if nonce&0xffff == 0 && ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		binary.LittleEndian.PutUint32(hdr[76:], nonce)
		sum := dsha(hdr)
		display := reversed(sum[:])
		if (new(big.Int).SetBytes(display).Cmp(target) <= 0) == want {
			return nonce, hex.EncodeToString(display), nil
		}
		if nonce == ^uint32(0) {
			return 0, "", errors.New("nonce space exhausted (difficulty too high for an in-process miner)")
		}
	}
}

// targetFromBits expands compact nBits ("207fffff") into the 256-bit target.
func targetFromBits(nBits string) (*big.Int, error) {
	bits, err := strconv.ParseUint(nBits, 16, 32)
	if err != nil {
		return nil, fmt.Errorf("nBits %q: %w", nBits, err)
	}
	exp := uint(bits >> 24)
	mant := new(big.Int).SetUint64(bits & 0x007fffff)
	if exp <= 3 {
		return mant.Rsh(mant, 8*(3-exp)), nil
	}
	return mant.Lsh(mant, 8*(exp-3)), nil
}

func dsha(b []byte) [32]byte {
	first := sha256.Sum256(b)
	return sha256.Sum256(first[:])
}

// internalHash turns a display-order hex hash into internal byte order.
func internalHash(s string) ([32]byte, error) {
	var out [32]byte
	b, err := hex.DecodeString(s)
	if err != nil {
		return out, err
	}
	if len(b) != 32 {
		return out, fmt.Errorf("hash %q is %d bytes, want 32", s, len(b))
	}
	copy(out[:], reversed(b))
	return out, nil
}

func reversed(b []byte) []byte {
	out := make([]byte, len(b))
	for i := range b {
		out[i] = b[len(b)-1-i]
	}
	return out
}
