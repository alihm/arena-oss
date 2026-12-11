package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/nats-io/nkeys"
)

// keyFile is the agent's nkey seed in its state folder, readable by the agent alone.
const keyFile = "identity.nk"

// identity is the agent's key pair: agentgw records its public half for the slot at bootstrap and admits later
// connections that sign NATS's nonce with it (arena plan P1.2 D19).
type identity struct {
	kp      nkeys.KeyPair
	public  string
	created bool // made at this start: agentgw does not know it yet
}

// loadIdentity reads the key kept in dir, or makes one and keeps it there.
func loadIdentity(dir string) (*identity, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, keyFile)
	seed, err := os.ReadFile(path)
	created := false
	switch {
	case errors.Is(err, fs.ErrNotExist):
		kp, err := nkeys.CreateUser()
		if err != nil {
			return nil, err
		}
		if seed, err = kp.Seed(); err != nil {
			return nil, err
		}
		// Written to a temporary file and renamed, so a crash never leaves half a key.
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, seed, 0o600); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, path); err != nil {
			return nil, err
		}
		created = true
	case err != nil:
		return nil, err
	}
	kp, err := nkeys.FromSeed(bytes.TrimSpace(seed))
	if err != nil {
		return nil, fmt.Errorf("agent: %s holds no key: %w", path, err)
	}
	public, err := kp.PublicKey()
	if err != nil {
		return nil, err
	}
	return &identity{kp: kp, public: public, created: created}, nil
}

// sign signs NATS's nonce.
func (i *identity) sign(nonce []byte) ([]byte, error) { return i.kp.Sign(nonce) }
