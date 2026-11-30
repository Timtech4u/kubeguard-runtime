package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

// GenerateBundle creates a self-signed cluster CA, kube-apiserver TLS cert,
// kubeguard-webhook TLS cert, and an RSA service-account signing keypair in dir.
func GenerateBundle(dir string, extraDNS ...string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}

	now := time.Now().UTC().Add(-5 * time.Minute)
	expiry := now.Add(30 * 24 * time.Hour)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("generate ca key: %w", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "kubeguard-cluster-ca"},
		NotBefore:             now,
		NotAfter:              expiry,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return fmt.Errorf("create ca cert: %w", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return fmt.Errorf("parse ca cert: %w", err)
	}
	if err := writeCertAndKey(dir, "ca", caDER, caKey); err != nil {
		return err
	}

	apiDNS := append([]string{"localhost", "kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc.cluster.local"}, extraDNS...)
	if err := issueLeaf(dir, "apiserver", "kube-apiserver", caCert, caKey, now, expiry, apiDNS, []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("10.96.0.1")}); err != nil {
		return err
	}

	whDNS := []string{"localhost", "kubeguard-webhook", "kubeguard-webhook.kubeguard-system", "kubeguard-webhook.kubeguard-system.svc", "kubeguard-webhook.kubeguard-system.svc.cluster.local"}
	if err := issueLeaf(dir, "webhook", "kubeguard-webhook.kubeguard-system.svc", caCert, caKey, now, expiry, whDNS, []net.IP{net.ParseIP("127.0.0.1")}); err != nil {
		return err
	}

	saKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return fmt.Errorf("generate sa rsa key: %w", err)
	}
	saPrivPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(saKey)})
	if err := os.WriteFile(filepath.Join(dir, "sa.key"), saPrivPEM, 0o600); err != nil {
		return fmt.Errorf("write sa.key: %w", err)
	}
	saPubDER, err := x509.MarshalPKIXPublicKey(&saKey.PublicKey)
	if err != nil {
		return fmt.Errorf("marshal sa pubkey: %w", err)
	}
	saPubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: saPubDER})
	if err := os.WriteFile(filepath.Join(dir, "sa.pub"), saPubPEM, 0o644); err != nil {
		return fmt.Errorf("write sa.pub: %w", err)
	}

	return nil
}

func issueLeaf(dir, prefix, cn string, caCert *x509.Certificate, caKey *ecdsa.PrivateKey, notBefore, notAfter time.Time, dnsNames []string, ips []net.IP) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("generate %s key: %w", prefix, err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: randomSerial(),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		return fmt.Errorf("create %s cert: %w", prefix, err)
	}
	return writeCertAndKey(dir, prefix, der, key)
}

func writeCertAndKey(dir, prefix string, certDER []byte, key *ecdsa.PrivateKey) error {
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	if err := os.WriteFile(filepath.Join(dir, prefix+".crt"), certPEM, 0o644); err != nil {
		return fmt.Errorf("write %s.crt: %w", prefix, err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return fmt.Errorf("marshal %s key: %w", prefix, err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(filepath.Join(dir, prefix+".key"), keyPEM, 0o600); err != nil {
		return fmt.Errorf("write %s.key: %w", prefix, err)
	}
	return nil
}

func randomSerial() *big.Int {
	max := new(big.Int).Lsh(big.NewInt(1), 120)
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		return big.NewInt(time.Now().UnixNano())
	}
	return n
}
