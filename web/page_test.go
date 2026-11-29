package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestNewOffsetNormalises(t *testing.T) {
	for _, c := range []struct {
		page, size, wantPage, wantSize, wantOff int
	}{
		{0, 0, 1, 20, 0}, {-5, -1, 1, 20, 0}, {3, 10, 3, 10, 20}, {1, 5000, 1, 100, 0},
	} {
		q := NewOffset(c.page, c.size)
		if q.Page != c.wantPage || q.Size != c.wantSize || q.Offset() != c.wantOff || q.Limit() != c.wantSize {
			t.Errorf("%+v -> %+v off=%d", c, q, q.Offset())
		}
	}
	if q := NewOffset(1, 0, PageSpec{DefaultSize: 5, MaxSize: 8}); q.Size != 5 {
		t.Errorf("custom default: %+v", q)
	}
	if q := NewOffset(1, 50, PageSpec{DefaultSize: 5, MaxSize: 8}); q.Size != 8 {
		t.Errorf("custom max: %+v", q)
	}
	if q := NewOffset(1, 0, PageSpec{DefaultSize: 50, MaxSize: 10}); q.Size != 10 {
		t.Errorf("default above max: %+v", q)
	}
}

func parseLinks(h string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(h, ", ") {
		u, rel, _ := strings.Cut(part, ">; rel=\"")
		out[strings.TrimSuffix(rel, `"`)] = strings.TrimPrefix(u, "<")
	}
	return out
}

func TestOffsetPage(t *testing.T) {
	r := NewRouter()
	Get(r, "/items", Endpoint[Empty, OffsetPage[rUser]]{Run: func(context.Context, Empty) (OffsetPage[rUser], error) {
		return NewOffsetPage([]rUser{{1, "a"}}, OffsetQuery{Page: 2, Size: 10}, 25), nil
	}})
	Get(r, "/empty", Endpoint[Empty, OffsetPage[rUser]]{Run: func(context.Context, Empty) (OffsetPage[rUser], error) {
		return NewOffsetPage[rUser](nil, OffsetQuery{Page: 1, Size: 10}, 0), nil
	}})
	w := get(t, r, "GET", "/items?page=2&size=10&status=on")
	if w.Code != 200 || w.Header().Get("X-Total-Count") != "25" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	body := w.Body.String()
	for _, want := range []string{`"page":2`, `"size":10`, `"total":25`, `"total_pages":3`, `"items":[`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s in %s", want, body)
		}
	}
	links := parseLinks(w.Header().Get("Link"))
	for rel, page := range map[string]string{"first": "1", "prev": "1", "next": "3", "last": "3"} {
		u, err := url.Parse(links[rel])
		if err != nil || u.Path != "/items" || u.Query().Get("page") != page || u.Query().Get("size") != "10" || u.Query().Get("status") != "on" {
			t.Errorf("rel=%s: %q (%v)", rel, links[rel], err)
		}
	}
	w = get(t, r, "GET", "/empty")
	if !strings.Contains(w.Body.String(), `"items":[]`) || w.Header().Get("X-Total-Count") != "0" {
		t.Errorf("empty page: %s %v", w.Body, w.Header())
	}
	if l := parseLinks(w.Header().Get("Link")); l["next"] != "" || l["prev"] != "" {
		t.Errorf("empty page must not link next/prev: %v", l)
	}
}

func TestCursorPage(t *testing.T) {
	codec := NewCursorCodec([]byte("secret"))
	rows := []rUser{{1, "a"}, {2, "b"}, {3, "c"}}
	q := NewCursor("", 2)
	if q.FetchLimit() != 3 {
		t.Fatalf("fetch limit %d", q.FetchLimit())
	}
	page, err := NewCursorPage(rows, q, func(last rUser) (string, error) { return codec.Encode(last.ID) })
	if err != nil || len(page.Items) != 2 || !page.HasMore || page.NextCursor == "" {
		t.Fatalf("%+v %v", page, err)
	}
	var id int
	if ok, err := codec.Decode(page.NextCursor, &id); !ok || err != nil || id != 2 {
		t.Fatalf("decode: %v %v %d", ok, err, id)
	}
	last, err := NewCursorPage(rows[:2], q, nil)
	if err != nil || last.HasMore || last.NextCursor != "" {
		t.Fatalf("last page: %+v %v", last, err)
	}
	if _, err := NewCursorPage(rows, q, func(rUser) (string, error) { return "", errors.New("x") }); err == nil {
		t.Fatal("cursorOf error must propagate")
	}

	r := NewRouter()
	Get(r, "/c", Endpoint[Empty, CursorPage[rUser]]{Run: func(context.Context, Empty) (CursorPage[rUser], error) {
		p := page
		p.PrevCursor = "PREV"
		return p, nil
	}})
	w := get(t, r, "GET", "/c?cursor=old&limit=2")
	l := parseLinks(w.Header().Get("Link"))
	nu, _ := url.Parse(l["next"])
	pu, _ := url.Parse(l["prev"])
	if nu.Query().Get("cursor") != page.NextCursor || nu.Query().Get("limit") != "2" || pu.Query().Get("cursor") != "PREV" {
		t.Errorf("links: %v", l)
	}
	if !strings.Contains(w.Body.String(), `"has_more":true`) || !strings.Contains(w.Body.String(), `"next_cursor"`) {
		t.Errorf("body: %s", w.Body)
	}
	Get(r, "/c0", Endpoint[Empty, CursorPage[rUser]]{Run: func(context.Context, Empty) (CursorPage[rUser], error) { return CursorPage[rUser]{}, nil }})
	w = get(t, r, "GET", "/c0")
	if !strings.Contains(w.Body.String(), `"items":[]`) || w.Header().Get("Link") != "" || !strings.Contains(w.Body.String(), `"has_more":false`) {
		t.Errorf("empty: %s %v", w.Body, w.Header())
	}
}

