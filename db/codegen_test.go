package db

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/Octophyn/graft"
)

// What graft generate emits for a struct, written by hand.
type cgRow struct {
	ID       int64
	Customer string
	IDs      []int64 `db:"ids"`
}

var cgUsed atomic.Int32

func cgField(v *cgRow, n string) any {
	cgUsed.Add(1)
	switch n {
	case "id":
		return &v.ID
	case "customer":
		return &v.Customer
	case "ids":
		return &v.IDs
	}
	return nil
}

func cgValue(v *cgRow, n string) (any, bool) {
	switch n {
	case "id":
		return v.ID, true
	case "customer":
		return v.Customer, true
	case "ids":
		return v.IDs, true
	}
	return nil, false
}

func cgList(v *cgRow, n string) ([]any, bool) {
	if n == "ids" {
		out := make([]any, len(v.IDs))
		for i, x := range v.IDs {
			out[i] = x
		}
		return out, true
	}
	return nil, false
}

type cgStale struct {
	ID       int64
	Customer string
}

var (
	cgList1 = Many[cgRow, cgRow]("CgList")
	cgStal  = Many[NoParams, cgStale]("CgStale")
)

func TestGeneratedRowCodecIsUsedAndCheckedAgainstReflection(t *testing.T) {
	if codegenOff {
		t.Skip("GRAFT_NO_CODEGEN: the reflective path is what is under test")
	}
	RegisterRowCodec(RowCodec[cgRow]{Field: cgField, Value: cgValue, List: cgList})
	// A stale codec: "customer" points at the wrong field.
	RegisterRowCodec(RowCodec[cgStale]{
		Field: func(v *cgStale, n string) any {
			switch n {
			case "id", "customer":
				return &v.ID
			}
			return nil
		},
		Value: func(v *cgStale, n string) (any, bool) { return v.ID, n == "id" || n == "customer" },
		List:  func(*cgStale, string) ([]any, bool) { return nil, false },
	})
	if rowCodec[cgRow]() == nil {
		t.Fatal("a codec that agrees with reflection is used")
	}
	if rowCodec[cgStale]() != nil {
		t.Fatal("a codec that disagrees falls back to reflection")
	}

	d, err := namedDB(t, `-- name: CgList :many
SELECT id, customer FROM orders WHERE tenant_id = :tenant AND (customer = :customer OR id IN (:ids)) ORDER BY id;

-- name: CgStale :many
-- graft: tenant=off
SELECT id, customer FROM orders ORDER BY id;`)
	if err != nil {
		t.Fatal(err)
	}
	acme := graft.WithTenant(context.Background(), "acme")
	exec(t, d, "INSERT INTO orders (tenant_id, customer, total) VALUES ('acme', 'ada', 1), ('acme', 'bob', 2), ('acme', 'cy', 3)")
	before := cgUsed.Load()
	got, err := cgList1.Run(acme, d, cgRow{Customer: "ada", IDs: []int64{3}})
	if err != nil || len(got) != 2 || got[0].Customer != "ada" || got[1].Customer != "cy" {
		t.Fatalf("%+v %v", got, err)
	}
	if cgUsed.Load() == before {
		t.Fatal("rows were read through the generated code")
	}
	st, err := cgStal.Run(context.Background(), d, NoParams{})
	if err != nil || len(st) != 3 || st[1].Customer != "bob" {
		t.Fatalf("the stale codec is not used: reflection reads correctly: %+v %v", st, err)
	}
}
