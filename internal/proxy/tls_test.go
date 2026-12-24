package proxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

func testCertFiles(t *testing.T, names ...string) (config.TLSCertificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, certPEM, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0600); err != nil {
		t.Fatal(err)
	}
	return config.TLSCertificate{CertFile: certFile, KeyFile: keyFile}, string(certPEM)
}

func startHTTPProxyTest(t *testing.T, cfg *Config, handler http.HandlerFunc) *ListenerSocket {
	t.Helper()
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backend := &http.Server{Handler: handler}
	go func() { _ = backend.Serve(backendLn) }()
	t.Cleanup(func() { backend.Close() })

	cfg.ListenAddr = "127.0.0.1:0"
	cfg.Logger = logger.New()
	sock := NewListenerSocket(cfg)
	if err := sock.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sock.Stop() })
	sock.SetRoutes([]Route{{
		ServerID: "svc", OwnerKind: OwnerModule, OwnerID: "svc",
		Hostname: "map.example.com", Protocol: v1.ModuleProtocol_MODULE_PROTOCOL_HTTP,
		BackendHost: "127.0.0.1", BackendPort: backendLn.Addr().(*net.TCPAddr).Port,
	}})
	return sock
}

// Verifies single-label wildcards and exact SNI certificate matching
func TestCertIndexMatch(t *testing.T) {
	wild, _ := testCertFiles(t, "*.sslip.io")
	exact, _ := testCertFiles(t, "map.example.com")
	idx := LoadTLSCertificates([]config.TLSCertificate{wild, exact}, logger.New())
	if idx == nil {
		t.Fatal("cert index failed to load")
	}
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"smp-192-168-1-5.sslip.io", true},
		{"smp.192-168-1-5.sslip.io", false},
		{"sslip.io", false},
		{"MAP.example.com.", true},
		{"other.example.com", false},
	} {
		if _, ok := idx.match(tc.host); ok != tc.want {
			t.Errorf("match(%q) = %v, want %v", tc.host, ok, tc.want)
		}
	}
}

// Verifies TLS termination sets X-Forwarded-Proto to https
func TestTLSTerminationServesHTTPS(t *testing.T) {
	entry, certPEM := testCertFiles(t, "map.example.com")
	sock := startHTTPProxyTest(t, &Config{
		Certs: LoadTLSCertificates([]config.TLSCertificate{entry}, logger.New()),
	}, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "proto=%s", r.Header.Get("X-Forwarded-Proto"))
	})

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(certPEM))
	conn, err := tls.Dial("tcp", sock.listener.Addr().String(), &tls.Config{ServerName: "map.example.com", RootCAs: pool})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: map.example.com\r\nConnection: close\r\n\r\n")
	if body, err := io.ReadAll(conn); err != nil || !strings.Contains(string(body), "200 OK") || !strings.Contains(string(body), "proto=https") {
		t.Fatalf("unexpected response %q err=%v", body, err)
	}
}

// Ensures spoofed forwarding headers are stripped for untrusted peers
func TestForwardedHeaderTrust(t *testing.T) {
	for _, tc := range []struct {
		name      string
		trusted   bool
		spoof     bool
		wantProto string
		wantXFF   string
		wantReal  string
	}{
		{"untrusted strips claims", false, true, "http", "127.0.0.1", ""},
		{"untrusted bare stays http", false, false, "http", "127.0.0.1", ""},
		{"trusted keeps edge claims", true, true, "https", "1.2.3.4, 127.0.0.1", "1.2.3.4"},
		{"trusted bare stays http", true, false, "http", "127.0.0.1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock := startHTTPProxyTest(t, &Config{TrustedEdge: tc.trusted}, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "proto=%s|xff=%s|real=%s",
					r.Header.Get("X-Forwarded-Proto"), r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Real-Ip"))
			})
			req, _ := http.NewRequest(http.MethodGet, "http://"+sock.listener.Addr().String()+"/", nil)
			req.Host = "map.example.com"
			if tc.spoof {
				req.Header.Set("X-Forwarded-Proto", "https")
				req.Header.Set("X-Forwarded-For", "1.2.3.4")
				req.Header.Set("X-Real-Ip", "1.2.3.4")
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			want := fmt.Sprintf("proto=%s|xff=%s|real=%s", tc.wantProto, tc.wantXFF, tc.wantReal)
			if string(body) != want {
				t.Fatalf("headers wrong, want %q got %q", want, body)
			}
		})
	}
}
