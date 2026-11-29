package operator

// auth.go — the operator credential. The module keeps only the SHA-256 of each operator key (TM_OPERATOR_KEY_HASHES, comma separated, at most MaxKeys): a presented key is hashed and
// compared with EVERY configured hash in constant time, with no early exit, so neither the comparison nor the number of keys leaks which one matched. Listing two hashes is the rotation
// (add the new, move the platform, remove the old). A key is a distinct credential from a caller's api_callers key and from the front-door token: it authenticates this subtree and nothing
// else, and neither of those authenticates here (the handlers below only ever ask this file).

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"
)

// MaxKeys is the most hashes the environment may list (two is a rotation; four leaves room for a mistake).
const MaxKeys = 4

// KeyHash is the SHA-256 of one operator key.
type KeyHash [sha256.Size]byte

// ParseKeyHashes parses the value of TM_OPERATOR_KEY_HASHES. Empty (or only separators and white space) means no key is configured: the subtree is disabled, which is not an error. A
// malformed entry IS an error (a typo in a rotation entry must stop the process, not silently leave one key active) and the message names only its position, never its text. Duplicates
// collapse.
func ParseKeyHashes(raw string) ([]KeyHash, error) {
	var out []KeyHash
	seen := map[KeyHash]bool{}
	n := 0
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		n++
		if len(part) != 2*sha256.Size {
			return nil, fmt.Errorf("operator: entry %d of the operator key hash list is not 64 hexadecimal characters", n)
		}
		b, err := hex.DecodeString(part)
		if err != nil {
			return nil, fmt.Errorf("operator: entry %d of the operator key hash list is not 64 hexadecimal characters", n)
		}
		var h KeyHash
		copy(h[:], b)
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	if len(out) > MaxKeys {
		return nil, fmt.Errorf("operator: the operator key hash list has %d entries, at most %d are allowed", len(out), MaxKeys)
	}
	return out, nil
}

// HashKey is the digest an operator key is listed under (the tools and the tests use it; the module never sees the key at rest).
func HashKey(key string) KeyHash { return sha256.Sum256([]byte(key)) }

// String is the hex form (what goes in the environment).
func (h KeyHash) String() string { return hex.EncodeToString(h[:]) }

// keyID is the audit's short name of a key: the first 8 hex characters of its hash. It identifies WHICH key called during a rotation and reveals nothing usable.
func (h KeyHash) keyID() string { return hex.EncodeToString(h[:4]) }

type authenticator struct{ hashes []KeyHash }

// match reports whether presented is one of the configured keys and, if so, its keyID. Every configured hash is compared whatever the earlier ones said.
func (a *authenticator) match(presented string) (keyID string, ok bool) {
	if presented == "" || len(a.hashes) == 0 {
		return "", false
	}
	sum := sha256.Sum256([]byte(presented))
	matched := -1
	for i, h := range a.hashes {
		if subtle.ConstantTimeCompare(sum[:], h[:]) == 1 {
			matched = i
		}
	}
	if matched < 0 {
		return "", false
	}
	return a.hashes[matched].keyID(), true
}

// bearerToken extracts the token of `Authorization: Bearer <t>` (the scheme case-insensitive, as RFC 9110 says and as the callers' surface does) or "" for anything else: a scheme-less
// credential is no credential.
func bearerToken(h string) string {
	const prefix = "bearer "
	h = strings.TrimSpace(h)
	if len(h) < len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(h[len(prefix):])
}
