package avro

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/messaging"
)

// RegistryOptions configures a schema registry client. Credentials come from
// configuration (where they can be secret references, ${vault://...}), never
// from code: see RegistryFromSection.
type RegistryOptions struct {
	// URL of the registry, https:// (http:// only with AllowInsecure).
	URL string
	// Username and Password authenticate with HTTP Basic (Confluent Cloud: an
	// API key and secret).
	Username string
	Password string
	// Token, when set, is sent as a bearer token instead.
	Token string
	// Client is the HTTP client (default: 10s timeout).
	Client *http.Client
	// AllowInsecure permits an http:// URL. DEVELOPMENT ONLY - NOT SECURE FOR
	// PRODUCTION: credentials and schemas travel in clear.
	AllowInsecure bool
}

// RegistryConfig is a configuration section for RegistryFromSection.
//
//	messaging:
//	  schema_registry:
//	    url: https://registry.internal:8081
//	    username: orders-svc
//	    password: ${awssm://prod/registry#password}
type RegistryConfig struct {
	URL      string `validate:"required"`
	Username string
	// Password authenticates to the registry with Username (HTTP basic
	// authentication).
	Password      string `secret:"true"`
	Token         string `secret:"true"`
	AllowInsecure bool   `config:"allow_insecure"`
}

// RegistryFromSection builds a registry client from a configuration section
// shaped like RegistryConfig.
func RegistryFromSection(c *config.Config, section string) (*Registry, error) {
	cfg, err := config.Bind[RegistryConfig](c, section)
	if err != nil {
		return nil, err
	}
	return NewRegistry(RegistryOptions{URL: cfg.URL, Username: cfg.Username, Password: cfg.Password, Token: cfg.Token, AllowInsecure: cfg.AllowInsecure})
}

// Registry is a client of a Confluent-compatible schema registry. Schemas
// are cached by id and registrations by subject and schema, so each is asked
// for once per process.
type Registry struct {
	o    RegistryOptions
	base *url.URL

	mu       sync.Mutex
	byID     map[int]*compiled
	register map[string]int // subject + "\x00" + canonical schema -> id
}

