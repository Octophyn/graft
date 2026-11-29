// Package passwordx adds bcrypt and Argon2id password encoders to Graft's
// security module. Both implement security.PasswordEncoder, so they work with
// security.NewDelegatingEncoder: hash new passwords with one, keep verifying
// (and upgrading) hashes made by another.
//
// This module is pre-1.0: its API may change in a minor release.
package passwordx

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"
)

// Bcrypt hashes with bcrypt. Cost is the work factor (default 12). bcrypt
// reads only the first 72 bytes of a password; Hash refuses longer ones rather
// than silently ignore the rest.
type Bcrypt struct{ Cost int }

func (b Bcrypt) cost() int {
	if b.Cost == 0 {
		return 12
	}
	return b.Cost
}

// Hash implements security.PasswordEncoder.
func (b Bcrypt) Hash(password string) (string, error) {
	if len(password) > 72 {
		return "", errors.New("passwordx: bcrypt cannot hash a password longer than 72 bytes")
	}
	if c := b.cost(); c < 10 || c > bcrypt.MaxCost {
		return "", fmt.Errorf("passwordx: bcrypt cost %d is outside 10..%d", c, bcrypt.MaxCost)
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), b.cost())
	return string(h), err
}

// Supports implements security.PasswordEncoder.
func (Bcrypt) Supports(stored string) bool {
	return strings.HasPrefix(stored, "$2a$") || strings.HasPrefix(stored, "$2b$") || strings.HasPrefix(stored, "$2y$")
}

// Verify implements security.PasswordEncoder.
func (b Bcrypt) Verify(password, stored string) (ok, needsRehash bool, err error) {
	if len(password) > 72 {
		return false, false, nil
	}
	switch e := bcrypt.CompareHashAndPassword([]byte(stored), []byte(password)); {
	case e == nil:
		c, cerr := bcrypt.Cost([]byte(stored))
		return true, cerr == nil && c < b.cost(), nil
	case errors.Is(e, bcrypt.ErrMismatchedHashAndPassword):
		return false, false, nil
	default:
		return false, false, e
	}
}

// Argon2id hashes with Argon2id (RFC 9106). The zero value uses the second
// recommended option of RFC 9106 section 4 (memory 64 MiB, 3 passes,
// 4 lanes), a 16-byte salt and a 32-byte key. Output is the PHC string
// "$argon2id$v=19$m=65536,t=3,p=4$salt$key".
type Argon2id struct {
	MemoryKiB uint32
	Time      uint32
	Threads   uint8
	SaltBytes int
	KeyBytes  uint32
}

func (a Argon2id) params() Argon2id {
	if a.MemoryKiB == 0 {
		a.MemoryKiB = 64 * 1024
	}
	if a.Time == 0 {
		a.Time = 3
	}
	if a.Threads == 0 {
		a.Threads = 4
	}
	if a.SaltBytes == 0 {
		a.SaltBytes = 16
	}
	if a.KeyBytes == 0 {
		a.KeyBytes = 32
	}
	return a
}

const argonPrefix = "$argon2id$"

// Hash implements security.PasswordEncoder.
func (a Argon2id) Hash(password string) (string, error) {
	a = a.params()
	if a.MemoryKiB < 19*1024 || a.Time < 1 || a.SaltBytes < 16 || a.KeyBytes < 16 {
		return "", errors.New("passwordx: argon2id parameters are below the OWASP minimum (19 MiB, 16-byte salt and key)")
	}
	salt := make([]byte, a.SaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, a.Time, a.MemoryKiB, a.Threads, a.KeyBytes)
	e := base64.RawStdEncoding
	return fmt.Sprintf("%sv=%d$m=%d,t=%d,p=%d$%s$%s", argonPrefix, argon2.Version, a.MemoryKiB, a.Time, a.Threads, e.EncodeToString(salt), e.EncodeToString(key)), nil
}

// Supports implements security.PasswordEncoder.
func (Argon2id) Supports(stored string) bool { return strings.HasPrefix(stored, argonPrefix) }

// maxArgonMemoryKiB bounds what a stored hash may ask for, so a corrupted or
// hostile value cannot make a login allocate gigabytes.
const maxArgonMemoryKiB = 1 << 20

// Verify implements security.PasswordEncoder.
func (a Argon2id) Verify(password, stored string) (ok, needsRehash bool, err error) {
	parts := strings.Split(stored, "$") // "", argon2id, v=19, m=..,t=..,p=.., salt, key
	if len(parts) != 6 || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return false, false, errors.New("passwordx: unrecognised argon2id hash")
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil || m == 0 || m > maxArgonMemoryKiB || t == 0 || t > 100 || p == 0 {
		return false, false, errors.New("passwordx: bad argon2id parameters")
	}
	e := base64.RawStdEncoding
	salt, err1 := e.DecodeString(parts[4])
	want, err2 := e.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) < 16 || len(want) > 1024 || len(salt) < 8 {
		return false, false, errors.New("passwordx: malformed argon2id hash")
	}
	got := argon2.IDKey([]byte(password), salt, t, m, p, uint32(len(want)))
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return false, false, nil
	}
	cur := a.params()
	return true, m < cur.MemoryKiB || t < cur.Time || uint32(len(want)) < cur.KeyBytes, nil
}
