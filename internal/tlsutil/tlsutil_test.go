package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"strings"
	"testing"
)

func TestEnsureCertGeneratesAndReuses(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath, err := EnsureCert(dir, []string{"qm.example.test", "192.168.1.51"})
	if err != nil {
		t.Fatalf("EnsureCert: %v", err)
	}
	if !strings.HasSuffix(certPath, ".pem") || !strings.HasSuffix(keyPath, ".pem") {
		t.Fatalf("paths = %q %q", certPath, keyPath)
	}
	for path, want := range map[string]os.FileMode{certPath: 0o644, keyPath: 0o600} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if st.Mode().Perm() != want {
			t.Fatalf("%s mode = %o, want %o", path, st.Mode().Perm(), want)
		}
	}
	if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
		t.Fatalf("load key pair: %v", err)
	}
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("cert is not PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	dns := map[string]bool{}
	for _, name := range cert.DNSNames {
		dns[name] = true
	}
	for _, want := range []string{"localhost", "qm.example.test"} {
		if !dns[want] {
			t.Fatalf("DNS SAN %q missing: %v", want, cert.DNSNames)
		}
	}
	ips := map[string]bool{}
	for _, ip := range cert.IPAddresses {
		ips[ip.String()] = true
	}
	for _, want := range []string{"127.0.0.1", "192.168.1.51", "::1"} {
		if !ips[want] {
			t.Fatalf("IP SAN %q missing: %v", want, cert.IPAddresses)
		}
	}
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		if !dns[strings.ToLower(hostname)] {
			t.Fatalf("hostname SAN %q missing", hostname)
		}
	}
	if len(cert.IPAddresses) < 2 {
		t.Fatalf("expected loopback and LAN IPs, got %v", cert.IPAddresses)
	}
	if !cert.IPAddresses[0].IsLoopback() && !net.ParseIP("127.0.0.1").Equal(cert.IPAddresses[0]) {
		// Loopback is always present somewhere in the SAN list.
		found := false
		for _, ip := range cert.IPAddresses {
			if ip.IsLoopback() {
				found = true
			}
		}
		if !found {
			t.Fatal("loopback IP SAN missing")
		}
	}

	// A second call must return the same files untouched.
	certBefore := append([]byte(nil), certPEM...)
	keyBefore, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsureCert(dir, []string{"other.example.test"}); err != nil {
		t.Fatalf("second EnsureCert: %v", err)
	}
	certAfter, _ := os.ReadFile(certPath)
	keyAfter, _ := os.ReadFile(keyPath)
	if string(certBefore) != string(certAfter) || string(keyBefore) != string(keyAfter) {
		t.Fatal("EnsureCert must not overwrite existing files")
	}
}

func TestEnsureCertRejectsIncompletePair(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath, err := EnsureCert(dir, nil)
	if err != nil {
		t.Fatalf("EnsureCert: %v", err)
	}
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsureCert(dir, nil); err == nil {
		t.Fatalf("missing %s should be rejected", keyPath)
	}
	if _, err := os.Stat(certPath); err != nil {
		t.Fatalf("cert should be left in place: %v", err)
	}
}
