package agent

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/nats-io/nats.go"
)

// ParseCAPin reads NATS_CA_SHA256: the SHA-256 of a CA certificate's DER, in hex (arena plan P1.2 D33). Empty gives
// no pin. A PEM would not fit an app spec's environment variable, which FluxOS caps at 400 characters (F25).
func ParseCAPin(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	pin, err := hex.DecodeString(s)
	if err != nil || len(pin) != sha256.Size {
		return nil, fmt.Errorf("%q is not a SHA-256 in hex", s)
	}
	return pin, nil
}

// pinned connects to an agents' NATS server whose CA is pinned: the server must present the CA of that hash in its
// chain, and its certificate must verify against it for the host the agent dialled. Go hides that host from the TLS
// callbacks when it is an IP (SNI carries no IPs), so pinned dials the connections itself and remembers it. nats.go
// then dials the URL's own host (SkipHostLookup), which is the name it gives TLS, and only the configured servers
// (IgnoreDiscoveredServers: behind HAProxy, the addresses a server advertises are not the agents' to reach). One
// pinned serves one nats.Conn, which tries its servers one at a time.
type pinned struct {
	pin  []byte
	next nats.CustomDialer // nil: a plain dial
	mu   sync.Mutex
	host string
}

func (p *pinned) options() []nats.Option {
	tc := &tls.Config{
		MinVersion: tls.VersionTLS12,
		// The system's roots do not know the pinned CA; VerifyConnection checks the chain against it instead.
		InsecureSkipVerify: true, //nolint:gosec // verified in VerifyConnection
		VerifyConnection:   p.verify,
	}
	return []nats.Option{nats.Secure(tc), nats.SetCustomDialer(p), nats.SkipHostLookup(), nats.IgnoreDiscoveredServers()}
}

// Dial remembers the host and dials address.
func (p *pinned) Dial(network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.host = host
	p.mu.Unlock()
	if p.next != nil {
		return p.next.Dial(network, address)
	}
	d := net.Dialer{Timeout: nats.DefaultTimeout}
	return d.Dial(network, address)
}

func (p *pinned) verify(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("the NATS server sent no certificate")
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	found := false
	for _, c := range cs.PeerCertificates[1:] {
		if sum := sha256.Sum256(c.Raw); c.IsCA && bytes.Equal(sum[:], p.pin) {
			roots.AddCert(c)
			found = true
		} else {
			intermediates.AddCert(c)
		}
	}
	if !found {
		return errors.New("the NATS server's chain does not hold the CA pinned by NATS_CA_SHA256")
	}
	p.mu.Lock()
	host := p.host
	p.mu.Unlock()
	_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{DNSName: host, Roots: roots, Intermediates: intermediates})
	return err
}
