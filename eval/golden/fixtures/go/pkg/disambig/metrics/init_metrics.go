package metrics

// init registers transaction-pool metrics (GT-GO-05).
func init() {
	RegisterMetric("txpool.pending", 0)
	RegisterMetric("txpool.queued", 0)
}
