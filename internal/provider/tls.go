package provider

// TLS curve configuration for outbound upstream connections. Go's default ClientHello
// offers the X25519MLKEM768 PQ hybrid first; some middleboxes (DPI, TLS terminators, TUN
// fake-IP proxies) reset on the hybrid key share, so handshakes die as ECONNRESET/EOF and
// look like flaky upstreams. Classical curves cost nothing — no upstream requires PQ —
// with X25519 first (fastest, universal), then NIST P-256/P-384. CYRENE_TLS_ECDH_CURVES
// overrides the list (including PQ hybrids); unparseable values are logged and ignored,
// never fatal, so a typo cannot take every upstream offline.

import (
	"crypto/fips140"
	"crypto/tls"
	"log/slog"
	"os"
	"slices"
	"strings"
)

// tlsCurveEnvVar matches the other CYRENE_* settings, so operators need not relearn it.
const tlsCurveEnvVar = "CYRENE_TLS_ECDH_CURVES"

// defaultTLSCurves is only a membership filter, not a preference order: crypto/tls
// applies its own fixed order and the server picks the group (RFC 8446 §4.2.8), so the
// env override cannot "prefer" a weaker curve.
var defaultTLSCurves = []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}

// curveNames accepts both Go constant names (copied from Go docs) and IANA-ish short
// names (from proxy software). PQ hybrids stay listed so an override can restore them;
// omitting them silently fell back to the default — the opposite of what the operator
// asked for.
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
	// Post-quantum hybrids, for an override that wants them back.
	"x25519mlkem768":     tls.X25519MLKEM768,
	"secp256r1mlkem768":  tls.SecP256r1MLKEM768,
	"secp384r1mlkem1024": tls.SecP384r1MLKEM1024,
	"mlkem1024":          tls.MLKEM1024,
}

// tlsCurvePreferences applies an override as far as it parses: discarding
// "x25519,p-256,typo" wholesale would reintroduce the middlebox problem the operator was
// solving. Only a fully unusable override falls back (an empty list means Go defaults),
// and every unparseable entry is logged — "set but ignored" is otherwise invisible.
func tlsCurvePreferences() []tls.CurveID {
	raw := strings.TrimSpace(os.Getenv(tlsCurveEnvVar))
	if raw == "" {
		// Cloned: CurvePreferences is writable and Config.Clone() aliases the slice, so a
		// caller's in-place edit must not reach the base transport and every proxy clone.
		return slices.Clone(defaultTLSCurves)
	}
	var out []tls.CurveID
	var unknown []string
	seen := make(map[tls.CurveID]bool)
	for _, part := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		id, ok := curveNames[name]
		if !ok {
			unknown = append(unknown, name)
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(unknown) > 0 {
		slog.Warn("ignoring unrecognised TLS curve names", "env", tlsCurveEnvVar, "value", raw, "unknown", unknown)
	}
	if len(out) == 0 {
		slog.Warn("no usable TLS curve in override, falling back to the default", "env", tlsCurveEnvVar, "value", raw)
		return slices.Clone(defaultTLSCurves)
	}
	return ensureFIPSUsable(out)
}

// ensureFIPSUsable appends P-256 when the list is X25519-only: crypto/tls drops X25519
// under FIPS, making every handshake fail with "no supported key exchange methods" —
// indistinguishable from the flaky upstream this fixes.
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

// tlsClientConfig sets only curves; MinVersion and cipher suites stay with Go's stricter,
// better-maintained defaults.
func tlsClientConfig() *tls.Config {
	return &tls.Config{CurvePreferences: tlsCurvePreferences()}
}
