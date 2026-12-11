package jointoken

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func newKey(t *testing.T, kid string) (*ecdsa.PrivateKey, json.RawMessage) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk, err := PublicJWK(&k.PublicKey, kid)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(jwk)
	return k, raw
}

// TestVerify: a token admits exactly its player, match and slot until it expires, under a known key, and each
// other case gets the contract's reason (plan P1.2 D22).
func TestVerify(t *testing.T) {
	key, jwk := newKey(t, "k1")
	other, _ := newKey(t, "k1")
	now := time.Now()
	keys := func(kid string) (json.RawMessage, bool) { return jwk, kid == "k1" }
	good := Claims{Issuer: Issuer, Slot: "s1", Player: "p1", Match: "m1", IssuedAt: now.Unix(), Expires: now.Add(time.Hour).Unix()}
	want := Want{Slot: "s1", Match: "m1", Player: "p1", Now: now}
	sign := func(k *ecdsa.PrivateKey, kid string, c Claims) string {
		tok, err := Sign(k, kid, c)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	if c, err := Verify(sign(key, "k1", good), keys, want); err != nil || c.Player != "p1" {
		t.Fatalf("a good token: %v", err)
	}
	with := func(f func(*Claims)) Claims { c := good; f(&c); return c }
	tampered := sign(key, "k1", good)
	parts := strings.Split(tampered, ".")
	forged, _ := json.Marshal(with(func(c *Claims) { c.Player = "p2" }))
	parts[1] = base64.RawURLEncoding.EncodeToString(forged)
	for name, c := range map[string]struct {
		token, reason string
		want          Want
	}{
		"other key":       {sign(other, "k1", good), BadSignature, want},
		"unknown key":     {sign(key, "k2", good), UnknownKey, want},
		"tampered":        {strings.Join(parts, "."), BadSignature, Want{Slot: "s1", Match: "m1", Player: "p2", Now: now}},
		"not a JWT":       {"not-a-seat-token", BadSignature, want},
		"expired":         {sign(key, "k1", with(func(c *Claims) { c.Expires = now.Add(-time.Second).Unix() })), Expired, want},
		"no expiry":       {sign(key, "k1", with(func(c *Claims) { c.Expires = 0 })), Expired, want},
		"other match":     {sign(key, "k1", with(func(c *Claims) { c.Match = "m2" })), WrongMatch, want},
		"other slot":      {sign(key, "k1", with(func(c *Claims) { c.Slot = "s2" })), WrongMatch, want},
		"other player":    {sign(key, "k1", with(func(c *Claims) { c.Player = "p2" })), WrongPlayer, want},
		"other issuer":    {sign(key, "k1", with(func(c *Claims) { c.Issuer = "someone" })), BadSignature, want},
		"alg none":        {base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"k1"}`)) + "." + parts[1] + ".", BadSignature, want},
		"short signature": {strings.Join(append(strings.Split(sign(key, "k1", good), ".")[:2], "AAAA"), "."), BadSignature, want},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Verify(c.token, keys, c.want)
			var r *Refused
			if !errors.As(err, &r) || r.Reason != c.reason {
				t.Errorf("got %v, want %s", err, c.reason)
			}
		})
	}
}

func TestParseJWKRejectsOtherKeys(t *testing.T) {
	for _, raw := range []string{`{"kty":"RSA"}`, `{"kty":"EC","crv":"P-384","x":"AA","y":"AA"}`,
		`{"kty":"EC","crv":"P-256","x":"AA","y":"AA"}`, `not json`} {
		if _, err := ParseJWK(json.RawMessage(raw)); err == nil {
			t.Errorf("%s: accepted", raw)
		}
	}
	// a point not on the curve
	off := `{"kty":"EC","crv":"P-256","x":"` + base64.RawURLEncoding.EncodeToString(make([]byte, 32)) + `","y":"` +
		base64.RawURLEncoding.EncodeToString(append(make([]byte, 31), 1)) + `"}`
	if _, err := ParseJWK(json.RawMessage(off)); err == nil {
		t.Error("a point off the curve was accepted")
	}
}
