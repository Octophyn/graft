// Package gcp resolves ${gcpsm://...} secret references against Google Cloud
// Secret Manager.
//
//	graft.Run(graft.Name("shop"), gcp.Module(), db.Module(), ...)
//
//	secrets:
//	  gcp:
//	    project: shop-prod
//	database:
//	  dsn: ${gcpsm://shop-db-dsn}
//	security:
//	  jwt:
//	    secret: ${gcpsm://projects/shop-prod/secrets/shop-jwt/versions/3}
//
// A reference is a secret's name in the configured project (its latest
// version, or ?version=N), or a full resource name; #field picks one key of
// a JSON secret. The application authenticates with Application Default
// Credentials (the workload identity of GKE, Cloud Run or GCE, or
// GOOGLE_APPLICATION_CREDENTIALS); credentials are never configuration
// values. Grant it roles/secretmanager.secretAccessor on the secrets it reads.
package gcp

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"
	"net/url"
	"strings"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Config is the "secrets.gcp" configuration section.
type Config struct {
	// Project is the project of references given by secret name only. Full
	// resource names (projects/.../secrets/...) do not need it.
	Project string
	// Endpoint overrides the Secret Manager endpoint (a regional endpoint
	// such as secretmanager.europe-west1.rep.googleapis.com:443, or Private
	// Service Connect).
	Endpoint string
}

// Source fetches secrets from Secret Manager. It implements config.SecretSource.
type Source struct {
	cfg    Config
	client *secretmanager.Client
}

// New connects with Application Default Credentials. opts are passed to the
// client (tests use them to reach a local server).
func New(ctx context.Context, cfg Config, opts ...option.ClientOption) (*Source, error) {
	if cfg.Endpoint != "" {
		opts = append([]option.ClientOption{option.WithEndpoint(cfg.Endpoint)}, opts...)
	}
	c, err := secretmanager.NewClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("gcp: creating the Secret Manager client: %w", err)
	}
	return &Source{cfg: cfg, client: c}, nil
}

// Close releases the client's connections.
func (s *Source) Close() error { return s.client.Close() }

// name turns a reference into a version's resource name.
func (s *Source) name(ref string) (string, error) {
	id, query, _ := strings.Cut(ref, "?")
	version := "latest"
	if query != "" {
		q, err := url.ParseQuery(query)
		if err != nil {
			return "", err
		}
		for k := range q {
			if k != "version" {
				return "", fmt.Errorf("unknown option %q (version)", k)
			}
		}
		if v := q.Get("version"); v != "" {
			version = v
		}
	}
	switch {
	case strings.HasPrefix(id, "projects/") && strings.Contains(id, "/versions/"):
		if query != "" {
			return "", errors.New("a name that includes /versions/ cannot also give ?version")
		}
		return id, nil
	case strings.HasPrefix(id, "projects/"):
		return id + "/versions/" + version, nil
	case id == "" || strings.Contains(id, "/"):
		return "", fmt.Errorf("%q is neither a secret name nor projects/<project>/secrets/<name>", id)
	case s.cfg.Project == "":
		return "", fmt.Errorf("%q needs secrets.gcp.project (or a full projects/... name)", id)
	}
	return "projects/" + s.cfg.Project + "/secrets/" + id + "/versions/" + version, nil
}

// Fetch implements config.SecretSource.
func (s *Source) Fetch(ctx context.Context, ref string) (config.SecretValue, error) {
	name, err := s.name(ref)
	if err != nil {
		return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("gcp: %w", err)}
	}
	res, err := s.client.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: name})
	if err != nil {
		code := status.Code(err)
		err = fmt.Errorf("gcp: reading %s: %w", name, err)
		switch code {
		case codes.NotFound, codes.PermissionDenied, codes.InvalidArgument, codes.FailedPrecondition, codes.Unauthenticated:
			return config.SecretValue{}, &config.PermanentSecretError{Err: err}
		}
		return config.SecretValue{}, err
	}
	p := res.GetPayload()
	if p == nil {
		return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("gcp: %s has no payload", name)}
	}
	// The service sends a checksum of the data: a corrupted payload is refused.
	if p.DataCrc32C != nil && int64(crc32.Checksum(p.Data, crc32.MakeTable(crc32.Castagnoli))) != p.GetDataCrc32C() {
		return config.SecretValue{}, fmt.Errorf("gcp: %s: the payload does not match its checksum", name)
	}
	return config.SecretValue{Value: string(p.Data)}, nil
}

// Option configures Module.
type Option func(*options)

type options struct {
	scheme, section string
	client          []option.ClientOption
}

// Scheme and Section register a second Secret Manager (another project or
// endpoint): references ${<scheme>://...} resolve through section.
func Scheme(s string) Option { return func(o *options) { o.scheme = s } }

// Section sets the configuration section (default "secrets.gcp").
func Section(s string) Option { return func(o *options) { o.section = s } }

// WithClientOptions passes options to the Secret Manager client
// (credentials from code, a custom endpoint or dialer).
func WithClientOptions(opts ...option.ClientOption) Option {
	return func(o *options) { o.client = append(o.client, opts...) }
}

// Module registers the gcpsm:// secret scheme, configured by the
// "secrets.gcp" section (see Config).
func Module(opts ...Option) graft.Module {
	o := options{scheme: "gcpsm", section: "secrets.gcp"}
	for _, opt := range opts {
		opt(&o)
	}
	return graft.NewModule("secrets/"+o.scheme, graft.SecretSource(o.scheme, func(c *config.Config, _ *slog.Logger) (config.SecretSource, error) {
		cfg, err := config.Bind[Config](c, o.section)
		if err != nil {
			return nil, err
		}
		return New(context.Background(), cfg, o.client...)
	}))
}
