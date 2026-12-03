// Package signing signs app packages and decides whom to trust.
//
// A signature covers the exact bytes of a package's manifest.json, which
// lists the SHA-256 of every other file, so one signature covers the whole
// package. Signatures are files under signatures/, each a JSON object with a
// "type". Signature types are pluggable: a Verifier checks one type and
// reports who signed. Verifying proves only that some key or identity signed;
// Evaluate then asks the trust sources (the trust store, the publisher's
// domain, and the pin from an earlier install) whether that signer may sign
// this app id.
package signing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// Signer is who made a signature, as proven by its verifier.
type Signer struct {
	// Type is the signature type, such as "ed25519" or "sigstore".
	Type string `json:"type"`
	// Identity is what pins and trust entries match: a key fingerprint, or
	// "<issuer>|<subject>" for Sigstore.
	Identity string `json:"identity"`
	// Display is what people see: an email, a CI workflow, a key fingerprint.
	Display string `json:"display"`
	// Issuer and Subject are set for Sigstore signers.
	Issuer  string `json:"issuer,omitempty"`
	Subject string `json:"subject,omitempty"`
	// SourceRepository and SourceRef are the repository and git ref a CI
	// signature was made from (Fulcio certificate extensions). For GitHub
	// Actions the subject names the workflow file that ran, which a
	// reusable workflow shares with every repository that calls it; these
	// name the repository that triggered the run.
	SourceRepository string `json:"source_repository,omitempty"`
	SourceRef        string `json:"source_ref,omitempty"`
	// PublicKey is set for key signers (base64 of the raw key).
	PublicKey string `json:"public_key,omitempty"`
}

// Verifier checks one signature type.
type Verifier interface {
	Type() string
	// Verify checks one signature file over manifest and returns who signed.
	// It checks cryptography only; whether to trust the signer is decided by
	// Evaluate. It returns an error wrapping ErrCannotCheck when it couldn't
	// check at all (for example, no network for Sigstore's trusted root).
	Verify(ctx context.Context, manifest, signature []byte) (*Signer, error)
}

// ErrCannotCheck marks a signature that couldn't be checked, as opposed to
// one that is wrong.
var ErrCannotCheck = errors.New("signature could not be checked")

var (
	verifiersMu sync.RWMutex
	verifiers   = map[string]Verifier{}
)

// Register adds a verifier for its type, replacing any earlier one.
func Register(v Verifier) {
	verifiersMu.Lock()
	defer verifiersMu.Unlock()
	verifiers[v.Type()] = v
}

// VerifierFor returns the verifier for a type, or nil.
func VerifierFor(kind string) Verifier {
	verifiersMu.RLock()
	defer verifiersMu.RUnlock()
	return verifiers[kind]
}

func init() {
	Register(Ed25519Verifier{})
	Register(NewSigstoreVerifier(nil))
}

// SignatureType reads a signature file's "type".
func SignatureType(signature []byte) (string, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(signature, &head); err != nil {
		return "", fmt.Errorf("not a signature file: %w", err)
	}
	if head.Type == "" {
		return "", errors.New("signature file has no type")
	}
	return head.Type, nil
}

// Checked is the result of verifying one signature file.
type Checked struct {
	File   string  `json:"file"`
	Type   string  `json:"type"`
	Signer *Signer `json:"signer,omitempty"`
	// Error is set when the signature is wrong, or couldn't be checked
	// (Unchecked), or has an unknown type (Unknown).
	Error     string `json:"error,omitempty"`
	Unchecked bool   `json:"unchecked,omitempty"`
	Unknown   bool   `json:"unknown,omitempty"`
}

// VerifyAll checks every signature file over manifest. signatures maps a
// package path to the file's bytes.
func VerifyAll(ctx context.Context, manifest []byte, signatures map[string][]byte) []Checked {
	names := make([]string, 0, len(signatures))
	for name := range signatures {
		names = append(names, name)
	}
	sort.Strings(names)
	results := make([]Checked, 0, len(names))
	for _, name := range names {
		result := Checked{File: name}
		kind, err := SignatureType(signatures[name])
		if err != nil {
			result.Error = err.Error()
			results = append(results, result)
			continue
		}
		result.Type = kind
		verifier := VerifierFor(kind)
		if verifier == nil {
			result.Unknown = true
			result.Error = fmt.Sprintf("unknown signature type %q, ignored", kind)
			results = append(results, result)
			continue
		}
		signer, err := verifier.Verify(ctx, manifest, signatures[name])
		if err != nil {
			result.Error = err.Error()
			result.Unchecked = errors.Is(err, ErrCannotCheck)
		} else {
			result.Signer = signer
		}
		results = append(results, result)
	}
	return results
}
