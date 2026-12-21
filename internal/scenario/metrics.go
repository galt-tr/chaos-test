package scenario

import (
	"bufio"
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// metricsPort is where a teranode serves Prometheus metrics (profilerAddr, PROFILE_PORT).
const metricsPort = "9091"

// metricSample is one series of a Prometheus text exposition.
type metricSample struct {
	name   string
	labels map[string]string
	value  float64
}

// parseMetrics reads the Prometheus text format, keeping the series named name (exactly).
func parseMetrics(text, name string) []metricSample {
	var out []metricSample
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || !strings.HasPrefix(line, name) {
			continue
		}
		rest := line[len(name):]
		labels := map[string]string{}
		switch {
		case strings.HasPrefix(rest, "{"):
			end := strings.LastIndex(rest, "}")
			if end < 0 {
				continue
			}
			labels = parseLabels(rest[1:end])
			rest = rest[end+1:]
		case strings.HasPrefix(rest, " "):
		default:
			continue // a longer name with this one as its prefix
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			continue
		}
		out = append(out, metricSample{name: name, labels: labels, value: v})
	}
	return out
}

// parseLabels reads `a="x",b="y"`; values may hold escaped quotes and commas.
func parseLabels(s string) map[string]string {
	out := map[string]string{}
	for len(s) > 0 {
		eq := strings.IndexByte(s, '=')
		if eq < 0 || eq+1 >= len(s) || s[eq+1] != '"' {
			return out
		}
		key := strings.TrimSpace(s[:eq])
		i := eq + 2
		var b strings.Builder
		for i < len(s) && s[i] != '"' {
			if s[i] == '\\' && i+1 < len(s) {
				i++
			}
			b.WriteByte(s[i])
			i++
		}
		out[key] = b.String()
		s = strings.TrimLeft(s[min(i+1, len(s)):], ", ")
	}
	return out
}

// metricSum adds the series whose labels include every pair in want. No matching series is 0:
// a labelled counter does not exist until its first increment.
func metricSum(samples []metricSample, want map[string]string) (float64, int) {
	sum, n := 0.0, 0
	for _, s := range samples {
		ok := true
		for k, v := range want {
			if s.labels[k] != v {
				ok = false
				break
			}
		}
		if ok {
			sum += s.value
			n++
		}
	}
	return sum, n
}

// labelsOf reads `labels: { reason: back_blocks }` from a step's with.
func labelsOf(w map[string]any) map[string]string {
	out := map[string]string{}
	if m, ok := w["labels"].(map[string]any); ok {
		for k, v := range m {
			out[k] = fmt.Sprint(v)
		}
	}
	return out
}

func describeLabels(l map[string]string) string {
	if len(l) == 0 {
		return ""
	}
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%q", k, l[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// readMetric scrapes a node's /metrics from inside its container and sums the named series.
func (x *executor) readMetric(ctx context.Context, node, name string, labels map[string]string) (float64, int, error) {
	cmd := []string{"sh", "-c", "curl -s -m 10 http://localhost:" + metricsPort + "/metrics | grep -F " + shellQuote(name) + " || true"}
	res, err := x.e.d.API.Exec(ctx, node, cmd)
	if err != nil {
		return 0, 0, err
	}
	sum, n := metricSum(parseMetrics(res.Output, name), labels)
	return sum, n, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// floatOf reads a number that may have come through ${...} as a string.
func floatOf(w map[string]any, k string) (float64, bool) {
	v, ok := w[k]
	if !ok || v == nil {
		return 0, false
	}
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(v)), 64)
	if err != nil || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}

