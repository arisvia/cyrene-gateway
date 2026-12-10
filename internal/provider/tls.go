package provider

// TLS curve configuration for outbound upstream connections.
//
// Go's default ClientHello advertises the X25519MLKEM768 post-quantum hybrid
// first. Some middleboxes — DPI appliances, corporate TLS terminators, and the
// TUN-based fake-IP proxies common on developer machines — cannot parse the
// hybrid key share and reset the connection instead of failing it cleanly, so
// the handshake dies with ECONNRESET or a bare EOF and the request looks like a
// flaky upstream rather than a network policy.
//
// Restricting the offered groups to classical curves costs nothing in practice:
// no upstream provider requires a PQ hybrid, and the negotiation still picks the
// strongest mutually supported group. The default order puts X25519 first
// because it is the fastest and universally supported, then P-256 and P-384 for
// the handful of endpoints that only accept NIST curves.
//
// CYRENE_TLS_ECDH_CURVES overrides the list for networks with the opposite
// problem. An unparseable value is ignored rather than fatal: a typo must not
// take every upstream offline.

import (
	"crypto/fips140"
	"crypto/tls"
	"os"
	"slices"
	"strings"
)

// tlsCurveEnvVar names the override. The spelling matches the other CYRENE_*
// settings and the equivalent 9router knob, so an operator moving between the
// two does not have to relearn it.
const tlsCurveEnvVar = "CYRENE_TLS_ECDH_CURVES"

// defaultTLSCurves is the set of key-exchange groups offered to upstreams.
//
// Order here does not express a preference: crypto/tls filters its own fixed
// preference order by membership, so the ClientHello is identical whatever order
// this slice is written in, and the server picks the group (RFC 8446 §4.2.8).
// The slice is only a filter, which is why the env override cannot be used to
// "prefer" a weaker curve.
var defaultTLSCurves = []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}

// curveNames maps the accepted spellings onto curve ids. Both the Go constant
// names and the IANA-ish short names are accepted because operators copy the
// former from Go docs and the latter from proxy software.
var curveNames = map[string]tls.CurveID{
	"x25519":     tls.X25519,
	"p-256":      tls.CurveP256,
	"p256":       tls.CurveP256,
	"prime256v1": tls.CurveP256,
	"secp256r1":  tls.CurveP256,
	"p-384":      tls.CurveP384,
	"p384":       tls.CurveP384,
	"secp384r1":  tls.CurveP384,
	"p-521":      tls.CurveP521,
	"p521":       tls.CurveP521,
	"secp521r1":  tls.CurveP521,
}

// tlsCurvePreferences resolves the offered curve list.
//
// A partially-valid override is applied as far as it parses rather than
// discarded wholesale: an operator who writes "x25519,p-256,typo" wants the
// first two, and silently falling back to the default would reintroduce the
// exact middlebox problem they were trying to solve. Only an override that
// yields no usable entry at all falls back, because an empty list makes Go use
// its own defaults — which is the same as not setting the knob.
func tlsCurvePreferences() []tls.CurveID {
	raw := strings.TrimSpace(os.Getenv(tlsCurveEnvVar))
	if raw == "" {
		// Cloned: tls.Config.CurvePreferences is an exported writable field and
		// Config.Clone() aliases the slice, so handing out the package-level
		// array would let one caller's in-place edit reach the base transport and
		// every proxy clone.
		return slices.Clone(defaultTLSCurves)
	}
	var out []tls.CurveID
	seen := make(map[tls.CurveID]bool)
	for _, part := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		id, ok := curveNames[name]
		if !ok {
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		return slices.Clone(defaultTLSCurves)
	}
	return ensureFIPSUsable(out)
}

// ensureFIPSUsable appends a NIST curve when the requested list would be
// unusable under FIPS.
//
// crypto/tls drops X25519 in FIPS mode regardless of CurvePreferences, so a list
// of only X25519 makes every outbound handshake fail with "no supported key
// exchange methods" — and that failure is indistinguishable from the flaky
// upstream this feature exists to fix. Adding P-256 keeps the request working
// without silently reverting to the full default set.
func ensureFIPSUsable(curves []tls.CurveID) []tls.CurveID {
	if !fips140.Enabled() {
		return curves
	}
	for _, c := range curves {
		if c != tls.X25519 {
			return curves
		}
	}
	return append(curves, tls.CurveP256)
}

// tlsClientConfig builds the TLS config for an upstream transport. Curves are
// the only thing set: MinVersion and cipher suites are left to Go, whose
// defaults are stricter and better maintained than anything pinned here.
func tlsClientConfig() *tls.Config {
	return &tls.Config{CurvePreferences: tlsCurvePreferences()}
}
