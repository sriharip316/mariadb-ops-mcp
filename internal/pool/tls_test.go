package pool

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTempCACert(t *testing.T, dir string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, pemBytes, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigureTLS(t *testing.T) {
	cases := []struct {
		mode    string
		want    string
		wantErr bool
	}{
		{"", "preferred", false},
		{"preferred", "preferred", false},
		{"required", "skip-verify", false},
		{"skip-verify", "skip-verify", false},
		{"verify-ca", "true", false},
		{"verify-full", "true", false},
		{"disable", "false", false},
		{"invalid-mode", "", true},
	}
	for _, tc := range cases {
		got, err := ConfigureTLS("", tc.mode)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ConfigureTLS(%q) err=%v, wantErr=%v", tc.mode, err, tc.wantErr)
		}
		if got != tc.want {
			t.Fatalf("ConfigureTLS(%q) = %q, want %q", tc.mode, got, tc.want)
		}
	}

	if _, err := ConfigureTLS("/nonexistent/ca.pem", "verify-ca"); err == nil {
		t.Fatalf("expected error for missing CA file")
	}

	dir := t.TempDir()
	badPEM := filepath.Join(dir, "bad.pem")
	if err := os.WriteFile(badPEM, []byte("not a pem"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfigureTLS(badPEM, "verify-ca"); err == nil {
		t.Fatalf("expected error for invalid PEM")
	}

	caPath := writeTempCACert(t, dir)
	name, err := ConfigureTLS(caPath, "verify-ca")
	if err != nil || name != customTLSConfigName {
		t.Fatalf("ConfigureTLS(verify-ca) = (%q, %v), want %q", name, err, customTLSConfigName)
	}
	name, err = ConfigureTLS(caPath, "verify-full")
	if err != nil || name != customTLSConfigName {
		t.Fatalf("ConfigureTLS(verify-full) = (%q, %v), want %q", name, err, customTLSConfigName)
	}
}
