package engine

// FastExecutor embeds *BaseExecutor and inherits Apply as a promoted method.
type FastExecutor struct {
	*BaseExecutor
	BatchSize int
}

// NewFastExecutor constructs a FastExecutor backed by a BaseExecutor.
func NewFastExecutor() *FastExecutor {
	return &FastExecutor{
		BaseExecutor: &BaseExecutor{},
		BatchSize:    64,
	}
}

// RunBatch invokes the promoted Apply method on FastExecutor for each tx.
func RunBatch(fast *FastExecutor, txs [][]byte) error {
	for _, tx := range txs {
		if err := fast.Apply(tx); err != nil {
			return err
		}
	}
	return nil
}
