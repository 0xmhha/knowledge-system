// Package lspbridge re-exports the JSON-RPC 2.0 stdio LSP client and lazy LRU
// multi-language LSP session router from
// github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge for backward
// compatibility with internal callers.
package lspbridge

import (
	"bufio"
	"context"
	"io"

	pkglsp "github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
)

// DefaultMaxSessions limits concurrent live LSP server processes held open
// by the lazy LRU Router.
const DefaultMaxSessions = pkglsp.DefaultMaxSessions

var (
	// ErrClientClosed is returned when operations are attempted on a closed LSP client.
	ErrClientClosed = pkglsp.ErrClientClosed

	// ErrServerUnavailable is returned when no LSP binary is configured or
	// installed in PATH for the requested language (graceful degradation).
	ErrServerUnavailable = pkglsp.ErrServerUnavailable
)

// Type aliases for pkg/frontend/lspbridge structures.
type (
	Position         = pkglsp.Position
	Range            = pkglsp.Range
	Location         = pkglsp.Location
	DocumentSymbol   = pkglsp.DocumentSymbol
	InitializeResult = pkglsp.InitializeResult
	Client           = pkglsp.Client
	ServerSpec       = pkglsp.ServerSpec
	BinaryCommand    = pkglsp.BinaryCommand
	RouterOptions    = pkglsp.RouterOptions
	Router           = pkglsp.Router
)

// StartProcessClient spawns binary with args in workDir and attaches a JSON-RPC
// 2.0 LSP Client to its stdin/stdout pipes.
func StartProcessClient(ctx context.Context, binary string, args []string, workDir string, env []string) (*Client, error) {
	return pkglsp.StartProcessClient(ctx, binary, args, workDir, env)
}

// NewPipeClient attaches an LSP Client to an existing stdin/stdout pair.
func NewPipeClient(writer io.WriteCloser, reader io.ReadCloser) *Client {
	return pkglsp.NewPipeClient(writer, reader)
}

// EncodeFrame wraps a JSON-RPC payload with the standard LSP `Content-Length` header.
func EncodeFrame(payload []byte) []byte {
	return pkglsp.EncodeFrame(payload)
}

// ReadFrame reads a single `Content-Length: N\r\n\r\n` framed JSON-RPC payload.
func ReadFrame(r *bufio.Reader) ([]byte, error) {
	return pkglsp.ReadFrame(r)
}

// PathToURI converts a filesystem path to a `file://` URI.
func PathToURI(path string) string {
	return pkglsp.PathToURI(path)
}

// URIToPath converts a `file://` URI back into a local filesystem path.
func URIToPath(rawURI string) string {
	return pkglsp.URIToPath(rawURI)
}

// DefaultServerSpecs returns standard LSP server binary candidates for
// TypeScript/JavaScript, Python, Rust, C/C++, and Java.
func DefaultServerSpecs() map[string]ServerSpec {
	return pkglsp.DefaultServerSpecs()
}

// NewRouter constructs a lazy LRU LSP Router.
func NewRouter(opts RouterOptions) *Router {
	return pkglsp.NewRouter(opts)
}
