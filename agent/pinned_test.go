package agent

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
)

// A CA and a certificate it signed, made for the test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newCA(t *testing.T, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{cert: cert, key: key}
}

func (ca testCA) pin() string {
	sum := sha256.Sum256(ca.cert.Raw)
	return hex.EncodeToString(sum[:])
}

// serverCert is a certificate for ip signed by ca, with ca after it in the chain, as the agents' server sends it.
func (ca testCA) serverCert(t *testing.T, ip string, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "agents"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP(ip)}, DNSNames: names, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der, ca.cert.Raw}, PrivateKey: key}
}

// tlsServer runs a NATS server on 127.0.0.1 with cert, or without TLS when cert is nil.
func tlsServer(t *testing.T, cert *tls.Certificate) string {
	t.Helper()
	o := &server.Options{Host: "127.0.0.1", Port: server.RANDOM_PORT, NoSigs: true, NoLog: true, AlwaysEnableNonce: true}
	if cert != nil {
		o.TLS, o.TLSTimeout = true, 2
		o.TLSConfig = &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12}
	}
	s, err := server.NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats-server did not start")
	}
	t.Cleanup(s.Shutdown)
	return s.ClientURL()
}

// TestPinnedCA (arena plan P1.2 D33): with NATS_CA_SHA256 the agent connects only to a server that presents that CA
// and a certificate it signed for the dialled host, and never in the clear.
func TestPinnedCA(t *testing.T) {
	ca, other := newCA(t, "agents CA"), newCA(t, "another CA")
	good := ca.serverCert(t, "127.0.0.1")
	wrongHost := ca.serverCert(t, "10.9.9.9")
	foreign := other.serverCert(t, "127.0.0.1")
	cases := []struct {
		name string
		cert *tls.Certificate
		pin  string
		ok   bool
	}{
		{"pinned CA", &good, ca.pin(), true},
		{"another CA's chain", &foreign, ca.pin(), false},
		{"another pin", &good, other.pin(), false},
		{"certificate for another host", &wrongHost, ca.pin(), false},
		{"no TLS", nil, ca.pin(), false},
	}
	// The host checked is the URL's: a certificate for 127.0.0.1 does not do for localhost, one naming it does.
	named := ca.serverCert(t, "127.0.0.1", "localhost")
	for cert, ok := range map[*tls.Certificate]bool{&good: false, &named: true} {
		pin, _ := ParseCAPin(ca.pin())
		cfg := testConfig(t, strings.Replace(tlsServer(t, cert), "127.0.0.1", "localhost", 1))
		cfg.CAPin = pin
		a, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		nc, err := a.dial(true)
		if err == nil {
			nc.Close()
		}
		if (err == nil) != ok {
			t.Errorf("localhost, certificate naming it %v: %v", ok, err)
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pin, err := ParseCAPin(c.pin)
			if err != nil {
				t.Fatal(err)
			}
			cfg := testConfig(t, tlsServer(t, c.cert))
			cfg.CAPin = pin
			a, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			nc, err := a.dial(true)
			if nc != nil {
				defer nc.Close()
			}
			if c.ok && (err != nil || !nc.TLSRequired()) {
				t.Fatalf("dial: %v", err)
			}
			if !c.ok && err == nil {
				t.Fatal("connected")
			}
		})
	}
}

func TestParseCAPin(t *testing.T) {
	if p, err := ParseCAPin(""); p != nil || err != nil {
		t.Errorf("empty: %x %v", p, err)
	}
	for _, bad := range []string{"zz", strings.Repeat("ab", 31), strings.Repeat("ab", 33), strings.Repeat("g", 64)} {
		if _, err := ParseCAPin(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if p, err := ParseCAPin(strings.Repeat("ab", 32)); err != nil || len(p) != sha256.Size {
		t.Errorf("good: %x %v", p, err)
	}
}
