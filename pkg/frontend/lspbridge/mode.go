package lspbridge

import (
	"fmt"
	"strings"
)

// Mode selects whether LSP enrichment may launch external language-server
// processes. The zero value is ModeOff, so a caller that does not choose a
// mode never starts a language server.
type Mode uint8

const (
	// ModeOff never launches a language server. Routers built for this mode
	// report ErrDisabled, and LSP-capable frontends stay on their Tier-A/AST
	// path exactly as they do when no server binary is installed.
	ModeOff Mode = iota
	// ModeOn launches installed language servers through the hardened launch
	// path (sanitized environment, private HOME, settings that turn off build
	// scripts, project imports and plugin loading).
	ModeOn
)

const (
	modeNameOff = "off"
	modeNameOn  = "on"
)

// ErrDisabled is returned by a Router built with NewDisabledRouter. It wraps
// ErrServerUnavailable so callers that degrade on a missing server degrade
// the same way when enrichment is turned off.
var ErrDisabled = fmt.Errorf("%w: lsp enrichment is off", ErrServerUnavailable)

// String returns the flag spelling of m ("off" or "on").
func (m Mode) String() string {
	switch m {
	case ModeOn:
		return modeNameOn
	case ModeOff:
		return modeNameOff
	default:
		return fmt.Sprintf("Mode(%d)", uint8(m))
	}
}

// MarshalText implements encoding.TextMarshaler with the flag spelling.
func (m Mode) MarshalText() ([]byte, error) {
	switch m {
	case ModeOff, ModeOn:
		return []byte(m.String()), nil
	default:
		return nil, fmt.Errorf("lspbridge: invalid lsp mode %d", uint8(m))
	}
}

// UnmarshalText implements encoding.TextUnmarshaler using ParseMode.
func (m *Mode) UnmarshalText(text []byte) error {
	parsed, err := ParseMode(string(text))
	if err != nil {
		return err
	}
	*m = parsed
	return nil
}

// ParseMode parses the flag spelling of a Mode. It accepts "off" and "on"
// (case-insensitive, surrounding space ignored) and rejects everything else,
// including the empty string, so a typo never silently enables LSP.
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case modeNameOff:
		return ModeOff, nil
	case modeNameOn:
		return ModeOn, nil
	default:
		return ModeOff, fmt.Errorf("lspbridge: invalid lsp mode %q (expected %s or %s)", s, modeNameOff, modeNameOn)
	}
}

// NewDisabledRouter returns a Router that never launches a language server:
// Session returns ErrDisabled and Available reports false for every language.
func NewDisabledRouter() *Router {
	r := NewRouter(RouterOptions{})
	r.disabled = true
	return r
}
