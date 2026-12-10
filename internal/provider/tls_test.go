package provider

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"
)

func TestTLSCurvePreferences_Default(t *testing.T) {
	t.Setenv(tlsCurveEnvVar, "")
	got := tlsCurvePreferences()
	if !slices.Equal(got, defaultTLSCurves) {
		t.Fatalf("default curves = %v, want %v", got, defaultTLSCurves)
	}
	// The whole point is that the PQ hybrid is not offered first.
	if got[0] != tls.X25519 {
		t.Errorf("X25519 must lead, got %v", got[0])
	}
}

func TestTLSCurvePreferences_EnvOverride(t *testing.T) {
	t.Setenv(tlsCurveEnvVar, "p-256,p-384")
	got := tlsCurvePreferences()
	want := []tls.CurveID{tls.CurveP256, tls.CurveP384}
	if !slices.Equal(got, want) {
		t.Fatalf("override = %v, want %v", got, want)
	}
}

func TestTLSCurvePreferences_AcceptsAlternateSpellings(t *testing.T) {
	for _, raw := range []string{"x25519", "X25519", "  x25519  ", "secp256r1", "prime256v1", "P-256"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(tlsCurveEnvVar, raw)
			got := tlsCurvePreferences()
			if len(got) != 1 {
				t.Fatalf("%q parsed to %v, want exactly one curve", raw, got)
			}
			if got[0] != tls.X25519 && got[0] != tls.CurveP256 {
				t.Errorf("%q resolved to %v, want X25519 or P-256", raw, got[0])
			}
		})
	}
}

func TestTLSClientConfig_ClientHelloOmitsPQHybrid(t *testing.T) {
	t.Setenv(tlsCurveEnvVar, "")

	var got []tls.CurveID
	// GetConfigForClient lives on tls.Config and has to be installed before the
	// handshake, so the server is built by hand: httptest's TLS field is nil
	// until StartTLS, which is too late to hook.
	cert, err := selfSignedCert()
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	serverCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			got = chi.SupportedCurves
			return nil, nil
		},
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverCfg)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	addr := ln.Addr().String()

	// Verification is disabled on the CLIENT only, for this probe: the cert is
	// self-signed and the assertion is about what the ClientHello offered, which
	// is already recorded by the time the server rejects the chain. The
	// production config under test is untouched — tlsClientConfig() is used
	// verbatim apart from this one field.
	cfg := tlsClientConfig()
	cfg.InsecureSkipVerify = true
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig:   cfg,
		ForceAttemptHTTP2: true,
	}}
	resp, err := client.Get("https://" + addr)
	if err != nil {
		t.Fatalf("handshake failed: %v", err)
	}
	resp.Body.Close()

	if len(got) == 0 {
		t.Fatal("server observed no supported curves")
	}
	for _, c := range got {
		if c == tls.X25519MLKEM768 {
			t.Errorf("ClientHello still offers the PQ hybrid: %v", got)
		}
	}
	// The effective list is what matters, not the config field.
	for _, want := range []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384} {
		if !slices.Contains(got, want) {
			t.Errorf("ClientHello missing %v: got %v", want, got)
		}
	}
}

// TestTLSCurvePreferences_ResultIsNotShared guards against handing out the
// package-level slice: tls.Config.CurvePreferences is an exported writable field
// and Config.Clone() aliases it, so one caller's in-place edit would otherwise
// reach the base transport and every proxy clone.
func TestTLSCurvePreferences_ResultIsNotShared(t *testing.T) {
	t.Setenv(tlsCurveEnvVar, "")
	first := tlsCurvePreferences()
	first[0] = tls.CurveP521
	second := tlsCurvePreferences()
	if second[0] != tls.X25519 {
		t.Errorf("mutating one result poisoned later calls: got %v", second)
	}
	if defaultTLSCurves[0] != tls.X25519 {
		t.Errorf("package default was mutated: %v", defaultTLSCurves)
	}
}

func TestTLSCurvePreferences_PartialOverrideKeepsValidEntries(t *testing.T) {
	// An operator fixing a middlebox problem must not be silently reverted to
	// the default because of one typo.
	t.Setenv(tlsCurveEnvVar, "x25519,not-a-curve,p-256")
	got := tlsCurvePreferences()
	want := []tls.CurveID{tls.X25519, tls.CurveP256}
	if !slices.Equal(got, want) {
		t.Fatalf("partial override = %v, want %v", got, want)
	}
}

