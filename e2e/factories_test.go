package e2e

import (
	"github.com/Octophyn/graft/db/dbtest"
	"github.com/Octophyn/graft/test"
)

// test.Factory is what dbtest.Create takes (the two live in separate modules).
var _ dbtest.Builder[struct{}] = (*test.Factory[struct{}])(nil)
