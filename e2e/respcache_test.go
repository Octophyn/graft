package e2e

import (
	"github.com/Octophyn/graft/cache"
	"github.com/Octophyn/graft/cache/redis"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
)

// The cache module's stores plug into the response cache as they are.
var (
	_ web.ResponseStore = (*redis.Store)(nil)
	_ web.ResponseStore = (*cache.MemoryStore)(nil)
	// and lockout state can be shared through the same stores.
	_ security.LockoutStore = (*redis.Store)(nil)
)
