// Package mockwire is how a player joins the mock game (contract/testkit/mockgame) over each protocol a game may
// use (FluxArena Architecture › Networking and protocols): raw UDP and TCP, WebSocket, QUIC and WebTransport, the last
// two with the slot certificate, pinned by its SHA-256 (arena plan P1.2 D14). It is the mock game's own protocol, as
// a real game has its own; the mock client (contract/testkit/mockclient) speaks it, as a build's test client speaks
// its game's.
//
// A client sends one Join; the game asks the agent (players/joined) and answers with a Reply. An admitted client
// stays connected until the game sends a Reply with Ended, when the match is over. On streams (TCP, QUIC,
// WebTransport) each message is one line of JSON; on UDP one datagram; on WebSocket one text message.
package mockwire

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The transports a mock game port serves.
const (
	Echo         = "echo"         // TCP and UDP echo, no joins: the default
	UDP          = "udp"          // joins in datagrams
	TCP          = "tcp"          // joins in lines over TCP
	WebSocket    = "ws"           // joins in text messages over WebSocket, at path Path (plain, as Flux's domain proxy forwards)
	QUIC         = "quic"         // joins in lines over one QUIC stream, ALPN ALPN, slot certificate
	WebTransport = "webtransport" // joins in lines over one WebTransport stream at Path, slot certificate
)

// Transports are every transport that carries joins.
var Transports = []string{UDP, TCP, WebSocket, QUIC, WebTransport}

// Protocol is the socket protocol a transport listens on: "udp", "tcp", or "both" for Echo.
func Protocol(transport string) string {
	switch transport {
	case UDP, QUIC, WebTransport:
		return "udp"
	case TCP, WebSocket:
		return "tcp"
	}
	return "both"
}

// Valid reports whether t is a transport.
func Valid(t string) bool { return t == Echo || Protocol(t) != "both" }

// ALPN is the QUIC application protocol of the mock game.
const ALPN = "arena-mock"

// Path is the HTTP path of the WebSocket and WebTransport endpoints.
const Path = "/join"

// Join is a player's request to join a match.
type Join struct {
	MatchID  string `json:"matchId"`
	PlayerID string `json:"playerId"`
	Seat     string `json:"seat"`
}

// Reply is the game's answer: a verdict, or the end of the match for an admitted player.
type Reply struct {
	Ok     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"` // why a join was refused (the agent's reason, or no_match)
	Ended  bool   `json:"ended,omitempty"`  // the match is over
}

// NoMatch is the reason a join is refused when the game has no such match (yet): the client may retry.
const NoMatch = "no_match"

// The slot certificate's files in the volume's .arena/tls (Architecture › Shared volume layout).
const (
	CertFile = "cert.pem"
	KeyFile  = "key.pem"
)

// certValidity is the slot certificate's lifetime: 13 days (Architecture › Connection map), within the 14 days
// browsers accept for a certificate pinned by hash.
const certValidity = 13 * 24 * time.Hour

// WriteSlotCert writes a self-signed ECDSA P-256 certificate and its key into dir (CertFile, KeyFile, mode 0600),
// as fleet's minted slot certificate reaches the agent (plan P1.3 T03), and returns the certificate's SHA-256.
func WriteSlotCert(dir string) (string, error) {
	cert, key, sum, err := SlotCert()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	for name, b := range map[string][]byte{CertFile: cert, KeyFile: key} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			return "", err
		}
	}
	return sum, nil
}

// SlotCert makes a self-signed ECDSA P-256 slot certificate and returns it and its key in PEM, and the
// certificate's SHA-256 (hex).
func SlotCert() (certPEM, keyPEM []byte, sha string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		return nil, nil, "", err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "slot"}, DNSNames: []string{"slot"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(certValidity),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, "", err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, "", err
	}
	sum := sha256.Sum256(der)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), hex.EncodeToString(sum[:]), nil
}

// ServerTLS loads the slot certificate from dir for a server speaking protos.
func ServerTLS(dir string, protos ...string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile))
	if err != nil {
		return nil, fmt.Errorf("mockwire: slot certificate: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: protos, MinVersion: tls.VersionTLS13}, nil
}

// ClientTLS accepts only the certificate whose SHA-256 is pin (hex), as clients pin the slot certificate.
func ClientTLS(pin string, protos ...string) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // the certificate is checked by its pinned hash below
		NextProtos:         protos,
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("mockwire: no certificate")
			}
			sum := sha256.Sum256(raw[0])
			if !strings.EqualFold(hex.EncodeToString(sum[:]), pin) {
				return errors.New("mockwire: the certificate does not match the pinned hash")
			}
			return nil
		},
	}
}
