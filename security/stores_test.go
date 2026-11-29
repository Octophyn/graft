package security_test

import (
	"testing"

	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/security/storetest"
)

func TestMemoryStoresMeetTheirContracts(t *testing.T) {
	t.Parallel()
	t.Run("session", func(t *testing.T) {
		t.Parallel()
		storetest.SessionStore(t, func(*testing.T) security.SessionStore { return security.NewMemorySessionStore() })
	})
	t.Run("remember", func(t *testing.T) {
		t.Parallel()
		storetest.RememberStore(t, func(*testing.T) security.RememberStore { return security.NewMemoryRememberStore() })
	})
	t.Run("one-time", func(t *testing.T) {
		t.Parallel()
		storetest.OneTimeStore(t, func(*testing.T) security.OneTimeStore { return security.NewMemoryOneTimeStore() })
	})
}
