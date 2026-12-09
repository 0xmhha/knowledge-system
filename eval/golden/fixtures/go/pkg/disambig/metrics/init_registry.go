package metrics

// init registers peer-to-peer network metrics (GT-GO-05 distractor init).
func init() {
	RegisterMetric("p2p.peers", 0)
	RegisterMetric("p2p.inbound", 0)
}
