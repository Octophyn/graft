package e2e

// Browser login with server-side sessions and "keep me signed in".
//
//   - security.session.enabled gives a "session" authentication source: an
//     opaque cookie, the state on the server (security.WithSessionStore picks
//     where; the test app keeps it in memory).
//   - Sessions.Start issues the cookie and a CSRF token; unsafe requests
//     (POST, PUT, PATCH, DELETE) authenticated by the cookie must echo the
//     token in X-CSRF-Token.
//   - security.remember_me.enabled adds a rotating long-lived cookie that signs
//     the user back in once the session is gone; its load function returns
//     security.ErrIdentityGone for a user that may no longer sign in.

import (
	"context"
	"fmt"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
)

// loadRemembered turns a remembered subject back into an identity with its
// current roles, the way a real app reads its users table.
func loadRemembered(_ context.Context, subject string) (graft.Identity, error) {
	acct, ok := demoAccounts[subject]
	if !ok {
		return graft.Identity{}, fmt.Errorf("no account %q: %w", subject, security.ErrIdentityGone)
	}
	return graft.Identity{Subject: subject, Roles: acct.roles, Scopes: acct.scopes}, nil
}

// BrowserLoginBody is the login form.
type BrowserLoginBody struct {
	Username   string `json:"username"`
	Password   string `json:"password"`
	RememberMe bool   `json:"remember_me"`
}

// BrowserLoginReq is the login request.
type BrowserLoginReq struct{ Body web.Body[BrowserLoginBody] }

// BrowserSession is what a browser keeps from a login.
type BrowserSession struct {
	CSRFToken string `json:"csrf_token"`
}

// Me describes the signed-in user.
type Me struct {
	Subject string   `json:"subject"`
	Source  string   `json:"source"` // "session" or "remember"
	Roles   []string `json:"roles"`
}

// BrowserLoginModule registers the samples.
func BrowserLoginModule() graft.Module {
	return graft.NewModule("samples-browser-login",
		graft.Invoke(func(r *web.Router, sec *security.Security) {
			sessions, remember := sec.Sessions(), sec.RememberMe()
			b := r.Group("/api/v1/samples/browser")
			tags := []string{"auth"}

			web.Post(b, "/login", web.Endpoint[BrowserLoginReq, web.Decorated[BrowserSession]]{
				Name: "browser.login", Summary: "Log in: a session cookie, a CSRF token, and optionally a remember-me cookie", Tags: tags,
				Public: true, Fails: []*errs.Error{errInvalidLogin},
				Run: func(ctx context.Context, in BrowserLoginReq) (web.Decorated[BrowserSession], error) {
					body := in.Body.Value
					acct, known := demoAccounts[body.Username]
					hash := acct.passwordHash
					if !known {
						hash = unknownUserHash // same cost either way
					}
					if ok, _, err := security.DefaultHasher.Verify(body.Password, hash); err != nil || !ok || !known {
						return web.Decorated[BrowserSession]{}, errInvalidLogin
					}
					id := graft.Identity{Subject: body.Username, Roles: acct.roles, Scopes: acct.scopes}
					cookie, csrf, err := sessions.Start(ctx, id) // always a new session id: no fixation
					if err != nil {
						return web.Decorated[BrowserSession]{}, err
					}
					res := web.WithCookie(BrowserSession{CSRFToken: csrf}, cookie)
					if body.RememberMe {
						rc, err := remember.Remember(ctx, id)
						if err != nil {
							return web.Decorated[BrowserSession]{}, err
						}
						res = res.Cookie(rc)
					}
					return res.Headers("Cache-Control", "no-store"), nil
				},
			})

			web.Get(b, "/me", web.Endpoint[web.Empty, Me]{
				Name: "browser.me", Summary: "Who is signed in (session or remember-me cookie)", Tags: tags,
				Auth: web.Authenticated().Via("session", "remember"),
				Run: func(ctx context.Context, _ web.Empty) (Me, error) {
					id, _ := graft.IdentityFrom(ctx)
					return Me{Subject: id.Subject, Source: id.Source, Roles: id.Roles}, nil
				},
			})

			web.Post(b, "/notes", web.Endpoint[web.Empty, web.NoContent]{
				Name: "browser.write", Summary: "An unsafe request: needs the X-CSRF-Token header", Tags: tags,
				Auth: web.Authenticated().Via("session"),
				Run:  func(context.Context, web.Empty) (web.NoContent, error) { return web.NoContent{Msg: "saved"}, nil },
			})

			web.Post(b, "/logout", web.Endpoint[web.Empty, web.Decorated[web.NoContent]]{
				Name: "browser.logout", Summary: "End the session and forget this browser", Tags: tags,
				Auth: web.Authenticated().Via("session"),
				Run: func(ctx context.Context, _ web.Empty) (web.Decorated[web.NoContent], error) {
					cookie, err := sessions.End(ctx) // this session
					if err != nil {
						return web.Decorated[web.NoContent]{}, err
					}
					forget, err := remember.Forget(ctx) // this browser's remembered login (ForgetAll: every browser)
					if err != nil {
						return web.Decorated[web.NoContent]{}, err
					}
					return web.WithCookie(web.NoContent{Msg: "signed out"}, cookie).Cookie(forget), nil
				},
			})
		}),
	)
}
