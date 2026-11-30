package certs

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

func TestGenerateBundle(t *testing.T) {
	dir := t.TempDir()
	if err := GenerateBundle(dir, "k8s.example.com"); err != nil {
		t.Fatalf("GenerateBundle error: %v", err)
	}

	required := []string{"ca.crt", "ca.key", "apiserver.crt", "apiserver.key", "webhook.crt", "webhook.key", "sa.key", "sa.pub"}
	for _, f := range required {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("expected generated file %s: %v", f, err)
		}
	}

	caRaw, _ := os.ReadFile(filepath.Join(dir, "ca.crt"))
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caRaw) {
		t.Fatalf("failed to parse ca.crt")
	}

	whRaw, _ := os.ReadFile(filepath.Join(dir, "webhook.crt"))
	blk, _ := pem.Decode(whRaw)
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatalf("parse webhook.crt: %v", err)
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, DNSName: "kubeguard-webhook.kubeguard-system.svc"}); err != nil {
		t.Fatalf("webhook cert failed verification against CA: %v", err)
	}
}
