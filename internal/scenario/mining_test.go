package scenario

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTargetFromBits(t *testing.T) {
	got, err := targetFromBits("1d00ffff")
	require.NoError(t, err)
	want := new(big.Int).Lsh(big.NewInt(0xffff), 208)
	require.Equal(t, 0, got.Cmp(want), "mainnet genesis target")
}

// The grinder must find both a header that meets the regtest target and one that misses it,
// since external_mine's badNonce mode submits the latter.
func TestGrindMeetsAndMissesTarget(t *testing.T) {
	coinbase := "01000000010000000000000000000000000000000000000000000000000000000000000000ffffffff0100ffffffff0100000000000000000000000000"
	prev := strings.Repeat("00", 32)
	hdr, err := candidateHeader(0x20000000, prev, coinbase, []string{strings.Repeat("11", 32)}, 1700000000, "207fffff")
	require.NoError(t, err)
	require.Len(t, hdr, 76)
	target, err := targetFromBits("207fffff")
	require.NoError(t, err)

	for _, want := range []bool{true, false} {
		_, hash, err := grind(context.Background(), hdr, target, want)
		require.NoError(t, err)
		h, ok := new(big.Int).SetString(hash, 16)
		require.True(t, ok)
		require.Equal(t, want, h.Cmp(target) <= 0, "want meets=%v, hash %s", want, hash)
	}
}
