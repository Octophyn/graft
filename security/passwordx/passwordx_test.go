package passwordx

import (
	"strings"
	"testing"

	"github.com/Octophyn/graft/security"
)

var (
	_ security.PasswordEncoder = Bcrypt{}
	_ security.PasswordEncoder = Argon2id{}
)

func TestBcrypt(t *testing.T) {
	b := Bcrypt{Cost: 10}
	h, err := b.Hash("correct horse")
	if err != nil || !b.Supports(h) {
		t.Fatal(h, err)
	}
	if ok, re, err := b.Verify("correct horse", h); !ok || re || err != nil {
		t.Fatal(ok, re, err)
	}
	if ok, _, _ := b.Verify("wrong", h); ok {
		t.Fatal("wrong password accepted")
	}
	if ok, re, _ := (Bcrypt{Cost: 11}).Verify("correct horse", h); !ok || !re {
		t.Fatal("lower cost must ask for rehash")
	}
	if _, err := b.Hash(strings.Repeat("a", 73)); err == nil {
		t.Fatal("73-byte password must be refused")
	}
	if _, err := (Bcrypt{Cost: 4}).Hash("x"); err == nil {
		t.Fatal("weak cost must be refused")
	}
}

func TestArgon2id(t *testing.T) {
	a := Argon2id{MemoryKiB: 19 * 1024, Time: 2, Threads: 1}
	h, err := a.Hash("correct horse")
	if err != nil || !a.Supports(h) {
		t.Fatal(h, err)
	}
	if ok, re, err := a.Verify("correct horse", h); !ok || re || err != nil {
		t.Fatal(ok, re, err)
	}
	if ok, _, _ := a.Verify("wrong", h); ok {
		t.Fatal("wrong password accepted")
	}
	if ok, re, _ := (Argon2id{MemoryKiB: 32 * 1024, Time: 2, Threads: 1}).Verify("correct horse", h); !ok || !re {
		t.Fatal("weaker parameters must ask for rehash")
	}
	for _, bad := range []string{"$argon2id$v=19$m=999999999,t=1,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5", "$argon2id$junk", "$argon2id$v=19$m=1,t=0,p=1$x$y"} {
		if _, _, err := a.Verify("x", bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
	if _, err := (Argon2id{MemoryKiB: 1024}).Hash("x"); err == nil {
		t.Fatal("weak parameters must be refused")
	}
}

func TestMigrationWithDelegating(t *testing.T) {
	old, _ := Bcrypt{Cost: 10}.Hash("pw")
	d := security.NewDelegatingEncoder(Argon2id{MemoryKiB: 19 * 1024, Time: 2, Threads: 1}, Bcrypt{Cost: 10}, security.DefaultHasher)
	ok, rehash, err := d.Verify("pw", old)
	if !ok || !rehash || err != nil {
		t.Fatal(ok, rehash, err)
	}
	nh, _ := d.Hash("pw")
	if ok, rehash, _ := d.Verify("pw", nh); !ok || rehash {
		t.Fatal("new hash must verify without rehash")
	}
}
