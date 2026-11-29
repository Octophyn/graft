package security

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
)

// Hasher hashes and verifies passwords with PBKDF2-HMAC-SHA256 from the
// standard library (FIPS-approved, no dependencies). The output is
// self-describing, so the iteration count can be raised later and old hashes
// keep verifying; NeedsRehash tells you when to upgrade a stored hash.
//
//	stored, _ := security.DefaultHasher.Hash("correct horse")
//	ok, upgrade, _ := security.DefaultHasher.Verify("correct horse", stored)
type Hasher struct {
	Iterations int // OWASP (2023) recommends 600,000 for PBKDF2-SHA256
	SaltBytes  int
	KeyBytes   int
}

// DefaultHasher uses 600,000 iterations, a 16-byte salt and a 32-byte key.
var DefaultHasher = Hasher{Iterations: 600_000, SaltBytes: 16, KeyBytes: 32}

const hashPrefix = "$pbkdf2-sha256$"

// maxKeyBytes bounds the derived key length a stored hash may ask for, like the
// iteration bound: a hostile stored value must not make a login expensive.
const maxKeyBytes = 256

// Hash returns "$pbkdf2-sha256$i=<n>$<salt>$<key>".
func (h Hasher) Hash(password string) (string, error) {
	if h.Iterations < 100_000 {
		return "", fmt.Errorf("security: refusing to hash with fewer than 100,000 iterations")
	}
	salt := make([]byte, h.SaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, h.Iterations, h.KeyBytes)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return hashPrefix + "i=" + strconv.Itoa(h.Iterations) + "$" + enc.EncodeToString(salt) + "$" + enc.EncodeToString(key), nil
}

// Verify checks password against an encoded hash in constant time. needsRehash
// is true when the hash is valid but weaker than this Hasher's settings: store
// a fresh Hash after a successful login.
func (h Hasher) Verify(password, encoded string) (ok, needsRehash bool, err error) {
	rest, found := strings.CutPrefix(encoded, hashPrefix)
	parts := strings.Split(rest, "$")
	if !found || len(parts) != 3 || !strings.HasPrefix(parts[0], "i=") {
		return false, false, fmt.Errorf("security: unrecognised password hash format")
	}
	iter, err := strconv.Atoi(parts[0][2:])
	if err != nil || iter < 1 || iter > 10_000_000 { // upper bound: a hostile stored value must not hang the login
		return false, false, fmt.Errorf("security: bad iteration count in password hash")
	}
	enc := base64.RawStdEncoding
	salt, err1 := enc.DecodeString(parts[1])
	want, err2 := enc.DecodeString(parts[2])
	if err1 != nil || err2 != nil || len(want) == 0 || len(want) > maxKeyBytes {
		return false, false, fmt.Errorf("security: malformed password hash")
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	if err != nil {
		return false, false, err
	}
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return false, false, nil
	}
	return true, iter < h.Iterations || len(want) < h.KeyBytes, nil
}

// PasswordEncoder hashes passwords and verifies stored hashes. Hasher
// (PBKDF2) implements it; the passwordx module adds bcrypt and argon2id;
// DelegatingEncoder combines several so an application can change algorithm
// without locking out existing users.
type PasswordEncoder interface {
	// Hash returns the encoded hash of password.
	Hash(password string) (string, error)
	// Verify checks password against a stored hash. needsRehash is true when the
	// hash is valid but should be replaced (old algorithm or weak settings).
	Verify(password, stored string) (ok, needsRehash bool, err error)
	// Supports reports whether stored was produced by this encoder's format.
	Supports(stored string) bool
}

// Supports implements PasswordEncoder.
func (h Hasher) Supports(stored string) bool { return strings.HasPrefix(stored, hashPrefix) }

// DelegatingEncoder hashes with one encoder and verifies with whichever
// encoder recognises the stored hash, reporting needsRehash for hashes made by
// any other encoder.
type DelegatingEncoder struct {
	primary PasswordEncoder
	others  []PasswordEncoder
}

// NewDelegatingEncoder returns an encoder that creates hashes with primary and
// still verifies hashes made by others. It panics on a nil primary.
func NewDelegatingEncoder(primary PasswordEncoder, others ...PasswordEncoder) *DelegatingEncoder {
	if primary == nil {
		panic("security: NewDelegatingEncoder needs a primary encoder")
	}
	return &DelegatingEncoder{primary: primary, others: others}
}

// Hash implements PasswordEncoder.
func (d *DelegatingEncoder) Hash(password string) (string, error) { return d.primary.Hash(password) }

// Supports implements PasswordEncoder.
func (d *DelegatingEncoder) Supports(stored string) bool {
	e, _ := d.find(stored)
	return e != nil
}

// find returns the encoder that recognises stored and whether it is the
// primary. (Encoders are not compared with ==: an encoder whose type is not
// comparable, a struct holding a slice, would make that panic.)
func (d *DelegatingEncoder) find(stored string) (e PasswordEncoder, primary bool) {
	if d.primary.Supports(stored) {
		return d.primary, true
	}
	for _, e := range d.others {
		if e != nil && e.Supports(stored) {
			return e, false
		}
	}
	return nil, false
}

// Verify implements PasswordEncoder.
func (d *DelegatingEncoder) Verify(password, stored string) (bool, bool, error) {
	e, primary := d.find(stored)
	if e == nil {
		return false, false, fmt.Errorf("security: unrecognised password hash format")
	}
	ok, rehash, err := e.Verify(password, stored)
	if err != nil || !ok {
		return false, false, err
	}
	return true, rehash || !primary, nil
}