// metricAction is the `metric` action: the current value of a metric on a node, kept with `as` so a
// later `metric` check can count from it (since: "${name.value}").
func (x *executor) metricAction(ctx context.Context, w map[string]any) (any, error) {
	node, name := x.node(str(w, "node")), str(w, "name")
	if name == "" {
		return nil, fmt.Errorf("metric: name is required")
	}
	labels := labelsOf(w)
	v, n, err := x.readMetric(ctx, node, name, labels)
	if err != nil {
		return nil, err
	}
	return map[string]any{"node": node, "name": name + describeLabels(labels), "value": strconv.FormatFloat(v, 'f', -1, 64), "series": n}, nil
}

// metricCheck is the `metric` check: the metric's rise since `since` (default 0) is at least `min`
// (default 1), polled until the timeout; with `max`, it waits the window and requires the rise to be
// at most max. With `atLeast`/`atMost` it compares the value itself, for a gauge.
func (x *executor) metricCheck(ctx context.Context, w map[string]any, window waitFn) (bool, string) {
	node, name := x.node(str(w, "node")), str(w, "name")
	labels := labelsOf(w)
	since, _ := floatOf(w, "since")
	read := func() (float64, string, error) {
		v, n, err := x.readMetric(ctx, node, name, labels)
		return v, fmt.Sprintf("%s %s%s = %g (%d series)", node, name, describeLabels(labels), v, n), err
	}
	if mx, ok := floatOf(w, "max"); ok {
		window()
		v, d, err := read()
		if err != nil {
			return false, err.Error()
		}
		return v-since <= mx, fmt.Sprintf("%s, rose %g since %g (allowed ≤ %g)", d, v-since, since, mx)
	}
	v, d, err := read()
	if err != nil {
		return false, err.Error()
	}
	if lo, ok := floatOf(w, "atLeast"); ok {
		return v >= lo, fmt.Sprintf("%s (want ≥ %g)", d, lo)
	}
	if hi, ok := floatOf(w, "atMost"); ok {
		return v <= hi, fmt.Sprintf("%s (want ≤ %g)", d, hi)
	}
	mn, ok := floatOf(w, "min")
	if !ok {
		mn = 1
	}
	return v-since >= mn, fmt.Sprintf("%s, rose %g since %g (want ≥ %g)", d, v-since, since, mn)
}

// waitFn waits out a no-more-than check's window.
type waitFn func()

// mempoolDiff is the `mempool_diff` check: the transactions in one node's mempool and not the
// other's, each way, are at most `max` (default 0). It is polled, so in-flight transactions settle.
func (x *executor) mempoolDiff(ctx context.Context, w map[string]any) (bool, string) {
	ns := nodes(x, w, "nodes")
	if len(ns) != 2 {
		return false, "mempool_diff needs nodes: [X, Y]"
	}
	f := x.e.d.Fleet
	a, err := f.RPC(ns[0]).GetRawMempool(ctx)
	if err != nil {
		return false, fmt.Sprintf("%s: %v", ns[0], err)
	}
	b, err := f.RPC(ns[1]).GetRawMempool(ctx)
	if err != nil {
		return false, fmt.Sprintf("%s: %v", ns[1], err)
	}
	onlyA, onlyB := setDiff(a, b), setDiff(b, a)
	mx := num(w, "max", 0)
	detail := fmt.Sprintf("%s holds %d, %s holds %d; only %s: %d%s, only %s: %d%s",
		ns[0], len(a), ns[1], len(b), ns[0], len(onlyA), sample(onlyA), ns[1], len(onlyB), sample(onlyB))
	return int64(len(onlyA)) <= mx && int64(len(onlyB)) <= mx, detail + fmt.Sprintf(" (allowed ≤ %d each)", mx)
}

func setDiff(a, b []string) []string {
	in := make(map[string]struct{}, len(b))
	for _, s := range b {
		in[s] = struct{}{}
	}
	var out []string
	for _, s := range a {
		if _, ok := in[s]; !ok {
			out = append(out, s)
		}
	}
	return out
}

func sample(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	n := min(len(ids), 3)
	s := make([]string, n)
	for i := range s {
		s[i] = short(ids[i])
	}
	return " [" + strings.Join(s, " ") + "]"
}
