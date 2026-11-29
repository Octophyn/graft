package webauthn

import (
	"bytes"
	"context"
	"errors"
	"sync"

	wa "github.com/go-webauthn/webauthn/webauthn"
)

// Account links a WebAuthn user handle to the application's subject. The handle
// is random and opaque (never the subject itself), as the specification
// requires.
type Account struct {
	Handle      []byte
	Subject     string
	Name        string
	DisplayName string
}

// Store keeps passkey accounts and credentials. Implementations must be safe for
// concurrent use.
type Store interface {
	// AccountBySubject and AccountByHandle return ok=false when none exists.
	AccountBySubject(ctx context.Context, subject string) (Account, bool, error)
	AccountByHandle(ctx context.Context, handle []byte) (Account, bool, error)
	// SaveAccount creates an account (first passkey of a subject).
	SaveAccount(ctx context.Context, a Account) error
	// Credentials returns every credential of the account.
	Credentials(ctx context.Context, handle []byte) ([]wa.Credential, error)
	// AddCredential stores a new credential and fails if its ID already exists.
	AddCredential(ctx context.Context, handle []byte, c wa.Credential) error
	// UpdateCredential stores a credential's new signature counter and flags.
	UpdateCredential(ctx context.Context, handle []byte, c wa.Credential) error
}

// MemoryStore is an in-process Store for tests and development.
type MemoryStore struct {
	mu    sync.Mutex
	byH   map[string]Account
	byS   map[string]Account
	creds map[string][]wa.Credential
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{byH: map[string]Account{}, byS: map[string]Account{}, creds: map[string][]wa.Credential{}}
}

// AccountBySubject implements Store.
func (s *MemoryStore) AccountBySubject(_ context.Context, subject string) (Account, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.byS[subject]
	return a, ok, nil
}

// AccountByHandle implements Store.
func (s *MemoryStore) AccountByHandle(_ context.Context, h []byte) (Account, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.byH[string(h)]
	return a, ok, nil
}

// SaveAccount implements Store.
func (s *MemoryStore) SaveAccount(_ context.Context, a Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.byS[a.Subject]; dup {
		return errors.New("webauthn: account exists")
	}
	s.byH[string(a.Handle)], s.byS[a.Subject] = a, a
	return nil
}

// Credentials implements Store.
func (s *MemoryStore) Credentials(_ context.Context, h []byte) ([]wa.Credential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]wa.Credential(nil), s.creds[string(h)]...), nil
}

// AddCredential implements Store.
func (s *MemoryStore) AddCredential(_ context.Context, h []byte, c wa.Credential) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, list := range s.creds {
		for _, x := range list {
			if bytes.Equal(x.ID, c.ID) {
				return errors.New("webauthn: credential already registered")
			}
		}
	}
	s.creds[string(h)] = append(s.creds[string(h)], c)
	return nil
}

// UpdateCredential implements Store.
func (s *MemoryStore) UpdateCredential(_ context.Context, h []byte, c wa.Credential) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.creds[string(h)]
	for i := range list {
		if bytes.Equal(list[i].ID, c.ID) {
			list[i] = c
			return nil
		}
	}
	return errors.New("webauthn: unknown credential")
}
