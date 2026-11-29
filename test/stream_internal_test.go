package test

import "testing"

func TestParseEvents(t *testing.T) {
	got := parseEvents("id: 7\nevent: x\ndata: a\ndata: b\n\n: comment\nretry: 5\n\ndata: lone\n\n")
	if len(got) != 2 || got[0].Data != "a\nb" || got[0].ID != "7" || got[0].Name != "x" || got[1].Data != "lone" || got[1].Name != "" {
		t.Fatalf("%+v", got)
	}
	if got := parseEvents("data: crlf\r\n\r\n"); len(got) != 1 || got[0].Data != "crlf" {
		t.Fatalf("%+v", got)
	}
	if got := parseEvents(": only a comment\n\n"); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}
