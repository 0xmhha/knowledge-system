package server

import (
	"net/http"

	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
)

// loopbackHostOnly delegates loopback Host, Origin, and browser-hardening
// security header enforcement to pkg/security/httpguard.WrapLocalServer.
func loopbackHostOnly(next http.Handler) http.Handler {
	return httpguard.WrapLocalServer(next)
}
