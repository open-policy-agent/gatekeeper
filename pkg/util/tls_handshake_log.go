package util

import (
	"bytes"
	"io"
	"log"
	"sync"
)

// Benign TLS handshake EOF noise comes from infrastructure TCP probes
// (load balancer / CNI health checks) that dial the webhook port and
// disconnect without completing a TLS handshake. Go's net/http logs:
//
//	http: TLS handshake error from <addr>: EOF
//
// controller-runtime's webhook server builds an http.Server without
// ErrorLog (see sigs.k8s.io/controller-runtime/pkg/internal/httpserver),
// so those lines go through the process-wide standard library logger.
// See https://github.com/golang/go/issues/26918 and
// https://github.com/open-policy-agent/gatekeeper/issues/2142.
var (
	tlsHandshakeEOFNeedle = []byte("http: TLS handshake error from")
	tlsHandshakeEOFSuffix = []byte(": EOF")

	filterOnce sync.Once
)

type tlsHandshakeEOFFilter struct {
	out io.Writer
}

// NewTLSHandshakeEOFFilter returns a writer that drops benign TLS handshake
// EOF lines and forwards all other output unchanged.
func NewTLSHandshakeEOFFilter(out io.Writer) io.Writer {
	if out == nil {
		out = io.Discard
	}
	return &tlsHandshakeEOFFilter{out: out}
}

func (f *tlsHandshakeEOFFilter) Write(p []byte) (int, error) {
	if isBenignTLSHandshakeEOF(p) {
		// Contract of log.Logger: report the full write as accepted even when
		// the line is intentionally dropped.
		return len(p), nil
	}
	return f.out.Write(p)
}

func isBenignTLSHandshakeEOF(p []byte) bool {
	// stdlib formats: "http: TLS handshake error from %s: %v\n"
	// When written via the default logger, a date/time prefix may be present.
	if !bytes.Contains(p, tlsHandshakeEOFNeedle) {
		return false
	}
	s := bytes.TrimRight(p, "\r\n")
	return bytes.HasSuffix(s, tlsHandshakeEOFSuffix)
}

// FilterBenignTLSHandshakeErrors installs a narrow filter on the standard
// library logger used by http.Server when ErrorLog is unset. Only TLS
// handshake errors whose reported cause is exactly EOF are suppressed;
// bad certificate, connection reset, unsupported protocol, and unrelated
// stdlib log lines continue to be emitted. Safe to call more than once.
func FilterBenignTLSHandshakeErrors() {
	filterOnce.Do(func() {
		log.SetOutput(NewTLSHandshakeEOFFilter(log.Writer()))
	})
}
