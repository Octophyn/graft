package web

import (
	"fmt"
	"strings"
	"time"
)

// DocsConfig is the "server.docs" configuration section: how Graft Docs are
// generated and served. Everything is off by default; the API descriptor is
// generated at build time (graft generate) and served as-is at run time. The
// docs are off unless Enabled is set; the defaults of the other fields
// (Collection is on) apply once they are.
//
//	server:
//	  docs:
//	    enabled: true
//	    try_it: true            # let people call the API from the docs page
//	    collection: true        # offer the OpenAPI collection download
//	    title: Orders API
//	    description: Public order management API.
//	    servers: ["https://api.example.com"]
//	    secure:
//	      enabled: true
//	      accounts: ["dev:$pbkdf2-sha256$i=600000$..."]   # graft docs account dev
//
// Fields may be added in a minor release (use keyed literals).
type DocsConfig struct {
	// Enabled serves Graft Docs at /_graft/docs. When true, `graft generate`
	// also builds the descriptor and the API collection into the binary so they
	// are ready to serve at run time.
	Enabled bool `default:"false"`
	// TryIt turns on the "Try it" console, which sends real requests to this
	// application from the docs page.
	TryIt bool `config:"try_it" default:"false"`
	// Collection offers the API collection (an OpenAPI 3 document, importable by
	// Postman, Insomnia, Bruno and most API tools) for download.
	Collection bool `default:"true"`
	// CollectionName is the file name of the downloaded collection (".json" is
	// added). Empty means the application name, or "apicollection" if the
	// application has none.
	CollectionName string `config:"collection_name"`
	// Title, Description and Servers describe the API in the descriptor and the
	// collection. Servers are base URLs; empty means this host.
	Title       string
	Description string
	Servers     []string
	// Secure puts a login in front of the docs.
	Secure DocsSecure
}

// DocsSecure is the "server.docs.secure" section.
//
// Fields may be added in a minor release (use keyed literals).
type DocsSecure struct {
	// Enabled requires a successful login before any docs page, the descriptor
	// or the collection can be read.
	Enabled bool `default:"false"`
	// SessionTTL is how long a login lasts.
	SessionTTL time.Duration `config:"session_ttl" default:"8h" validate:"min=1m"`
	// SessionSecret signs session cookies. Empty means a random key per
	// process: logins end on restart and do not work across instances, so set
	// it (any long random string) when you run more than one.
	SessionSecret string `config:"session_secret" secret:"true"`
	// Accounts are "username:hash" entries. The hash is a PBKDF2-SHA256 hash as
	// printed by `graft docs account <username>` (the same format the security
	// module uses); plaintext passwords are rejected.
	Accounts []string `secret:"true"`
}

// docsEnabled resolves whether Graft Docs are served: server.docs.enabled.
func docsEnabled(cfg Config, _ string) bool { return cfg.DocsSite.Enabled }

// docsAccount is one parsed secure.accounts entry.
type docsAccount struct{ user, hash string }

// parseDocsAccounts validates secure.accounts: every entry must be
// "username:pbkdf2-hash", usernames unique, at least one account.
func parseDocsAccounts(entries []string) ([]docsAccount, error) {
	var out []docsAccount
	seen := map[string]bool{}
	for i, e := range entries {
		user, hash, ok := strings.Cut(e, ":")
		user = strings.TrimSpace(user)
		if !ok || user == "" || hash == "" {
			return nil, fmt.Errorf("server.docs.secure.accounts[%d]: want \"username:hash\" (create one with `graft docs account <username>`)", i)
		}
		if !strings.HasPrefix(hash, docsHashPrefix) {
			return nil, fmt.Errorf("server.docs.secure.accounts[%d]: the password must be a hash, not plaintext (create one with `graft docs account %s`)", i, user)
		}
		if seen[user] {
			return nil, fmt.Errorf("server.docs.secure.accounts[%d]: duplicate username %q", i, user)
		}
		seen[user] = true
		out = append(out, docsAccount{user: user, hash: hash})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("server.docs.secure.enabled is true but server.docs.secure.accounts is empty: add at least one account")
	}
	return out, nil
}
