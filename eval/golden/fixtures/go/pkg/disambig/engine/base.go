// Package engine implements transaction execution primitives.
package engine

import "errors"

// BaseExecutor handles baseline transaction validation and state application.
type BaseExecutor struct {
	Applied int
}

// Apply executes a single transaction payload against the base state.
func (b *BaseExecutor) Apply(tx []byte) error {
	if len(tx) == 0 {
		return errors.New("empty transaction")
	}
	b.Applied++
	return nil
}
