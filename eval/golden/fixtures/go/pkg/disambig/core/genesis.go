// Package core provides chain genesis initialization types.
package core

// Genesis describes the initial chain state configuration.
type Genesis struct {
	ChainID uint64
	Extra   string
}

// SetupGenesisBlock constructs and initializes the package-level Genesis block.
func SetupGenesisBlock(chainID uint64) *Genesis {
	return &Genesis{
		ChainID: chainID,
		Extra:   "genesis",
	}
}
