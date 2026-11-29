package e2e

import (
	"context"
	"errors"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/rpc"
	"github.com/Octophyn/graft/test"
)

const tenantAPI = "/api/v1/samples/tenants"

var tokenCache sync.Map // user -> token: PBKDF2 at 600k iterations is deliberately slow, and every app uses one signing secret

// token logs in through the real security module and returns the bearer token.
func token(t *testing.T, app *test.App, user, pass string) string {
	t.Helper()
	if tok, ok := tokenCache.Load(user); ok {
		return tok.(string)
	}
	var res struct {
		AccessToken string `json:"access_token"`
	}
	app.POST("/api/v1/auth/token").JSON(map[string]string{"username": user, "password": pass}).ExpectStatus(200).JSON(&res)
	tokenCache.Store(user, res.AccessToken)
	return res.AccessToken
}

func TestE2ETenantIsolation(t *testing.T) {
	app := startHarness(t)
	carol := token(t, app, "carol", "carol-pw") // bound to acme
	sam := token(t, app, "sam", "sam-pw")       // support staff
	bob := token(t, app, "bob", "builder")      // logged in, bound to no tenant
	ada := token(t, app, "ada", "lovelace")     // admin

	// a tenant-scoped endpoint refuses a request that names none (and documents that it can)
	app.GET(tenantAPI + "/notes").ExpectStatus(400).ExpectError("TENANT_REQUIRED").ExpectContract()

	// the login names the tenant: no header needed. The repository stamps it on the row.
	var mine TenantNote
	app.POST(tenantAPI + "/notes").Bearer(carol).JSON(map[string]string{"title": "acme secret"}).ExpectStatus(201).ExpectContract().JSON(&mine)
	if mine.TenantID != "acme" || mine.ID == 0 {
		t.Fatalf("%+v", mine)
	}
	// an anonymous caller may name a tenant: for a public endpoint it is only a namespace
	app.POST(tenantAPI + "/notes").Tenant("globex").JSON(map[string]string{"title": "globex note"}).ExpectStatus(201)

	list := func(req *test.Request) []TenantNote {
		var rows []TenantNote
		req.ExpectStatus(200).ExpectContract().JSON(&rows)
		return rows
	}
	if rows := list(app.GET(tenantAPI + "/notes").Bearer(carol)); len(rows) != 1 || rows[0].Title != "acme secret" {
		t.Fatalf("acme sees its own note only: %+v", rows)
	}
	if rows := list(app.GET(tenantAPI + "/notes").Tenant("globex")); len(rows) != 1 || rows[0].Title != "globex note" {
		t.Fatalf("globex sees its own note only: %+v", rows)
	}

	// a caller bound to a tenant cannot act in another, by any route
	app.GET(tenantAPI + "/notes").Bearer(carol).Tenant("globex").ExpectStatus(403).ExpectError("TENANT_MISMATCH").ExpectContract()
	app.POST(tenantAPI + "/notes").Bearer(carol).Tenant("globex").JSON(map[string]string{"title": "planted"}).ExpectStatus(403).ExpectError("TENANT_MISMATCH")

	// a row of another tenant does not exist for you, even by id
	id := "/" + itoa(int(mine.ID))
	app.GET(tenantAPI + "/notes" + id).Tenant("globex").ExpectStatus(404).ExpectError("NOTE_NOT_FOUND")
	app.GET(tenantAPI + "/notes" + id).Bearer(carol).ExpectStatus(200)

	// support staff and admins may name any tenant, but must name one
	if rows := list(app.GET(tenantAPI + "/notes").Bearer(sam).Tenant("acme")); len(rows) != 1 {
		t.Fatalf("%+v", rows)
	}
	if rows := list(app.GET(tenantAPI + "/notes").Bearer(ada).Tenant("globex")); len(rows) != 1 || rows[0].Title != "globex note" {
		t.Fatalf("%+v", rows)
	}
	app.GET(tenantAPI + "/notes").Bearer(sam).ExpectStatus(400).ExpectError("TENANT_REQUIRED")

	// logged in is not the same as a member: bob belongs to no tenant, so he cannot pick one
	app.GET(tenantAPI + "/notes").Bearer(bob).Tenant("acme").ExpectStatus(403).ExpectError("TENANT_NOT_PERMITTED")

	// tenants must exist and be active (tenancy.strict)
	app.GET(tenantAPI + "/notes").Tenant("nowhere").ExpectStatus(404).ExpectError("TENANT_NOT_FOUND")
	app.GET(tenantAPI + "/notes").Tenant("initech").ExpectStatus(403).ExpectError("TENANT_SUSPENDED")
	app.GET(tenantAPI + "/notes").Tenant("../etc").ExpectStatus(400).ExpectError("INVALID_TENANT")

	// the tenant shows up in the documentation of the endpoints that declare it
	d := app.Descriptor()
	found := 0
	for _, e := range d.Endpoints {
		if e.Name == "samples.tenant_notes.list" {
			found++
			if e.Tenant != "required" {
				t.Errorf("the descriptor records the tenant mode: %q", e.Tenant)
			}
		}
	}
	if found != 1 {
		t.Fatal("endpoint missing from the descriptor")
	}
}

