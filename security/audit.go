package security

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/Octophyn/graft"
)

// Audit event types. The guard records the denials; the application records
// what only it sees (a login checked by its own handler, a logout, a change of
// roles) with Security.Audit.
//
// Experimental: audit events may change in a minor release.
const (
	AuditLoginSucceeded            = "login_succeeded"
	AuditLoginFailed               = "login_failed"
	AuditLogout                    = "logout"
	AuditRoleChanged               = "role_changed"
	AuditLockedOut                 = "locked_out" // a lockout started (see Lockout)
	AuditAuthenticationFailed      = "authentication_failed"
	AuditUnauthenticated           = "unauthenticated"
	AuditForbidden                 = "forbidden"
	AuditPolicyDenied              = "policy_denied"
	AuditSourceNotAllowed          = "source_not_allowed"
	AuditRateLimited               = "rate_limited"
	AuditCSRFRejected              = "csrf_rejected"
	AuditAuthenticationUnavailable = "authentication_unavailable"
	AuditGrantsUnavailable         = "grants_unavailable"
	AuditLockedOutRequestRefused   = "locked_out_refused" // a request from a locked-out caller
)

// AuditEvent is one security-relevant event. Reason is for operators only: it
// is never sent to the client.
//
// Experimental: audit events may change in a minor release.
type AuditEvent struct {
	Time      time.Time
	Type      string // one of the Audit* constants, or your own
	Subject   string // who: the authenticated subject, or the account a login was for
	Source    string // the authenticator ("jwt", "apikey", ...), when known
	Tenant    string
	RemoteIP  string
	Method    string
	Path      string
	Endpoint  string // the endpoint's name or pattern
	RequestID string
	TraceID   string
	Reason    string
	// Details are event-specific facts (for role_changed: "target", "roles").
	Details map[string]string
}

// AuditSink receives audit events: an append-only table, a SIEM, a log
// pipeline. Audit is called synchronously, on the request's goroutine, so
// nothing is lost; a sink that is slow or remote should queue internally.
// Register sinks with WithAuditSink. Every event is also logged.
//
// Experimental: audit events may change in a minor release.
type AuditSink interface {
	Audit(ctx context.Context, e AuditEvent)
}

// AuditSinkFunc adapts a function to an AuditSink.
//
// Experimental: audit events may change in a minor release.
type AuditSinkFunc func(ctx context.Context, e AuditEvent)

// Audit implements AuditSink.
func (f AuditSinkFunc) Audit(ctx context.Context, e AuditEvent) { f(ctx, e) }

// WithAuditSink adds sinks that receive every audit event.
//
// Experimental: audit events may change in a minor release.
func WithAuditSink(sinks ...AuditSink) ModuleOption {
	return func(o *moduleOpts) { o.auditSinks = append(o.auditSinks, sinks...) }
}

// auditor fills in the request's facts and hands an event to the log and the sinks.
type auditor struct {
	log        *slog.Logger
	sinks      []AuditSink
	trustProxy bool
	proxyHops  int
}

func (a *auditor) record(ctx context.Context, r *http.Request, e AuditEvent) {
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	if r != nil {
		ctx = r.Context()
		if e.RemoteIP == "" {
			e.RemoteIP = clientIP(r, a.trustProxy, max(a.proxyHops, 1))
		}
		if e.Method == "" {
			e.Method = r.Method
		}
		if e.Path == "" {
			e.Path = r.URL.Path
		}
	}
	if id, ok := graft.IdentityFrom(ctx); ok {
		if e.Subject == "" {
			e.Subject = id.Subject
		}
		if e.Source == "" {
			e.Source = id.Source
		}
	}
	if e.Tenant == "" {
		e.Tenant = graft.TenantFrom(ctx)
	}
	if e.RequestID == "" {
		e.RequestID = graft.RequestID(ctx)
	}
	if e.TraceID == "" {
		e.TraceID = graft.TraceID(ctx)
	}
	ctx = context.WithoutCancel(ctx)
	attrs := []slog.Attr{slog.String("event", e.Type)}
	for _, kv := range [][2]string{{"endpoint", e.Endpoint}, {"remote", e.RemoteIP}, {"method", e.Method}, {"path", e.Path},
		{"subject", e.Subject}, {"source", e.Source}, {"tenant", e.Tenant}, {"reason", e.Reason}} {
		if kv[1] != "" {
			attrs = append(attrs, slog.String(kv[0], kv[1]))
		}
	}
	level := slog.LevelWarn
	if e.Type == AuditLoginSucceeded || e.Type == AuditLogout {
		level = slog.LevelInfo
	}
	a.log.LogAttrs(ctx, level, "security", attrs...)
	for _, s := range a.sinks {
		s.Audit(ctx, e)
	}
}

// Audit records an event through the log and the audit sinks, filling in what
// the request and its context know (time, IP, method, path, subject, tenant,
// request and trace ids). r may be nil outside a request.
//
//	sec.Audit(r.Context(), r, security.AuditEvent{Type: security.AuditRoleChanged,
//	    Details: map[string]string{"target": userID, "roles": "admin"}})
//
// Experimental: audit events may change in a minor release.
func (s *Security) Audit(ctx context.Context, r *http.Request, e AuditEvent) {
	s.auditor.record(ctx, r, e)
}