func TestTLSCurvePreferences_UnusableOverrideFallsBack(t *testing.T) {
	for _, raw := range []string{"not-a-curve", ",,,", "   "} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(tlsCurveEnvVar, raw)
			got := tlsCurvePreferences()
			// An empty list would make Go use its own defaults, which is the
			// same as the knob being unset — so fall back explicitly.
			if len(got) == 0 {
				t.Fatalf("%q produced an empty curve list", raw)
			}
			if !slices.Equal(got, defaultTLSCurves) {
				t.Errorf("%q = %v, want the default %v", raw, got, defaultTLSCurves)
			}
		})
	}
}

// TestTLSCurvePreferences_CanRestorePQHybrids pins that the override can undo
// this feature's default. The env var is documented as the escape hatch for a
// network with the opposite problem, so leaving the PQ spellings out of
// curveNames made the one thing it exists for impossible: the value parsed to
// nothing and fell back to the default, silently.
func TestTLSCurvePreferences_CanRestorePQHybrids(t *testing.T) {
	for raw, want := range map[string]tls.CurveID{
		"x25519mlkem768":     tls.X25519MLKEM768,
		"X25519MLKEM768":     tls.X25519MLKEM768,
		"secp256r1mlkem768":  tls.SecP256r1MLKEM768,
		"secp384r1mlkem1024": tls.SecP384r1MLKEM1024,
		"mlkem1024":          tls.MLKEM1024,
	} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(tlsCurveEnvVar, raw)
			got := tlsCurvePreferences()
			if len(got) != 1 || got[0] != want {
				t.Errorf("%q = %v, want exactly [%v]", raw, got, want)
			}
		})
	}
}

// TestTLSCurvePreferences_PQMixesWithClassical pins that a PQ override can still
// offer classical curves alongside, which is what a network needing PQ for some
// endpoints and not others would write.
func TestTLSCurvePreferences_PQMixesWithClassical(t *testing.T) {
	t.Setenv(tlsCurveEnvVar, "x25519mlkem768,x25519,p-256")
	got := tlsCurvePreferences()
	want := []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256}
	if !slices.Equal(got, want) {
		t.Fatalf("mixed override = %v, want %v", got, want)
	}
}

func TestTLSCurvePreferences_Deduplicates(t *testing.T) {
	t.Setenv(tlsCurveEnvVar, "x25519,p-256,X25519,secp256r1")
	got := tlsCurvePreferences()
	want := []tls.CurveID{tls.X25519, tls.CurveP256}
	if !slices.Equal(got, want) {
		t.Fatalf("dedup = %v, want %v", got, want)
	}
}

func TestTLSClientConfig_AppliesCurvesAndNothingElse(t *testing.T) {
	t.Setenv(tlsCurveEnvVar, "")
	cfg := tlsClientConfig()
	if cfg == nil {
		t.Fatal("expected a non-nil TLS config")
	}
	if len(cfg.CurvePreferences) == 0 {
		t.Fatal("expected CurvePreferences to be set")
	}
	// MinVersion and cipher suites are deliberately left to Go's defaults, which
	// are stricter and better maintained than anything pinned here.
	if cfg.MinVersion != 0 {
		t.Errorf("MinVersion = %d, want 0 (Go default)", cfg.MinVersion)
	}
	if len(cfg.CipherSuites) != 0 {
		t.Errorf("CipherSuites = %v, want nil (Go default)", cfg.CipherSuites)
	}
	if cfg.InsecureSkipVerify {
		t.Error("InsecureSkipVerify must never be enabled")
	}
}

func TestSafeTransport_HasCurvePreferences(t *testing.T) {
	t.Setenv(tlsCurveEnvVar, "")
	tr := newSafeTransport(false, nil)
	if tr.transport.TLSClientConfig == nil {
		t.Fatal("safe transport must carry a TLS config")
	}
	if len(tr.transport.TLSClientConfig.CurvePreferences) == 0 {
		t.Fatal("safe transport must offer an explicit curve list")
	}
}

// selfSignedCert builds a throwaway certificate for the ClientHello probe. The
// handshake is never verified by the client (it only needs to reach the server
// far enough to send the ClientHello), so a minimal cert is enough.
func selfSignedCert() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
