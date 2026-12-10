// Package rpcplugin implements the CKS-EXT-1 out-of-process stdio JSON-RPC 2.0
// protocol for running untrusted knowledge extensions in isolated child
// processes without database credentials or write privileges.
package rpcplugin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	// MaxFrameBytes is the strict 8 MiB NDJSON line limit enforced before
	// allocating unbounded message buffers.
	MaxFrameBytes = 8 << 20

	// JSONRPCVersion identifies JSON-RPC 2.0 frames.
	JSONRPCVersion = "2.0"
)

// Standard JSON-RPC 2.0 and CKS-EXT-1 application error codes.
const (
	CodeParseError          = -32700
	CodeInvalidRequest      = -32600
	CodeMethodNotFound      = -32601
	CodeInvalidParams       = -32602
	CodeInternalError       = -32603
	CodeProposalQuarantined = -32001
	CodeProposalRejected    = -32002
)

// Host JSON-RPC 2.0 methods exposed to out-of-process plugins (strictly
// read-only queries + quarantined proposal submission).
const (
	MethodHandshake            = "cks.ext.handshake"
	MethodHostGetStatus        = "cks.host.get_status"
	MethodHostLocateSymbols    = "cks.host.locate_symbols"
	MethodHostSearchVector     = "cks.host.search_vector"
	MethodHostListPending      = "cks.host.list_pending"
	MethodHostListConcepts     = "cks.host.list_concepts"
	MethodHostProposeDecision  = "cks.host.propose_decision"
	MethodHostProposeAssertion = "cks.host.propose_assertion"
)

// Plugin JSON-RPC 2.0 methods invoked by the CKS host on extractor plugins.
const (
	MethodPluginManifest = "ext.manifest"
	MethodPluginExtract  = "ext.extract"
	MethodPluginShutdown = "ext.shutdown"
)

// ErrFrameTooLarge is returned when an incoming or outgoing NDJSON frame
// exceeds MaxFrameBytes.
var ErrFrameTooLarge = errors.New("rpcplugin: frame exceeds max size")

// Request represents a JSON-RPC 2.0 request frame.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response represents a JSON-RPC 2.0 response frame.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError carries a structured JSON-RPC 2.0 error payload.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// Error implements the error interface.
func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
}

// ReadMessage reads a single bounded NDJSON frame from r, rejecting lines that
// exceed maxBytes (defaulting to MaxFrameBytes) before allocating beyond the cap.
func ReadMessage(r *bufio.Reader, maxBytes int) ([]byte, error) {
	if r == nil {
		return nil, errors.New("rpcplugin: reader is nil")
	}
	if maxBytes <= 0 {
		maxBytes = MaxFrameBytes
	}

	for {
		var line []byte
		for {
			frag, err := r.ReadSlice('\n')
			if len(line)+len(frag) > maxBytes {
				return nil, fmt.Errorf("%w: limit %d bytes", ErrFrameTooLarge, maxBytes)
			}
			if len(frag) > 0 {
				line = append(line, frag...)
			}
			if err == nil {
				break
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if errors.Is(err, io.EOF) {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) == 0 {
					return nil, io.EOF
				}
				return trimmed, nil
			}
			return nil, err
		}

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		return trimmed, nil
	}
}

// WriteMessage serializes v as a single NDJSON line bounded by MaxFrameBytes.
func WriteMessage(w io.Writer, v any) error {
	return WriteMessageWithLimit(w, v, MaxFrameBytes)
}

// WriteMessageWithLimit serializes v as a single NDJSON line bounded by maxBytes.
func WriteMessageWithLimit(w io.Writer, v any, maxBytes int) error {
	if w == nil {
		return errors.New("rpcplugin: writer is nil")
	}
	if maxBytes <= 0 {
		maxBytes = MaxFrameBytes
	}
	payload, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("rpcplugin: marshal frame: %w", err)
	}
	if len(payload)+1 > maxBytes {
		return fmt.Errorf("%w: outgoing frame %d exceeds limit %d bytes", ErrFrameTooLarge, len(payload)+1, maxBytes)
	}
	frame := make([]byte, len(payload)+1)
	copy(frame, payload)
	frame[len(payload)] = '\n'
	_, err = w.Write(frame)
	return err
}