// NewRegistry returns a registry client; it makes no call until it is used.
func NewRegistry(o RegistryOptions) (*Registry, error) {
	u, err := url.Parse(strings.TrimRight(o.URL, "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("avro: registry URL %q is not a URL", o.URL)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && o.AllowInsecure) {
		return nil, fmt.Errorf("avro: registry URL must be https:// (allow_insecure is for local development)")
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Registry{o: o, base: u, byID: map[int]*compiled{}, register: map[string]int{}}, nil
}

// errRegistry is a registry answer that is not a success.
type errRegistry struct {
	status int
	code   int
	msg    string
}

func (e errRegistry) Error() string {
	return fmt.Sprintf("schema registry: %d %s (error code %d)", e.status, e.msg, e.code)
}

func (r *Registry) call(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.base.String()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.schemaregistry.v1+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/vnd.schemaregistry.v1+json")
	}
	switch {
	case r.o.Token != "":
		req.Header.Set("Authorization", "Bearer "+r.o.Token)
	case r.o.Username != "" || r.o.Password != "":
		req.SetBasicAuth(r.o.Username, r.o.Password)
	}
	resp, err := r.o.Client.Do(req)
	if err != nil {
		return fmt.Errorf("schema registry: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("schema registry: reading the answer: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Code    int    `json:"error_code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		return errRegistry{status: resp.StatusCode, code: e.Code, msg: e.Message}
	}
	return json.Unmarshal(data, out)
}

// Register registers schema (the JSON of an Avro schema) under subject, or
// finds it registered, and returns its id. The registry checks it against the
// subject's compatibility rule: an incompatible change is refused here, at the
// first publish.
func (r *Registry) Register(ctx context.Context, subject string, schema string) (int, error) {
	s, err := compile(schema)
	if err != nil {
		return 0, err
	}
	return r.register1(ctx, subject, s)
}

func (r *Registry) register1(ctx context.Context, subject string, schema *compiled) (int, error) {
	canonical := schema.canonical
	key := subject + "\x00" + canonical
	r.mu.Lock()
	id, ok := r.register[key]
	r.mu.Unlock()
	if ok {
		return id, nil
	}
	var out struct {
		ID int `json:"id"`
	}
	err := r.call(ctx, http.MethodPost, "/subjects/"+url.PathEscape(subject)+"/versions",
		map[string]string{"schema": canonical, "schemaType": "AVRO"}, &out)
	if err != nil {
		return 0, fmt.Errorf("registering the schema of %s: %w", subject, err)
	}
	r.mu.Lock()
	r.register[key] = out.ID
	r.byID[out.ID] = schema
	r.mu.Unlock()
	return out.ID, nil
}

// Schema returns the JSON of the schema with id.
func (r *Registry) Schema(ctx context.Context, id int) (string, error) {
	s, err := r.schema(ctx, id)
	if err != nil {
		return "", err
	}
	return s.canonical, nil
}

func (r *Registry) schema(ctx context.Context, id int) (*compiled, error) {
	r.mu.Lock()
	s, ok := r.byID[id]
	r.mu.Unlock()
	if ok {
		return s, nil
	}
	var out struct {
		Schema     string `json:"schema"`
		SchemaType string `json:"schemaType"`
	}
	if err := r.call(ctx, http.MethodGet, "/schemas/ids/"+strconv.Itoa(id), nil, &out); err != nil {
		return nil, fmt.Errorf("fetching schema %d: %w", id, err)
	}
	if out.SchemaType != "" && out.SchemaType != "AVRO" {
		return nil, fmt.Errorf("schema %d is %s, not Avro", id, out.SchemaType)
	}
	s, err := compile(out.Schema)
	if err != nil {
		return nil, fmt.Errorf("schema %d: %w", id, err)
	}
	r.mu.Lock()
	r.byID[id] = s
	r.mu.Unlock()
	return s, nil
}

// RegistryCodec returns a codec for T that registers schema under subject (by
// convention "<topic>-value") on first use and writes the registry wire
// format. Decoding reads the writer's schema id and resolves the writer's
// schema into this one, so consumers keep working while producers move to a
// compatible newer (or older) schema.
func RegistryCodec[T any](r *Registry, subject, schema string) (messaging.Codec[T], error) {
	if r == nil || subject == "" {
		return nil, errors.New("avro: RegistryCodec needs a registry and a subject")
	}
	s, err := compile(schema)
	if err != nil {
		return nil, err
	}
	return &registryCodec[T]{r: r, subject: subject, s: s, writers: map[int]*compiled{}}, nil
}

// MustRegistryCodec is RegistryCodec for package-level topics: it panics on
// an invalid schema.
func MustRegistryCodec[T any](r *Registry, subject, schema string) messaging.Codec[T] {
	c, err := RegistryCodec[T](r, subject, schema)
	if err != nil {
		panic(err)
	}
	return c
}

// callTimeout bounds a registry call made from Encode or Decode, which have
// no context of their own.
const callTimeout = 10 * time.Second

type registryCodec[T any] struct {
	r       *Registry
	subject string
	s       *compiled

	mu      sync.Mutex
	id      int               // 0 until registered
	writers map[int]*compiled // other writers' schemas, by id
}

// wireMagic is the first byte of the registry wire format.
const wireMagic = 0

func (c *registryCodec[T]) Encode(v T) ([]byte, error) {
	c.mu.Lock()
	id := c.id
	c.mu.Unlock()
	if id == 0 {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		var err error
		if id, err = c.r.register1(ctx, c.subject, c.s); err != nil {
			return nil, fmt.Errorf("avro: %w", err)
		}
		c.mu.Lock()
		c.id = id
		c.mu.Unlock()
	}
	body, err := c.s.encode(v)
	if err != nil {
		return nil, fmt.Errorf("avro: encoding %T: %w", v, err)
	}
	out := make([]byte, 5, 5+len(body))
	out[0] = wireMagic
	binary.BigEndian.PutUint32(out[1:5], uint32(id))
	return append(out, body...), nil
}

func (c *registryCodec[T]) Decode(b []byte) (T, error) {
	var v T
	if len(b) < 5 || b[0] != wireMagic {
		return v, errors.New("avro: not in the schema registry wire format (no magic byte and schema id)")
	}
	id := int(binary.BigEndian.Uint32(b[1:5]))
	writer, err := c.writer(id)
	if err != nil {
		return v, err
	}
	x, err := writer.native(b[5:]) // validated against the writer's schema first
	if err != nil {
		return v, fmt.Errorf("avro: decoding %T written with schema %d: %w", v, id, err)
	}
	if writer.canonical != c.s.canonical {
		// Schema resolution: re-encoding the writer's data with the reader's
		// schema fills the reader's new fields with their defaults and drops
		// the fields it does not know; an incompatible pair fails here.
		rb, err := c.s.c.BinaryFromNative(nil, x)
		if err != nil {
			return v, fmt.Errorf("avro: schema %d cannot be read as %s's schema: %w", id, c.subject, err)
		}
		if x, _, err = c.s.c.NativeFromBinary(rb); err != nil {
			return v, fmt.Errorf("avro: schema %d cannot be read as %s's schema: %w", id, c.subject, err)
		}
	}
	if v, err = decodeInto[T](c.s, x); err != nil {
		return v, fmt.Errorf("avro: decoding %T written with schema %d: %w", v, id, err)
	}
	return v, nil
}

// writer returns the schema a message was written with: this codec's own,
// or another one fetched (once) from the registry.
func (c *registryCodec[T]) writer(id int) (*compiled, error) {
	c.mu.Lock()
	if id == c.id {
		c.mu.Unlock()
		return c.s, nil
	}
	if s, ok := c.writers[id]; ok {
		c.mu.Unlock()
		return s, nil
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	s, err := c.r.schema(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("avro: %w", err)
	}
	c.mu.Lock()
	c.writers[id] = s
	c.mu.Unlock()
	return s, nil
}

func (*registryCodec[T]) ContentType() string { return ContentType }
