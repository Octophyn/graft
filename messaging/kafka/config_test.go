package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/messaging"
)

func TestSASLFromConfig(t *testing.T) {
	oauthOK := Config{SASLMechanism: "oauthbearer", SASLOAuthTokenURL: "https://idp/token", SASLOAuthClientID: "c", SASLOAuthClientSecret: "s"}
	for _, tc := range []struct {
		cfg      Config
		mech     string // the mechanism's name, "" for none
		errMatch string
	}{
		{Config{}, "", ""},
		{Config{SASLMechanism: "plain", SASLUsername: "u", SASLPassword: "p"}, "PLAIN", ""},
		{Config{SASLMechanism: "SCRAM-SHA-256", SASLUsername: "u", SASLPassword: "p"}, "SCRAM-SHA-256", ""},
		{Config{SASLMechanism: " scram-sha-512 ", SASLUsername: "u", SASLPassword: "p"}, "SCRAM-SHA-512", ""},
		{oauthOK, "OAUTHBEARER", ""},
		{Config{SASLMechanism: "AWS_MSK_IAM"}, "AWS_MSK_IAM", ""},
		{Config{SASLMechanism: "aws_msk_iam", AWSAccessKeyID: "AKIA", AWSSecretAccessKey: "x", AWSSessionToken: "t"}, "AWS_MSK_IAM", ""},
		{Config{SASLMechanism: "GSSAPI", SASLUsername: "u", SASLPassword: "p"}, "", "are for PLAIN and SCRAM, not GSSAPI"},
		{Config{SASLMechanism: "GSSAPI"}, "", "not supported"},
		{Config{SASLMechanism: "PLAIN", SASLUsername: "u"}, "", "needs sasl_username and sasl_password"},
		{Config{SASLUsername: "u", SASLPassword: "p"}, "", "sasl_mechanism is empty"},
		{Config{SASLOAuthTokenURL: "https://idp/token"}, "", "sasl_mechanism is empty"},
		{Config{SASLMechanism: "OAUTHBEARER", SASLUsername: "u", SASLPassword: "p"}, "", "are for PLAIN and SCRAM"},
		{Config{SASLMechanism: "PLAIN", SASLUsername: "u", SASLPassword: "p", SASLOAuthClientID: "c"}, "", "sasl_oauth_* settings are for OAUTHBEARER"},
		{Config{SASLMechanism: "OAUTHBEARER", SASLOAuthTokenURL: "https://idp/token"}, "", "needs sasl_oauth_token_url, sasl_oauth_client_id and sasl_oauth_client_secret"},
		{func() Config { c := oauthOK; c.SASLOAuthExtensions = []string{"novalue"}; return c }(), "", "not key=value"},
		{Config{SASLMechanism: "SCRAM-SHA-512", SASLUsername: "u", SASLPassword: "p", AWSAccessKeyID: "A"}, "", "aws_* settings are for AWS_MSK_IAM"},
		{Config{SASLMechanism: "AWS_MSK_IAM", AWSAccessKeyID: "A"}, "", "must be set together"},
		{Config{SASLMechanism: "AWS_MSK_IAM", AWSSessionToken: "t"}, "", "aws_session_token needs"},
	} {
		m, err := saslFrom(tc.cfg)
		switch {
		case tc.errMatch != "":
			if err == nil || !strings.Contains(err.Error(), tc.errMatch) {
				t.Errorf("%+v: %v, want an error with %q", tc.cfg, err, tc.errMatch)
			}
		case err != nil:
			t.Errorf("%+v: %v", tc.cfg, err)
		case tc.mech == "" && m != nil, tc.mech != "" && (m == nil || m.Name() != tc.mech):
			t.Errorf("%+v: got %v, want %q", tc.cfg, m, tc.mech)
		}
	}
}

// The OAUTHBEARER mechanism fetches a token with the client-credentials grant,
// sends it with the configured extensions, and reuses it while it is valid.
func TestOAuthBearerFetchesAndReusesTokens(t *testing.T) {
	var calls atomic.Int32
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = r.ParseForm()
		id, secret, _ := r.BasicAuth()
		if r.Form.Get("grant_type") != "client_credentials" || id != "graft" || secret != "s3cret" || r.Form.Get("scope") != "kafka" {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-1", "token_type": "Bearer", "expires_in": 3600})
	}))
	defer idp.Close()

	m, err := saslFrom(Config{SASLMechanism: "OAUTHBEARER", SASLOAuthTokenURL: idp.URL, SASLOAuthClientID: "graft",
		SASLOAuthClientSecret: "s3cret", SASLOAuthScopes: []string{"kafka"}, SASLOAuthExtensions: []string{"logicalCluster = lkc-1"}})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		_, first, err := m.Authenticate(context.Background(), "broker:9092")
		if err != nil {
			t.Fatal(err)
		}
		msg := string(first)
		if !strings.Contains(msg, "auth=Bearer tok-1") || !strings.Contains(msg, "logicalCluster=lkc-1") {
			t.Fatalf("client first message %q lacks the token or the extension", msg)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("the token endpoint was called %d times; a valid token must be reused", n)
	}

	bad, _ := saslFrom(Config{SASLMechanism: "OAUTHBEARER", SASLOAuthTokenURL: idp.URL, SASLOAuthClientID: "graft", SASLOAuthClientSecret: "wrong"})
	if _, _, err := bad.Authenticate(context.Background(), "broker:9092"); err == nil || !strings.Contains(err.Error(), "fetching an OAUTHBEARER token") {
		t.Fatalf("a refused token request must fail the authentication: %v", err)
	}
}

func TestAWSMSKIAMReadsTheEnvironment(t *testing.T) {
	m, err := saslFrom(Config{SASLMechanism: "AWS_MSK_IAM"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	if _, _, err := m.Authenticate(context.Background(), "b-1.msk.eu-west-1.amazonaws.com:9098"); err == nil || !strings.Contains(err.Error(), "AWS_ACCESS_KEY_ID") {
		t.Fatalf("missing credentials must be explained: %v", err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	_, first, err := m.Authenticate(context.Background(), "b-1.msk.eu-west-1.amazonaws.com:9098")
	if err != nil || !strings.Contains(string(first), "AKIAEXAMPLE") {
		t.Fatalf("signed request %q, %v", first, err)
	}
}

func TestDriverWithCustomizesTheOptions(t *testing.T) {
	c := config.FromMap(map[string]any{"messaging": map[string]any{"brokers": map[string]any{"events": map[string]any{
		"kafka": map[string]any{"brokers": []any{"127.0.0.1:1"}, "client_id": "from-config"}}}}})
	in := messaging.OpenInput{Broker: "events", Prefix: "messaging.brokers.events", Config: c}
	var seen Options
	d := driver{customize: func(got messaging.OpenInput, o *Options) error {
		if got.Broker != "events" {
			t.Errorf("broker name %q", got.Broker)
		}
		seen = *o
		o.ClientID = "from-code"
		return nil
	}}
	b, err := d.Open(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	defer b.(*Broker).Close(context.Background())
	if seen.ClientID != "from-config" || b.(*Broker).o.ClientID != "from-code" {
		t.Fatalf("customize saw %q, broker uses %q", seen.ClientID, b.(*Broker).o.ClientID)
	}

	d.customize = func(messaging.OpenInput, *Options) error { return errors.New("no credentials") }
	if _, err := d.Open(context.Background(), in); err == nil || !strings.Contains(err.Error(), "messaging.brokers.events.kafka: no credentials") {
		t.Fatalf("a customize error names the section: %v", err)
	}
}
