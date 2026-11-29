package security

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

// Flow is a login protocol that needs routes of its own: an OAuth2 redirect and
// callback, a magic-link request and verification, a passkey ceremony. An
// Authenticator checks every request; a Flow signs a user in once and hands the
// result to an Establisher. Register flows with WithFlows.
//
// Experimental: implementing a Flow means mounting plain protocol handlers,
// which only Graft's own modules can do today (web.Router.Handle is Internal);
// Flow, WithFlows and WriteEstablished stay outside the promise until there is
// a public API for protocol endpoints. The flows Graft ships may be used.
type Flow interface {
	// Name identifies the flow in logs and in the startup error for a clash.
	Name() string
	// Mount registers the flow's routes. Its handlers run without the access
	// guard (they are how a caller becomes authenticated) and must do their own
	// checks.
	Mount(r *web.Router) error
}

// Establisher turns a verified identity into something the client keeps: a
// session cookie, a signed token, whatever the application uses. It writes any
// headers or cookies to w and returns fields for a JSON response body (an
// access token, a CSRF token); a flow that redirects ignores the fields.
type Establisher interface {
	Establish(w http.ResponseWriter, r *http.Request, id graft.Identity) (map[string]any, error)
}

// EstablisherFunc adapts a function to an Establisher.
type EstablisherFunc func(w http.ResponseWriter, r *http.Request, id graft.Identity) (map[string]any, error)

// Establish implements Establisher.
func (f EstablisherFunc) Establish(w http.ResponseWriter, r *http.Request, id graft.Identity) (map[string]any, error) {
	return f(w, r, id)
}

// SessionEstablisher signs the user in with a server-side session: it ends the
// session the request's cookie names (if any), sets a new session cookie and
// returns the CSRF token as "csrf_token".
func SessionEstablisher(s *Sessions) Establisher {
	return EstablisherFunc(func(w http.ResponseWriter, r *http.Request, id graft.Identity) (map[string]any, error) {
		s.endCookieSession(r) // flow handlers run unguarded: Start cannot see the old session in ctx
		cookie, csrf, err := s.Start(r.Context(), id)
		if err != nil {
			return nil, err
		}
		http.SetCookie(w, cookie)
		return map[string]any{"csrf_token": csrf}, nil
	})
}

// TokenEstablisher signs the user in with a bearer token from iss, returned as
// "access_token", "token_type" and "expires_in". The token carries the
// identity's subject, roles and scopes.
func TokenEstablisher(iss *Issuer) Establisher {
	return EstablisherFunc(func(w http.ResponseWriter, r *http.Request, id graft.Identity) (map[string]any, error) {
		tok, exp, err := iss.Issue(id.Subject, id.Roles, id.Scopes, nil)
		if err != nil {
			return nil, err
		}
		return map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": int(time.Until(exp).Seconds())}, nil
	})
}

// Principal is who a login provider says the user is, before the application
// decides what that means locally.
type Principal struct {
	// Provider names the flow or the upstream provider ("google", "magic-link").
	Provider string
	// Subject is the provider's stable user identifier.
	Subject string
	Email   string
	// EmailVerified is true only when the provider vouched for Email.
	EmailVerified bool
	Name          string
	// Claims are the provider's other attributes (ID-token claims, ...).
	Claims map[string]any
}

// IdentityMapper turns a Principal into the application's identity. It is where
// an application looks the user up, creates the account on first login, links a
// provider account to an existing user, assigns roles, or refuses the login by
// returning an error. It replaces what Spring calls a UserDetailsService.
type IdentityMapper func(ctx context.Context, p Principal) (graft.Identity, error)

// DefaultIdentityMapper uses "provider:subject" as the subject, so identities
// from different providers never collide, and keeps the email and name as
// claims. It grants no roles or scopes.
func DefaultIdentityMapper(_ context.Context, p Principal) (graft.Identity, error) {
	claims := map[string]any{}
	for k, v := range p.Claims {
		claims[k] = v
	}
	if p.Email != "" {
		claims["email"], claims["email_verified"] = p.Email, p.EmailVerified
	}
	if p.Name != "" {
		claims["name"] = p.Name
	}
	return graft.Identity{Subject: p.Provider + ":" + p.Subject, Claims: claims}, nil
}

// WriteEstablished writes the fields an Establisher returned as the JSON
// response of a login: a success envelope (see web.Envelope) whose data is the
// fields. It is for flows implemented outside this package.
//
// Experimental: see Flow.
func WriteEstablished(w http.ResponseWriter, r *http.Request, fields map[string]any) {
	WriteEstablishedStatus(w, r, http.StatusOK, "", fields)
}

// WriteEstablishedStatus is WriteEstablished with a chosen status code and
// envelope message.
//
// Experimental: see Flow.
func WriteEstablishedStatus(w http.ResponseWriter, r *http.Request, status int, msg string, fields map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	if fields == nil {
		fields = map[string]any{}
	}
	web.WriteEnvelope(w, r, status, web.Envelope[any]{Msg: msg, Data: fields})
}

// WithFlows mounts login flows on the router when the module starts.
//
// Experimental: see Flow.
func WithFlows(f ...Flow) ModuleOption {
	return func(o *moduleOpts) { o.flows = append(o.flows, f...) }
}

func (s *Security) mountFlows(flows []Flow) error {
	seen := map[string]bool{}
	for _, f := range flows {
		if seen[f.Name()] {
			return fmt.Errorf("security: flow %q is registered twice", f.Name())
		}
		seen[f.Name()] = true
		if err := f.Mount(s.router); err != nil {
			return fmt.Errorf("security: mounting flow %q: %w", f.Name(), err)
		}
	}
	return nil
}
