// Package tlsutil generates the self-signed certificate used when the manager
// listens outside loopback. The certificate is intentionally long-lived; it is
// a transport fallback for a LAN appliance, not a public CA certificate.
package tlsutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	certFileName = "cert.pem"
	keyFileName  = "key.pem"

	certLifetime = 10 * 365 * 24 * time.Hour
)

// EnsureCert returns the certificate and key paths under stateDir/tls,
// generating a self-signed ECDSA P-256 pair on first use. Existing files are
// never overwritten. hosts adds DNS SANs (typically --tls-host).
func EnsureCert(stateDir string, hosts []string) (certPath, keyPath string, err error) {
	dir := filepath.Join(stateDir, "tls")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("create tls directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("chmod tls directory: %w", err)
	}
	certPath = filepath.Join(dir, certFileName)
	keyPath = filepath.Join(dir, keyFileName)

	certExists, err := fileExists(certPath)
	if err != nil {
		return "", "", err
	}
	keyExists, err := fileExists(keyPath)
	if err != nil {
		return "", "", err
	}
	if certExists && keyExists {
		return certPath, keyPath, nil
	}
	if certExists != keyExists {
		return "", "", fmt.Errorf("TLS 证书与私钥不完整：%s=%v %s=%v", certPath, certExists, keyPath, keyExists)
	}

	certPEM, keyPEM, err := generate(hosts)
	if err != nil {
		return "", "", err
	}
	// Key first: a cert without its key is not usable, and EnsureCert treats a
	// half-written pair as a hard error on the next start.
	if err := writeFile(keyPath, keyPEM, 0o600); err != nil {
		return "", "", err
	}
	if err := writeFile(certPath, certPEM, 0o644); err != nil {
		// Leave no half-pair behind: a key without a cert would make the next
		// start fail with the "incomplete pair" error instead of regenerating.
		_ = os.Remove(keyPath)
		return "", "", err
	}
	return certPath, keyPath, nil
}

func generate(hosts []string) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate private key: %w", err)
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, nil, fmt.Errorf("generate serial: %w", err)
	}
	serial.Add(serial, big.NewInt(1))
	now := time.Now()
	template := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "qemu-manager",
			Organization: []string{"qemu-manager"},
		},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(certLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              certificateHosts(hosts),
		IPAddresses:           certificateIPs(hosts),
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("create certificate: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal private key: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

// certificateHosts returns the DNS SANs: localhost, the machine hostname and
// every --tls-host name, de-duplicated and sorted for reproducible output.
func certificateHosts(hosts []string) []string {
	seen := map[string]bool{}
	add := func(name string) {
		name = strings.TrimSuffix(strings.TrimSpace(name), ".")
		if name == "" || net.ParseIP(name) != nil {
			return
		}
		seen[strings.ToLower(name)] = true
	}
	add("localhost")
	if hostname, err := os.Hostname(); err == nil {
		add(hostname)
		// macOS may report a Bonjour name with a trailing dot.
		add(strings.TrimSuffix(hostname, "."))
	}
	for _, host := range hosts {
		add(host)
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// certificateIPs always covers loopback and adds every private IPv4 address on
// an active interface, plus any --tls-host value that is an IP literal.
func certificateIPs(hosts []string) []net.IP {
	seen := map[string]net.IP{}
	add := func(ip net.IP) {
		if ip == nil {
			return
		}
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		seen[ip.String()] = ip
	}
	add(net.IPv4(127, 0, 0, 1))
	add(net.IPv6loopback)
	for _, ip := range privateIPv4s() {
		add(ip)
	}
	for _, host := range hosts {
		add(net.ParseIP(strings.TrimSpace(host)))
	}
	out := make([]net.IP, 0, len(seen))
	for _, ip := range seen {
		out = append(out, ip)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

func privateIPv4s() []net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.IP
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			default:
				continue
			}
			ip4 := ip.To4()
			if ip4 == nil || !isPrivateIPv4(ip4) {
				continue
			}
			out = append(out, ip4)
		}
	}
	return out
}

func isPrivateIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	switch {
	case ip4[0] == 10:
		return true
	case ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31:
		return true
	case ip4[0] == 192 && ip4[1] == 168:
		return true
	default:
		return false
	}
}

func fileExists(path string) (bool, error) {
	st, err := os.Stat(path)
	if err == nil {
		if st.IsDir() {
			return false, fmt.Errorf("%s is a directory", path)
		}
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, fmt.Errorf("stat %s: %w", path, err)
}

func writeFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}