func TestCursorCodec(t *testing.T) {
	type pos struct {
		ID int    `json:"id"`
		TS string `json:"ts"`
	}
	signed, plain := NewCursorCodec([]byte("k1")), NewCursorCodec(nil)
	tok, err := signed.Encode(pos{7, "x"})
	if err != nil || strings.ContainsAny(tok, "+/=") {
		t.Fatalf("token %q %v", tok, err)
	}
	var got pos
	if ok, err := signed.Decode(tok, &got); !ok || err != nil || got != (pos{7, "x"}) {
		t.Fatalf("round trip: %v %v %+v", ok, err, got)
	}
	if ok, err := signed.Decode("", &got); ok || err != nil {
		t.Fatalf("empty token is the first page: %v %v", ok, err)
	}
	ptok, _ := plain.Encode(pos{1, "y"})
	other := NewCursorCodec([]byte("k2"))
	body, sig, _ := strings.Cut(tok, ".")
	bad := []struct {
		name string
		c    *CursorCodec
		tok  string
	}{
		{"wrong key", other, tok},
		{"unsigned to signed codec", signed, ptok},
		{"signed to unsigned codec", plain, tok},
		{"tampered payload", signed, body[:len(body)-2] + "AA." + sig},
		{"tampered sig", signed, body + "." + sig[:len(sig)-2] + "AA"},
		{"garbage", signed, "!!!.???"},
		{"too long", plain, strings.Repeat("a", maxCursorLen+1)},
		{"not json", plain, b64.EncodeToString([]byte("{nope"))},
	}
	for _, b := range bad {
		ok, err := b.c.Decode(b.tok, &got)
		if ok || err == nil || !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("%s: ok=%v err=%v", b.name, ok, err)
		}
	}
}

func TestInvalidCursorIsBadRequest(t *testing.T) {
	codec := NewCursorCodec([]byte("k"))
	r := NewRouter()
	type req struct{ Cursor Query[string] }
	Get(r, "/c", Endpoint[req, Empty]{Run: func(_ context.Context, in req) (Empty, error) {
		var v int
		_, err := codec.Decode(in.Cursor.Value, &v)
		return Empty{}, err
	}})
	w := get(t, r, "GET", "/c?cursor=junk")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "INVALID_CURSOR") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestSortKeys(t *testing.T) {
	keys, err := SortKeys("name, -created", "name", "created", "id")
	if err != nil || len(keys) != 2 || keys[0] != (SortKey{"name", false}) || keys[1] != (SortKey{"created", true}) {
		t.Fatalf("%+v %v", keys, err)
	}
	if keys, err := SortKeys("", "name"); keys != nil || err != nil {
		t.Fatalf("empty: %+v %v", keys, err)
	}
	for _, bad := range []string{"password", "name;drop table", "-", "name,,id", "--name"} {
		if _, err := SortKeys(bad, "name", "id"); !errors.Is(err, ErrInvalidSort) {
			t.Errorf("%q accepted (%v)", bad, err)
		}
	}
}

func TestPageDescriptors(t *testing.T) {
	r := NewRouter()
	Get(r, "/o", Endpoint[Empty, OffsetPage[rUser]]{Name: "o", Run: func(context.Context, Empty) (OffsetPage[rUser], error) { return OffsetPage[rUser]{}, nil }})
	Get(r, "/c", Endpoint[Empty, CursorPage[rUser]]{Name: "c", Run: func(context.Context, Empty) (CursorPage[rUser], error) { return CursorPage[rUser]{}, nil }})
	d := r.Describe(AppDoc{Name: "t", Version: "1"}, Config{MaxBodyBytes: 1024})
	for _, e := range d.Endpoints {
		s := e.Responses[0]
		if s.Status != 200 || s.Type == "" || !strings.Contains(s.Description, "Link") {
			t.Errorf("%s: %+v", e.Name, s)
		}
		if td, ok := d.Types[s.Type]; !ok || len(td.Fields) == 0 {
			t.Errorf("%s: type %q not described", e.Name, s.Type)
		}
	}
}
