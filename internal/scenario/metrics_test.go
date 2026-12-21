package scenario

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A metric check sums the series of one exact name whose labels include the wanted pairs; a
// counter with no series yet reads 0, and a longer name sharing the prefix is not counted.
func TestMetricSum(t *testing.T) {
	text := `# HELP teranode_x_total x
# TYPE teranode_x_total counter
teranode_x_total{reason="back_blocks"} 2
teranode_x_total{reason="journal",node="a,\"b"} 3
teranode_x_total_other 100
teranode_y 1.5e+00
teranode_y_bucket{le="1"} 9
`
	tests := []struct {
		name   string
		metric string
		labels map[string]string
		want   float64
		series int
	}{
		{"all series", "teranode_x_total", nil, 5, 2},
		{"one label", "teranode_x_total", map[string]string{"reason": "back_blocks"}, 2, 1},
		{"escaped label value", "teranode_x_total", map[string]string{"node": `a,"b`}, 3, 1},
		{"no such series", "teranode_x_total", map[string]string{"reason": "memory"}, 0, 0},
		{"no labels", "teranode_y", nil, 1.5, 1},
		{"absent metric", "teranode_z", nil, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, n := metricSum(parseMetrics(text, tc.metric), tc.labels)
			require.InDelta(t, tc.want, got, 1e-9)
			require.Equal(t, tc.series, n)
		})
	}
}

// mempool_diff reports what each node holds that the other does not.
func TestSetDiff(t *testing.T) {
	require.Equal(t, []string{"a"}, setDiff([]string{"a", "b"}, []string{"b", "c"}))
	require.Empty(t, setDiff([]string{"b"}, []string{"b", "c"}))
}
