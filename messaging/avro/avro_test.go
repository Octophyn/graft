package avro

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Octophyn/graft/config"
)

const orderV1 = `{"type":"record","name":"Order","fields":[{"name":"id","type":"long"},{"name":"total","type":"double"}]}`

// v2 adds a field with a default: a compatible change.
const orderV2 = `{"type":"record","name":"Order","fields":[{"name":"id","type":"long"},{"name":"total","type":"double"},{"name":"currency","type":"string","default":"EUR"}]}`

type orderV1T struct {
	ID    int64   `avro:"id"`
	Total float64 `avro:"total"`
}

type orderV2T struct {
	ID       int64   `avro:"id"`
	Total    float64 `avro:"total"`
	Currency string  `avro:"currency"`
}

func TestPlainCodec(t *testing.T) {
	c := MustCodec[orderV1T](orderV1)
	b, err := c.Encode(orderV1T{ID: 7, Total: 9.5})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Decode(b)
	if err != nil || got.ID != 7 || got.Total != 9.5 || c.ContentType() != "application/avro" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := Codec[orderV1T](`{"type":"nope"}`); err == nil {
		t.Fatal("an invalid schema is an error")
	}
}

// fakeRegistry speaks the Confluent Schema Registry REST API, with Basic auth.
type fakeRegistry struct {
	mu        sync.Mutex
	schemas   []string // id = index + 1
	registers atomic.Int32
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if u, p, ok := r.BasicAuth(); !ok || u != "svc" || p != "s3cret" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error_code":40101,"message":"Unauthorized"}`))
		return
	}
	w.Header().Set("Content-Type", "application/vnd.schemaregistry.v1+json")
	switch {
	case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/subjects/") && strings.HasSuffix(r.URL.Path, "/versions"):
		f.registers.Add(1)
		var in struct{ Schema, SchemaType string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		id := 0
		for i, s := range f.schemas {
			if s == in.Schema {
				id = i + 1
			}
		}
		if id == 0 {
			f.schemas = append(f.schemas, in.Schema)
			id = len(f.schemas)
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]int{"id": id})
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/schemas/ids/"):
		id, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/schemas/ids/"))
		f.mu.Lock()
		defer f.mu.Unlock()
		if id < 1 || id > len(f.schemas) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error_code":40403,"message":"Schema not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"schema": f.schemas[id-1]})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestRegistry(t *testing.T) (*Registry, *fakeRegistry) {
	t.Helper()
	fake := &fakeRegistry{}
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)
	r, err := NewRegistry(RegistryOptions{URL: srv.URL, Username: "svc", Password: "s3cret", Client: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return r, fake
}

// Producers on v1 and consumers on v2 (and the other way round) keep working:
// each message names its writer's schema, and it is resolved into the reader's.
func TestRegistryCodecResolvesSchemaEvolution(t *testing.T) {
	reg, fake := newTestRegistry(t)
	v1 := MustRegistryCodec[orderV1T](reg, "orders-value", orderV1)
	v2 := MustRegistryCodec[orderV2T](reg, "orders-value", orderV2)

	old, err := v1.Encode(orderV1T{ID: 1, Total: 10})
	if err != nil {
		t.Fatal(err)
	}
	if old[0] != 0 || binary.BigEndian.Uint32(old[1:5]) != 1 {
		t.Fatalf("wire format: magic byte, then the schema id: % x", old[:5])
	}
	got, err := v2.Decode(old)
	if err != nil || got.ID != 1 || got.Total != 10 || got.Currency != "EUR" {
		t.Fatalf("an old message read by a new consumer gets the default: %+v %v", got, err)
	}
	newer, err := v2.Encode(orderV2T{ID: 2, Total: 20, Currency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	back, err := v1.Decode(newer)
	if err != nil || back.ID != 2 || back.Total != 20 {
		t.Fatalf("a new message read by an old consumer drops the new field: %+v %v", back, err)
	}

	for range 5 {
		_, _ = v1.Encode(orderV1T{ID: 3})
	}
	if n := fake.registers.Load(); n != 2 {
		t.Fatalf("each schema is registered once per process: %d calls", n)
	}
	if _, err := v1.Decode([]byte{1, 2, 3}); err == nil {
		t.Fatal("not the wire format")
	}
	unknown := append([]byte{0, 0, 0, 0, 99}, old[5:]...)
	if _, err := v1.Decode(unknown); err == nil || !strings.Contains(err.Error(), "schema 99") {
		t.Fatalf("an unknown schema id: %v", err)
	}
}

func TestRegistryRefusesInsecureAndBadCredentials(t *testing.T) {
	if _, err := NewRegistry(RegistryOptions{URL: "http://registry:8081"}); err == nil {
		t.Fatal("http:// needs allow_insecure")
	}
	if _, err := NewRegistry(RegistryOptions{URL: "http://localhost:8081", AllowInsecure: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRegistry(RegistryOptions{URL: "not a url"}); err == nil {
		t.Fatal("a URL is required")
	}
	_, fake := newTestRegistry(t)
	srv := httptest.NewTLSServer(fake)
	defer srv.Close()
	wrong, _ := NewRegistry(RegistryOptions{URL: srv.URL, Username: "svc", Password: "wrong", Client: srv.Client()})
	c := MustRegistryCodec[orderV1T](wrong, "orders-value", orderV1)
	if _, err := c.Encode(orderV1T{}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("bad credentials: %v", err)
	}
}

func TestRegistryFromSection(t *testing.T) {
	c := config.FromMap(map[string]any{"messaging": map[string]any{"schema_registry": map[string]any{
		"url": "https://registry.internal:8081", "username": "svc", "password": "s3cret"}}})
	r, err := RegistryFromSection(c, "messaging.schema_registry")
	if err != nil || r.o.Username != "svc" || r.base.Host != "registry.internal:8081" {
		t.Fatalf("%v %+v", err, r)
	}
	if _, err := RegistryFromSection(config.FromMap(map[string]any{}), "messaging.schema_registry"); err == nil {
		t.Fatal("url is required")
	}
}
