package signing

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// TypeEd25519 is the signature type of plain Ed25519 keys.
const TypeEd25519 = "ed25519"

// ed25519Signature is signatures/ed25519-N.json.
type ed25519Signature struct {
	Type string `json:"type"`
	// KeyID is the hex SHA-256 of the raw public key.
	KeyID string `json:"key_id"`
	// PublicKey is the raw public key, base64. It lets Forge check the
	// signature and pin the key even when no trust source knows it yet;
	// trust is decided separately.
	PublicKey string `json:"public_key"`
	Signature string `json:"signature"`
}

// KeyID returns the fingerprint of a public key: the hex SHA-256 of its raw bytes.
func KeyID(public ed25519.PublicKey) string {
	sum := sha256.Sum256(public)
	return hex.EncodeToString(sum[:])
}

// Ed25519Verifier checks ed25519 signatures.
type Ed25519Verifier struct{}

// Type implements Verifier.
func (Ed25519Verifier) Type() string { return TypeEd25519 }

// Verify implements Verifier.
func (Ed25519Verifier) Verify(_ context.Context, manifest, signature []byte) (*Signer, error) {
	var sig ed25519Signature
	if err := json.Unmarshal(signature, &sig); err != nil {
		return nil, fmt.Errorf("ed25519 signature: %w", err)
	}
	public, err := ParsePublicKey(sig.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("ed25519 signature: %w", err)
	}
	id := KeyID(public)
	if !strings.EqualFold(sig.KeyID, id) {
		return nil, errors.New("ed25519 signature: key_id doesn't match the public key")
	}
	raw, err := base64.StdEncoding.DecodeString(sig.Signature)
	if err != nil {
		return nil, fmt.Errorf("ed25519 signature: %w", err)
	}
	if !ed25519.Verify(public, manifest, raw) {
		return nil, errors.New("ed25519 signature doesn't match the manifest")
	}
	return &Signer{
		Type:      TypeEd25519,
		Identity:  id,
		Display:   "key " + id[:16],
		PublicKey: base64.StdEncoding.EncodeToString(public),
	}, nil
}

// SignEd25519 signs manifest with key and returns the signature file.
func SignEd25519(manifest []byte, key ed25519.PrivateKey) ([]byte, error) {
	public, ok := key.Public().(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("not an ed25519 key")
	}
	sig := ed25519Signature{
		Type:      TypeEd25519,
		KeyID:     KeyID(public),
		PublicKey: base64.StdEncoding.EncodeToString(public),
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, manifest)),
	}
	data, err := json.MarshalIndent(sig, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// ParsePublicKey reads a base64 raw Ed25519 public key. A leading "ed25519 "
// and surrounding space are allowed.
func ParsePublicKey(value string) (ed25519.PublicKey, error) {
	value = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(value), "ed25519 "))
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return nil, fmt.Errorf("public key is not base64: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("public key is %d bytes, want %d", len(raw), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

// GenerateKey writes a new key pair: <base>.pub (base64 public key) and
// <base>.key (PKCS#8 PEM, mode 0600). It refuses, before writing anything,
// when either file (or a symlink by that name) already exists. The public
// key is written first and removed again if the private key can't be
// written, so a failure never leaves a stray private key or a half pair.
// It returns the public key's fingerprint.
func GenerateKey(base string) (string, error) {
	keyPath, pubPath := base+".key", base+".pub"
	for _, path := range []string{keyPath, pubPath} {
		if _, err := os.Lstat(path); err == nil {
			return "", fmt.Errorf("%s already exists; not overwriting it", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(base), 0o755); err != nil {
		return "", err
	}
	if err := writeNewFile(pubPath, []byte(base64.StdEncoding.EncodeToString(public)+"\n"), 0o644); err != nil {
		return "", err
	}
	if err := writeNewFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		_ = os.Remove(pubPath)
		return "", err
	}
	return KeyID(public), nil
}

// writeNewFile creates path (failing if it exists) and writes data, removing
// the file again on any error.
func writeNewFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// LoadPrivateKey reads a PKCS#8 PEM Ed25519 private key.
func LoadPrivateKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s is not a PEM file", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s is not an Ed25519 key", path)
	}
	return key, nil
}
