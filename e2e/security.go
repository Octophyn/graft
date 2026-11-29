package e2e

// Authentication and authorisation (graft/security).
//
//   - security.Module() verifies bearer JWTs (config: security.jwt.secret) and
//     enforces the Auth declared on endpoints: web.Authenticated() needs a
//     valid login, web.Scopes("a:r","a:w") needs every scope (permission) listed
//     and web.Roles("admin") every role. web.AnyScopes / web.AnyRoles need at
//     least one, and .Via("jwt","apikey") limits which authenticators may call.
//     A missing login is 401, a missing scope, role or wrong source 403, and a
//     bad token is 401 even on open endpoints. Declaring Auth with no security
//     module installed makes startup fail.
//   - security.WithCatalog defines the valid roles and permissions; startup
//     fails if an endpoint declares one that is not defined (try changing
//     "reports:read" below to "report:read").
//   - POST /api/v1/auth/token logs in with a password checked against a PBKDF2
//     hash and returns a signed token (security.Issuer).
//   - APIKeys adds machine access with a static key.
//   - The identity is in the context: graft.IdentityFrom(ctx).

import (
	"context"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
)

// demoAccount is a stand-in for a users table. Passwords are never stored,
// only salted PBKDF2 hashes (security.DefaultHasher).
type demoAccount struct {
	roles, scopes []string
	passwordHash  string
	tenant        string // bound to a tenant: the token carries it, and cannot act in another (see tenants.go)
}

var demoAccounts = map[string]demoAccount{
	"ada": {roles: []string{"admin"}, scopes: []string{"users:write"},
		passwordHash: "$pbkdf2-sha256$i=600000$Plrs75H2i1NDTkWSDsE4fQ$7sMf+tGZVZpWHKZMDTOvMhs7ffFQCjVr2mHp2UmjXpE"}, // "lovelace"
	"bob": {roles: []string{"user"},
		passwordHash: "$pbkdf2-sha256$i=600000$rEHxw9mnSj95Olb0U5GdZQ$6qtAeZmVggHqGvAsGkhoykRWquIcqxz0ILIma1fc8vQ"}, // "builder"
	// members of one tenant each: their tokens carry the tenant
	"carol": {roles: []string{"user"}, tenant: "acme",
		passwordHash: "$pbkdf2-sha256$i=600000$6RatyQm3ZaumFDx3vjw4Wg$UXugmUQM92VOHd2C8EGAgKiyNuGudspKOdr35h0SHDM"}, // "carol-pw"
	"dave": {roles: []string{"user"}, tenant: "globex",
		passwordHash: "$pbkdf2-sha256$i=600000$dhCLw9Ull47ZXsy0L8Wv4g$GC3N1+OBbcjQ3TSYKzobyrxokImS62RJxNuArPLNVN0"}, // "dave-pw"
	// support staff: not bound to a tenant, allowed to act in any (tenancy.cross_tenant_roles)
	"sam": {roles: []string{"support"},
		passwordHash: "$pbkdf2-sha256$i=600000$0wvDPtZcL8yc/1oSsL/Cpg$ZeExNlxt6glXNSA9MgIKc/cONVNFxDtBpDqfe18TDjI"}, // "sam-pw"
}

// unknownUserHash makes a login for a non-existent user cost the same as a real
// one, so response time does not reveal which usernames exist.
const unknownUserHash = "$pbkdf2-sha256$i=600000$BP0GCf1qKE6VOUsN5UeXQw$eUPtGWKAqXSwulH/u2thKV19zI9AkyuMUQts2UOFDpc"

var errInvalidLogin = errs.Unauthorized("INVALID_LOGIN", "wrong username or password")

type LoginBody struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (b *LoginBody) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&b.Username).Required().MaxLen(64).Example("ada"),
		web.Field(&b.Password).Required().MaxLen(256).Example("lovelace"),
	}
}

type LoginReq struct{ Body web.Body[LoginBody] }

type TokenRes struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
}

type WhoAmI struct {
	Subject   string   `json:"subject"`
	Roles     []string `json:"roles"`
	Tenant    string   `json:"tenant,omitempty"`
	RequestID string   `json:"request_id"`
}

func (w *WhoAmI) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&w.Subject).Doc("Authenticated principal").Example("ada"),
		web.Field(&w.Tenant).Doc("From the X-Tenant header, when present"),
		web.Field(&w.RequestID).Doc("Correlates with the X-Request-Id response header and the logs"),
	}
}

type WhoAmIReq struct{ Tenant web.Header[string] }

func (r *WhoAmIReq) Fields() []web.Decl {
	return []web.Decl{web.HeaderParam(&r.Tenant).Name("X-Tenant").Doc("Optional tenant to act in")}
}