func TestE2EDatabasePerTenantAndSettings(t *testing.T) {
	app := startHarness(t)
	add := func(tenant, memo string, amount int) {
		app.POST(tenantAPI + "/ledger").Tenant(tenant).JSON(map[string]any{"memo": memo, "amount": amount}).ExpectStatus(201).ExpectContract()
	}
	add("acme", "acme rent", 1200)
	add("acme", "acme coffee", 4)
	add("globex", "globex rent", 3000)
	rows := func(tenant string) []LedgerEntry {
		var out []LedgerEntry
		app.GET(tenantAPI + "/ledger").Tenant(tenant).ExpectStatus(200).ExpectContract().JSON(&out)
		return out
	}
	if got := rows("acme"); len(got) != 2 || got[0].Memo != "acme rent" {
		t.Fatalf("%+v", got)
	}
	if got := rows("globex"); len(got) != 1 || got[0].Memo != "globex rent" {
		t.Fatalf("each tenant has its own database: %+v", got)
	}
}

func TestE2EUnknownTenantOpensNoDatabase(t *testing.T) {
	app := startHarness(t)
	app.GET(tenantAPI + "/ledger").Tenant("ghost").ExpectStatus(404).ExpectError("TENANT_NOT_FOUND")
	if open := test.Get[*db.TenantDBs](t, app).Open(); len(open) != 0 {
		t.Fatalf("strict mode stops an unknown tenant before a database is created for it: %v", open)
	}
	app.GET(tenantAPI + "/ledger").Tenant("acme").ExpectStatus(200)
	if open := test.Get[*db.TenantDBs](t, app).Open(); len(open) != 1 || open[0] != "acme" {
		t.Fatalf("opened on first use: %v", open)
	}
}

func TestE2EPerTenantSettingsAndCache(t *testing.T) {
	app := startHarness(t)
	brand := func(tenant string) Branding {
		var b Branding
		app.GET(tenantAPI + "/branding").Tenant(tenant).ExpectStatus(200).ExpectContract().JSON(&b)
		return b
	}
	acme := brand("acme")
	if acme.Tenant != "acme" || acme.Name != "Acme Inc" || acme.Limit != 100 || acme.Color != "#2a6df4" {
		t.Fatalf("acme overrides name and limit and inherits the colour: %+v", acme)
	}
	globex := brand("globex")
	if globex.Name != "Graft" || globex.Color != "#c0392b" || globex.Limit != 10 {
		t.Fatalf("globex overrides only the colour: %+v", globex)
	}
	if again := brand("acme"); again.BannerLoads != globex.BannerLoads {
		t.Fatalf("the banner is cached per tenant: asking acme again did not rebuild it (%d then %d loads)", globex.BannerLoads, again.BannerLoads)
	}
	if acme.BannerLoads != 1 || globex.BannerLoads != 2 {
		t.Fatalf("one load per tenant: acme %d, globex %d", acme.BannerLoads, globex.BannerLoads)
	}
}

func TestE2ETenancyOverGRPC(t *testing.T) {
	app := startHarness(t)
	conn, err := test.Get[*rpc.Server](t, app).Conn()
	if err != nil {
		t.Fatal(err)
	}
	whose := rpc.Call[*emptypb.Empty, *wrapperspb.StringValue](conn, greeterService, "WhoseTenant")
	ctx := context.Background()

	if _, err := whose(ctx, &emptypb.Empty{}); !errors.Is(err, errs.BadRequest("TENANT_REQUIRED", "")) || errs.From(err).GRPCCode != int(codes.InvalidArgument) {
		t.Fatalf("a method that declares a tenant refuses a call without one: %v", err)
	}
	named := metadata.AppendToOutgoingContext(ctx, "x-tenant", "acme")
	if out, err := whose(named, &emptypb.Empty{}); err != nil || out.Value != "acme" {
		t.Fatalf("%v %v", out, err)
	}
	carol := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token(t, app, "carol", "carol-pw"))
	if out, err := whose(carol, &emptypb.Empty{}); err != nil || out.Value != "acme" {
		t.Fatalf("the login's claim names the tenant over gRPC too: %v %v", out, err)
	}
	mismatch := metadata.AppendToOutgoingContext(carol, "x-tenant", "globex")
	if _, err := whose(mismatch, &emptypb.Empty{}); !errors.Is(err, errs.Forbidden("TENANT_MISMATCH", "")) || errs.From(err).GRPCCode != int(codes.PermissionDenied) {
		t.Fatalf("the isolation rule holds over gRPC: %v", err)
	}
	suspended := metadata.AppendToOutgoingContext(ctx, "x-tenant", "initech")
	if _, err := whose(suspended, &emptypb.Empty{}); !errors.Is(err, errs.Forbidden("TENANT_SUSPENDED", "")) {
		t.Fatalf("%v", err)
	}
}
