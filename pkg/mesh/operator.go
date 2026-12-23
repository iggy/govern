package mesh

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// operatorIDPrefix marks an operator public key so it can't be confused with a
// node PeerID (both are Ed25519 keys).
const operatorIDPrefix = "govop:"

// ErrNoOperatorKey is returned when an operator key file doesn't exist.
var ErrNoOperatorKey = errors.New("no operator key")

// OperatorID is the printable form of an operator public key:
// "govop:" + unpadded base64url of the 32-byte Ed25519 public key.
func OperatorID(pub ed25519.PublicKey) string {
	return operatorIDPrefix + base64.RawURLEncoding.EncodeToString(pub)
}

// ParseOperatorID decodes an operator ID back into a public key.
func ParseOperatorID(id string) (ed25519.PublicKey, error) {
	rest, ok := strings.CutPrefix(id, operatorIDPrefix)
	if !ok {
		return nil, fmt.Errorf("operator id %q: missing %q prefix", id, operatorIDPrefix)
	}
	raw, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return nil, fmt.Errorf("operator id %q: %w", id, err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("operator id %q: wrong key length %d", id, len(raw))
	}
	return ed25519.PublicKey(raw), nil
}

// verifyOperatorSig checks sig over domain+data with the key named by id.
func verifyOperatorSig(id, domain string, data, sig []byte) error {
	pub, err := ParseOperatorID(id)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, append([]byte(domain), data...), sig) {
		return ErrBadSignature
	}
	return nil
}

// operatorKeyHeader prefixes the key file contents.
const operatorKeyHeader = "govern-operator-key-v1:"

// LoadOperatorKey reads an operator private key written by
// CreateOperatorKey. A missing file returns an error wrapping ErrNoOperatorKey.
func LoadOperatorKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w at %s (create one with `govern mesh operator init`)", ErrNoOperatorKey, path)
	}
	if err != nil {
		return nil, fmt.Errorf("read operator key: %w", err)
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(string(data)), operatorKeyHeader)
	if !ok {
		return nil, fmt.Errorf("%s is not a govern operator key", path)
	}
	seed, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("%s: malformed operator key", path)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// CreateOperatorKey generates a new operator key and writes it to path with
// mode 0600. It refuses to overwrite an existing file.
func CreateOperatorKey(path string) (ed25519.PrivateKey, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate operator key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create key dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("write operator key: %w", err)
	}
	_, err = fmt.Fprintf(f, "%s%s\n", operatorKeyHeader, base64.RawURLEncoding.EncodeToString(priv.Seed()))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("write operator key: %w", err)
	}
	return priv, nil
}

// OperatorIDOf returns the operator ID of a private key.
func OperatorIDOf(key ed25519.PrivateKey) string {
	return OperatorID(key.Public().(ed25519.PublicKey))
}