// accessCatalog lists every role and permission the application defines.
// Endpoints may only declare names that are listed here.
func accessCatalog() *security.StaticCatalog {
	return security.NewCatalog().
		Roles("admin", "user", "support", "service").
		Permissions("users:write", "reports:read", "audit:read")
}

// serviceGrants stands in for a database lookup: the API key only identifies
// the client, and what it may do is decided here.
var serviceGrants = security.GrantsFunc(func(_ context.Context, id graft.Identity) (security.Grants, error) {
	if id.Subject == "reporting-service" {
		return security.Grants{Roles: []string{"service"}, Scopes: []string{"reports:read"}}, nil
	}
	return security.Grants{}, nil
})

// securityOptions: the catalog, and an API key for a machine client (a named
// source with its own grants) next to the JWT login.
func securityOptions() []security.ModuleOption {
	return []security.ModuleOption{
		security.WithCatalog(accessCatalog()),
		security.WithSource("apikey", security.APIKeys("X-API-Key", map[string]graft.Identity{
			"demo-service-key": {Subject: "reporting-service"},
		}), serviceGrants),
		security.WithRememberMe(loadRemembered, nil), // nil store: in memory (use a shared one with replicas)
	}
}

func SecurityModule() graft.Module {
	return graft.NewModule("samples-security",
		graft.Invoke(func(r *web.Router, sec *security.Security) error {
			issuer, err := sec.Issuer(time.Hour)
			if err != nil {
				return err
			}
			api := r.Group("/api/v1")

			web.Post(api, "/auth/token", web.Endpoint[LoginReq, TokenRes]{
				Name: "auth.token", Summary: "Log in with a username and password, get a bearer token", Tags: []string{"auth"},
				Public: true, Fails: []*errs.Error{errInvalidLogin},
				Run: func(_ context.Context, in LoginReq) (TokenRes, error) {
					acct, known := demoAccounts[in.Body.Value.Username]
					hash := acct.passwordHash
					if !known {
						hash = unknownUserHash
					}
					ok, _, err := security.DefaultHasher.Verify(in.Body.Value.Password, hash)
					if err != nil {
						return TokenRes{}, err
					}
					if !ok || !known {
						return TokenRes{}, errInvalidLogin
					}
					var extra map[string]any
					if acct.tenant != "" {
						extra = map[string]any{"tenant": acct.tenant}
					}
					tok, exp, err := issuer.Issue(in.Body.Value.Username, acct.roles, acct.scopes, extra)
					if err != nil {
						return TokenRes{}, err
					}
					return TokenRes{AccessToken: tok, TokenType: "Bearer", ExpiresIn: int(time.Until(exp).Seconds())}, nil
				},
			})

			web.Get(api, "/admin/whoami", web.Endpoint[WhoAmIReq, WhoAmI]{
				Name: "admin.whoami", Summary: "Identity, tenant and request id from the context", Tags: []string{"admin"},
				Auth: web.Authenticated(),
				Run: func(ctx context.Context, in WhoAmIReq) (WhoAmI, error) {
					id, _ := graft.IdentityFrom(ctx)
					return WhoAmI{Subject: id.Subject, Roles: id.Roles, Tenant: in.Tenant.Value, RequestID: graft.RequestID(ctx)}, nil
				},
			})

			web.Post(api, "/admin/purge", web.Endpoint[web.Empty, map[string]string]{
				Name: "admin.purge", Summary: "Needs the admin role", Tags: []string{"admin"},
				Auth: web.Roles("admin"),
				Run: func(ctx context.Context, _ web.Empty) (map[string]string, error) {
					id, _ := graft.IdentityFrom(ctx)
					return map[string]string{"purged_by": id.Subject}, nil
				},
			})

			web.Get(api, "/reports", web.Endpoint[web.Empty, map[string]string]{
				Name: "reports.list", Summary: "Machine access with an API key (X-API-Key) only", Tags: []string{"admin"},
				Auth: web.Scopes("reports:read").Via("apikey"), // a JWT holding reports:read is refused with 403
				Run: func(ctx context.Context, _ web.Empty) (map[string]string, error) {
					id, _ := graft.IdentityFrom(ctx)
					return map[string]string{"for": id.Subject}, nil
				},
			})

			web.Get(api, "/admin/audit", web.Endpoint[web.Empty, map[string]string]{
				Name: "admin.audit", Summary: "Needs the admin or the support role, from a login (JWT)", Tags: []string{"admin"},
				Auth: web.AnyRoles("admin", "support").Via("jwt"),
				Run: func(ctx context.Context, _ web.Empty) (map[string]string, error) {
					id, _ := graft.IdentityFrom(ctx)
					return map[string]string{"for": id.Subject, "source": id.Source}, nil
				},
			})
			return nil
		}),
	)
}
