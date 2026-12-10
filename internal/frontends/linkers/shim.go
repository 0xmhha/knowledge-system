// Package linkers re-exports the cross-language linkers (Proto/gRPC,
// Solidity ABI, and CGo FFI) and Protobuf/Solidity frontends from
// github.com/0xmhha/knowledge-system/pkg/frontend/linkers for backward
// compatibility with internal callers.
package linkers

import (
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	pkglinkers "github.com/0xmhha/knowledge-system/pkg/frontend/linkers"
)

// Type aliases re-exported from pkg/frontend/linkers.
type (
	CGoOption         = pkglinkers.CGoOption
	CGoFFILinker      = pkglinkers.CGoFFILinker
	CGoCallSite       = pkglinkers.CGoCallSite
	ProtoGRPCLinker   = pkglinkers.ProtoGRPCLinker
	ProtoFrontend     = pkglinkers.ProtoFrontend
	SolidityABILinker = pkglinkers.SolidityABILinker
	SolidityFrontend  = pkglinkers.SolidityFrontend
)

// WithCGoWorkspaceRoot configures the root directory used to resolve CGo headers.
func WithCGoWorkspaceRoot(root string) CGoOption {
	return pkglinkers.WithCGoWorkspaceRoot(root)
}

// NewCGoFFILinker returns a CGo FFI CrossLangLinker.
func NewCGoFFILinker(opts ...CGoOption) *CGoFFILinker {
	return pkglinkers.NewCGoFFILinker(opts...)
}

// ExtractCGoCallsFromSource parses CGo preamble and C.* call sites from Go source.
func ExtractCGoCallsFromSource(src []byte) ([]CGoCallSite, error) {
	return pkglinkers.ExtractCGoCallsFromSource(src)
}

// NewProtoGRPCLinker returns a Protobuf/gRPC CrossLangLinker.
func NewProtoGRPCLinker() *ProtoGRPCLinker {
	return pkglinkers.NewProtoGRPCLinker()
}

// NewProtoFrontend returns a Protobuf LanguageFrontend.
func NewProtoFrontend() *ProtoFrontend {
	return pkglinkers.NewProtoFrontend()
}

// ParseProto parses a .proto file into a FastUnit.
func ParseProto(sf spi.ScopedFile, content []byte) spi.FastUnit {
	return pkglinkers.ParseProto(sf, content)
}

// NewSolidityABILinker returns a Solidity ABI CrossLangLinker.
func NewSolidityABILinker() *SolidityABILinker {
	return pkglinkers.NewSolidityABILinker()
}

// NewSolidityFrontend returns a Solidity LanguageFrontend.
func NewSolidityFrontend() *SolidityFrontend {
	return pkglinkers.NewSolidityFrontend()
}

// ParseSolidity parses a .sol file into a FastUnit.
func ParseSolidity(sf spi.ScopedFile, content []byte) spi.FastUnit {
	return pkglinkers.ParseSolidity(sf, content)
}
