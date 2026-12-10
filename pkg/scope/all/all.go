// Package all aggregates and registers all built-in Pure-Go BuildScope
// Extractors into an SPI Registry while keeping downstream fan-out bounded.
package all

import (
	"github.com/0xmhha/knowledge-system/pkg/scope/cc"
	"github.com/0xmhha/knowledge-system/pkg/scope/golang"
	"github.com/0xmhha/knowledge-system/pkg/scope/java"
	"github.com/0xmhha/knowledge-system/pkg/scope/python"
	"github.com/0xmhha/knowledge-system/pkg/scope/rust"
	"github.com/0xmhha/knowledge-system/pkg/scope/typescript"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// Extractors returns a fresh slice containing all 6 built-in ScopeExtractors:
// golang, typescript, python, rust, java, and cc.
func Extractors() []spi.ScopeExtractor {
	return []spi.ScopeExtractor{
		golang.NewExtractor(),
		typescript.NewExtractor(),
		python.NewExtractor(),
		rust.NewExtractor(),
		java.NewExtractor(),
		cc.NewExtractor(),
	}
}

// RegisterAll registers all 6 built-in ScopeExtractors with reg.
func RegisterAll(reg *spi.Registry) {
	if reg == nil {
		return
	}
	for _, ext := range Extractors() {
		reg.RegisterScopeExtractor(ext)
	}
}
