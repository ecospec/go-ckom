package tlsutil_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec/internal/tlsutil"
)

func generateSelfSignedPEM(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "clickhouse.local"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func TestTLSUtilBuild(t *testing.T) {
	// Disabled returns (nil, nil).
	cfg, err := tlsutil.Build(tlsutil.Config{})
	if err != nil || cfg != nil {
		t.Fatalf("expected (nil, nil) for empty config, got (%v, %v)", cfg, err)
	}

	// Enabled sets MinVersion TLS 1.2.
	cfg, err = tlsutil.Build(tlsutil.Config{Enabled: true, ServerName: "ch.internal", InsecureSkipVerify: true})
	if err != nil || cfg == nil || cfg.MinVersion != tls.VersionTLS12 || cfg.ServerName != "ch.internal" || !cfg.InsecureSkipVerify {
		t.Fatalf("unexpected enabled tls.Config: %+v err=%v", cfg, err)
	}

	// Base Config is cloned (not mutated).
	base := &tls.Config{MinVersion: tls.VersionTLS13}
	cfg, err = tlsutil.Build(tlsutil.Config{Config: base, ServerName: "override.local"})
	if err != nil || cfg.ServerName != "override.local" || base.ServerName != "" {
		t.Fatalf("expected cloned base tls.Config, got cfg=%+v base=%+v err=%v", cfg, base, err)
	}

	// Valid PEM CA + mTLS client key pair.
	certPEM, keyPEM := generateSelfSignedPEM(t)
	cfg, err = tlsutil.Build(tlsutil.Config{
		CAPEM:   certPEM,
		CertPEM: certPEM,
		KeyPEM:  keyPEM,
	})
	if err != nil || cfg == nil || cfg.RootCAs == nil || len(cfg.Certificates) != 1 {
		t.Fatalf("expected valid mTLS config, got cfg=%+v err=%v", cfg, err)
	}

	// Valid file-based CA + mTLS.
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	certPath := filepath.Join(dir, "client.pem")
	keyPath := filepath.Join(dir, "client.key")
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = tlsutil.Build(tlsutil.Config{CAFile: caPath, CertFile: certPath, KeyFile: keyPath})
	if err != nil || cfg == nil || len(cfg.Certificates) != 1 {
		t.Fatalf("file-based mTLS failed: %v", err)
	}

	// Mutually exclusive file + PEM rejected.
	if _, err := tlsutil.Build(tlsutil.Config{CAFile: caPath, CAPEM: certPEM}); err == nil {
		t.Fatal("expected mutual exclusion error for CAFile + CAPEM")
	}

	// Invalid CA PEM and invalid key pair rejected.
	if _, err := tlsutil.Build(tlsutil.Config{CAPEM: []byte("not-a-pem")}); err == nil {
		t.Fatal("expected error for invalid CA PEM")
	}
	if _, err := tlsutil.Build(tlsutil.Config{CertPEM: certPEM, KeyPEM: []byte("bad-key")}); err == nil {
		t.Fatal("expected error for invalid client key pair")
	}
}
