// Package metrics registers runtime metrics across multiple init() files.
package metrics

var registered = map[string]int64{}

// RegisterMetric records an initial metric gauge value by dotted name.
func RegisterMetric(name string, initial int64) {
	registered[name] = initial
}

// Snapshot returns a copy of all registered metric names and values.
func Snapshot() map[string]int64 {
	out := make(map[string]int64, len(registered))
	for k, v := range registered {
		out[k] = v
	}
	return out
}
