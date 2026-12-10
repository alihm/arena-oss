package mockwire

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSlotCertPinned: the certificate is ECDSA P-256, valid at most 14 days, its files are 0600, and a client
// accepts it by its hash only.
func TestSlotCertPinned(t *testing.T) {
	dir := t.TempDir()
	pin, err := WriteSlotCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{CertFile, KeyFile} {
		if st, err := os.Stat(filepath.Join(dir, f)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, st.Mode(), err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, CertFile))
	block, _ := pem.Decode(b)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || cert.PublicKeyAlgorithm != x509.ECDSA || cert.NotAfter.Sub(cert.NotBefore) > 14*24*time.Hour {
		t.Errorf("certificate %v, %v", cert.PublicKeyAlgorithm, err)
	}
	server, err := ServerTLS(dir, ALPN)
	if err != nil {
		t.Fatal(err)
	}
	l, err := tls.Listen("tcp", "127.0.0.1:0", server)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.(*tls.Conn).Handshake()
			_ = c.Close()
		}
	}()
	dial := func(pin string) error {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", l.Addr().String(), ClientTLS(pin, ALPN))
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	if err := dial(strings.ToUpper(pin)); err != nil {
		t.Errorf("the pinned certificate: %v", err)
	}
	if err := dial(strings.Repeat("0", 64)); err == nil {
		t.Error("a wrong pin was accepted")
	}
}

func TestProtocol(t *testing.T) {
	for tr, want := range map[string]string{UDP: "udp", QUIC: "udp", WebTransport: "udp", TCP: "tcp", WebSocket: "tcp", Echo: "both"} {
		if got := Protocol(tr); got != want || !Valid(tr) {
			t.Errorf("%s: %s, valid %v", tr, got, Valid(tr))
		}
	}
	if Valid("sctp") {
		t.Error("sctp is valid")
	}
}
