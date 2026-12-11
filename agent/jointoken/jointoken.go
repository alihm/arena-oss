// Package jointoken reads and writes join (seat) tokens (arena plan P1.2 D22): JWTs signed with ES256 by allocator,
// whose public keys reach the agent as a JWK Set on slot.<id>.jwks. A token admits one player to one match on one
// slot until it expires; the agent checks it offline when the game reports players/joined.
//
// Header: {"alg": "ES256", "typ": "JWT", "kid": <key ID>}. Claims: iss "allocator", aud the slot ID, sub the player
// ID, mid the match ID, iat and exp (seconds since the epoch).
package jointoken

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Issuer is every join token's iss.
const Issuer = "allocator"

// Claims are a join token's claims.
type Claims struct {
	Issuer   string `json:"iss"`
	Slot     string `json:"aud"`
	Player   string `json:"sub"`
	Match    string `json:"mid"`
	IssuedAt int64  `json:"iat"`
	Expires  int64  `json:"exp"`
}

// The reasons a token is refused, as the contract's JoinVerdict names them (contract/openapi/agent.yaml).
const (
	BadSignature = "bad_signature"
	Expired      = "expired"
	WrongMatch   = "wrong_match"
	WrongPlayer  = "wrong_player"
	UnknownKey   = "unknown_key"
)

// Refused is why a token does not admit its bearer: one of the reasons above.
type Refused struct {
	Reason string
	Detail string
}

func (r *Refused) Error() string { return r.Reason + ": " + r.Detail }

func refuse(reason, format string, a ...any) error {
	return &Refused{Reason: reason, Detail: fmt.Sprintf(format, a...)}
}

type header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitempty"`
	Kid string `json:"kid"`
}

// keySize is the byte size of a P-256 coordinate and of each half of an ES256 signature.
const keySize = 32

// Sign returns a token for c, signed with key under kid.
func Sign(key *ecdsa.PrivateKey, kid string, c Claims) (string, error) {
	h, err := json.Marshal(header{Alg: "ES256", Typ: "JWT", Kid: kid})
	if err != nil {
		return "", err
	}
	p, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	signing := b64(h) + "." + b64(p)
	sum := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 2*keySize)
	r.FillBytes(sig[:keySize])
	s.FillBytes(sig[keySize:])
	return signing + "." + b64(sig), nil
}

// KeyFunc returns the JWK (RFC 7517, as found in the JWK Set) named kid, if there is one.
type KeyFunc func(kid string) (json.RawMessage, bool)

// Want is what a token must say to admit its bearer.
type Want struct {
	Slot, Match, Player string
	Now                 time.Time
}

// Verify checks token against keys and want, and returns its claims. A token that does not admit the player gives
// a *Refused.
func Verify(token string, keys KeyFunc, want Want) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 { // a JWS in compact form: header, claims, signature
		return nil, refuse(BadSignature, "not a JWT")
	}
	var h header
	if err := decode(parts[0], &h); err != nil {
		return nil, refuse(BadSignature, "header: %v", err)
	}
	if h.Alg != "ES256" {
		return nil, refuse(BadSignature, "algorithm %q, want ES256", h.Alg)
	}
	jwk, ok := keys(h.Kid)
	if !ok {
		return nil, refuse(UnknownKey, "no key %q", h.Kid)
	}
	pub, err := ParseJWK(jwk)
	if err != nil {
		return nil, refuse(UnknownKey, "key %q: %v", h.Kid, err)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 2*keySize {
		return nil, refuse(BadSignature, "malformed signature")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(sig[:keySize]), new(big.Int).SetBytes(sig[keySize:])
	if !ecdsa.Verify(pub, sum[:], r, s) {
		return nil, refuse(BadSignature, "the signature does not match key %q", h.Kid)
	}
	var c Claims
	if err := decode(parts[1], &c); err != nil {
		return nil, refuse(BadSignature, "claims: %v", err)
	}
	switch {
	case c.Issuer != Issuer:
		return nil, refuse(BadSignature, "issuer %q", c.Issuer)
	case c.Expires == 0 || !want.Now.Before(time.Unix(c.Expires, 0)):
		return nil, refuse(Expired, "expired at %s", time.Unix(c.Expires, 0).UTC().Format(time.RFC3339))
	case c.Slot != want.Slot:
		return nil, refuse(WrongMatch, "the token is for slot %q", c.Slot)
	case c.Match != want.Match:
		return nil, refuse(WrongMatch, "the token is for match %q", c.Match)
	case c.Player != want.Player:
		return nil, refuse(WrongPlayer, "the token is for player %q", c.Player)
	}
	return &c, nil
}

// JWK is an EC public key as a JSON Web Key.
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	Kid string `json:"kid,omitempty"`
	Alg string `json:"alg,omitempty"`
	Use string `json:"use,omitempty"`
}

// PublicJWK returns pub as a JWK named kid.
func PublicJWK(pub *ecdsa.PublicKey, kid string) (JWK, error) {
	b, err := pub.Bytes() // 0x04 || X || Y
	if err != nil {
		return JWK{}, err
	}
	return JWK{Kty: "EC", Crv: "P-256", X: b64(b[1 : 1+keySize]), Y: b64(b[1+keySize:]), Kid: kid, Alg: "ES256", Use: "sig"}, nil
}

// ParseJWK reads a P-256 public key from a JWK.
func ParseJWK(raw json.RawMessage) (*ecdsa.PublicKey, error) {
	var k JWK
	if err := json.Unmarshal(raw, &k); err != nil {
		return nil, err
	}
	if k.Kty != "EC" || k.Crv != "P-256" {
		return nil, fmt.Errorf("a %s %s key, want EC P-256", k.Kty, k.Crv)
	}
	x, errX := base64.RawURLEncoding.DecodeString(k.X)
	y, errY := base64.RawURLEncoding.DecodeString(k.Y)
	if errX != nil || errY != nil || len(x) != keySize || len(y) != keySize {
		return nil, errors.New("malformed coordinates")
	}
	return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...)) // 0x04: an uncompressed point
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func decode(part string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
