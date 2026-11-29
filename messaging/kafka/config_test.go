package kafka

import (
	"strings"
	"testing"
)

func TestSASLFromConfig(t *testing.T) {
	for _, tc := range []struct {
		cfg      Config
		mech     string // the mechanism's name, "" for none
		errMatch string
	}{
		{Config{}, "", ""},
		{Config{SASLMechanism: "plain", SASLUsername: "u", SASLPassword: "p"}, "PLAIN", ""},
		{Config{SASLMechanism: "SCRAM-SHA-256", SASLUsername: "u", SASLPassword: "p"}, "SCRAM-SHA-256", ""},
		{Config{SASLMechanism: " scram-sha-512 ", SASLUsername: "u", SASLPassword: "p"}, "SCRAM-SHA-512", ""},
		{Config{SASLMechanism: "GSSAPI", SASLUsername: "u", SASLPassword: "p"}, "", "not supported"},
		{Config{SASLMechanism: "PLAIN", SASLUsername: "u"}, "", "needs sasl_username and sasl_password"},
		{Config{SASLUsername: "u", SASLPassword: "p"}, "", "need sasl_mechanism"},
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
