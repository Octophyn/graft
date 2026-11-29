package otel

import (
	"strings"
	"testing"
)

func TestParseHeadersRefusesOtherForms(t *testing.T) {
	h, err := parseHeaders([]string{"api-key=s3cret", " x-team = core "})
	if err != nil || h["api-key"] != "s3cret" || h["x-team"] != "core" {
		t.Fatalf("%v %v", h, err)
	}
	for _, bad := range []string{"Authorization: Bearer s3cret", "=v", "novalue"} {
		_, err := parseHeaders([]string{bad})
		if err == nil {
			t.Errorf("%q must be refused", bad)
		} else if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("the error must not echo the secret: %v", err)
		}
	}
}
