package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/Octophyn/graft/errs"
)

// Pagination comes in two shapes. Offset paging (page and size) suits admin
// lists and small tables: clients can jump to a page and see the total.
// Cursor paging (an opaque token) suits large or changing data: stable under
// inserts, and cheap because the database never counts or skips rows.
//
// Request side: declare ordinary query fields and normalise them. Request
// structs are plain lists of web.Query fields, so the declaration stays in your
// request type and works with generated code:
//
//	type ListReq struct {
//	    Page web.Query[int]
//	    Size web.Query[int]
//	    Sort web.Query[string]
//	}
//
//	func (r *ListReq) Fields() []web.Decl {
//	    return []web.Decl{
//	        web.QueryParam(&r.Page).Default(1).Min(1),
//	        web.QueryParam(&r.Size).Default(20).Range(1, 100),
//	    }
//	}
//
//	q := web.NewOffset(in.Page.Value, in.Size.Value)   // q.Offset(), q.Limit()
//	rows, total := repo.List(ctx, q.Offset(), q.Limit())
//	return web.NewOffsetPage(rows, q, total), nil
//
// Response side: return OffsetPage or CursorPage. They set the Link
// (rel=first/prev/next/last) and X-Total-Count headers from the request URL and
// document themselves in the API descriptor.

// Query parameter names used for the Link header URLs. Name your request
// fields to match (Page, Size, Cursor, Limit bind to these automatically).
const (
	PageParam   = "page"
	SizeParam   = "size"
	CursorParam = "cursor"
	LimitParam  = "limit"
)

// PageSpec bounds a page size.
type PageSpec struct {
	DefaultSize int // used when the client sends none (0 or less); default 20
	MaxSize     int // the largest size served; default 100
}

// DefaultPageSpec is the PageSpec used when none is given.
var DefaultPageSpec = PageSpec{DefaultSize: 20, MaxSize: 100}

func (s PageSpec) norm() PageSpec {
	if s.DefaultSize <= 0 {
		s.DefaultSize = DefaultPageSpec.DefaultSize
	}
	if s.MaxSize <= 0 {
		s.MaxSize = DefaultPageSpec.MaxSize
	}
	if s.DefaultSize > s.MaxSize {
		s.DefaultSize = s.MaxSize
	}
	return s
}

func (s PageSpec) size(n int) int {
	s = s.norm()
	switch {
	case n <= 0:
		return s.DefaultSize
	case n > s.MaxSize:
		return s.MaxSize
	}
	return n
}

// ---- offset paging

// OffsetQuery is a normalised page request: Page starts at 1 and Size is within bounds.
type OffsetQuery struct {
	Page int
	Size int
}

// NewOffset normalises a client's page and size: a page below 1 becomes 1, a
// missing size the default, an oversized one the maximum, and a page so large
// that its offset would overflow an int the last page that does not (it is
// empty). Pass a PageSpec to change the bounds.
func NewOffset(page, size int, spec ...PageSpec) OffsetQuery {
	s := DefaultPageSpec
	if len(spec) > 0 {
		s = spec[0]
	}
	if page < 1 {
		page = 1
	}
	size = s.size(size)
	if page-1 > math.MaxInt/size {
		page = math.MaxInt/size + 1
	}
	return OffsetQuery{Page: page, Size: size}
}

// Offset is the number of rows to skip.
func (q OffsetQuery) Offset() int { return (q.Page - 1) * q.Size }

// Limit is the number of rows to fetch.
func (q OffsetQuery) Limit() int { return q.Size }

// OffsetPage is a page of Items with its position and the total row count. It
// sets X-Total-Count and Link headers.
type OffsetPage[T any] struct {
	Items      []T   `json:"items"`
	Page       int   `json:"page"`
	Size       int   `json:"size"`
	Total      int64 `json:"total"`
	TotalPages int   `json:"total_pages"` // filled in from Total and Size when zero
}

// NewOffsetPage builds a page from the rows fetched for q and the total number of rows.
func NewOffsetPage[T any](items []T, q OffsetQuery, total int64) OffsetPage[T] {
	return OffsetPage[T]{Items: items, Page: q.Page, Size: q.Size, Total: total}
}

// Respond implements Responder.
func (p OffsetPage[T]) Respond(w http.ResponseWriter, r *http.Request) error {
	if p.Items == nil {
		p.Items = []T{}
	}
	if p.Size > 0 && p.TotalPages == 0 {
		p.TotalPages = int((p.Total + int64(p.Size) - 1) / int64(p.Size))
	}
	h := w.Header()
	h.Set("X-Total-Count", strconv.FormatInt(p.Total, 10))
	var links []string
	add := func(rel string, page int) {
		u := pageURL(r, map[string]string{PageParam: strconv.Itoa(page), SizeParam: strconv.Itoa(p.Size)})
		links = append(links, "<"+u+`>; rel="`+rel+`"`)
	}
	if p.Size > 0 {
		add("first", 1)
		if p.Page > 1 {
			add("prev", min(p.Page-1, max(p.TotalPages, 1)))
		}
		if p.Page < p.TotalPages {
			add("next", p.Page+1)
		}
		if p.TotalPages > 0 {
			add("last", p.TotalPages)
		}
	}
	if len(links) > 0 {
		h.Set("Link", strings.Join(links, ", "))
	}
	writeJSON(w, r, http.StatusOK, "", p)
	return nil
}

// ResponseDocs implements Describer.
func (OffsetPage[T]) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{{Status: 200, Type: reflect.TypeFor[OffsetPage[T]](),
		Description: "a page of results; X-Total-Count and Link (first, prev, next, last) headers"}}
}

// ---- cursor paging

// CursorQuery is a normalised cursor page request.
type CursorQuery struct {
	After string // the opaque cursor from the previous page; empty for the first page
	Limit int    // page size, within bounds
}

// NewCursor normalises a client's cursor and limit the way NewOffset does.
func NewCursor(after string, limit int, spec ...PageSpec) CursorQuery {
	s := DefaultPageSpec
	if len(spec) > 0 {
		s = spec[0]
	}
	return CursorQuery{After: after, Limit: s.size(limit)}
}

// FetchLimit is how many rows to ask the database for: one more than the
// page, so NewCursorPage can tell whether another page exists without a count.
func (q CursorQuery) FetchLimit() int { return q.Limit + 1 }

// CursorPage is a page of Items with opaque cursors to its neighbours. It
// sets a Link header (rel=next, rel=prev) from the request URL.
type CursorPage[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
	PrevCursor string `json:"prev_cursor,omitempty"`
	HasMore    bool   `json:"has_more"`
}

// NewCursorPage builds a page from rows fetched with q.FetchLimit(). When more
// than q.Limit rows came back, the extra row is dropped and cursorOf is called
// with the last kept row to make the next cursor (see CursorCodec).
func NewCursorPage[T any](rows []T, q CursorQuery, cursorOf func(last T) (string, error)) (CursorPage[T], error) {
	p := CursorPage[T]{Items: rows}
	if q.Limit > 0 && len(rows) > q.Limit {
		p.Items = rows[:q.Limit]
		p.HasMore = true
		c, err := cursorOf(p.Items[len(p.Items)-1])
		if err != nil {
			return CursorPage[T]{}, err
		}
		p.NextCursor = c
	}
	return p, nil
}

// Respond implements Responder.
func (p CursorPage[T]) Respond(w http.ResponseWriter, r *http.Request) error {
	if p.Items == nil {
		p.Items = []T{}
	}
	p.HasMore = p.HasMore || p.NextCursor != ""
	var links []string
	if p.NextCursor != "" {
		links = append(links, "<"+pageURL(r, map[string]string{CursorParam: p.NextCursor})+`>; rel="next"`)
	}
	if p.PrevCursor != "" {
		links = append(links, "<"+pageURL(r, map[string]string{CursorParam: p.PrevCursor})+`>; rel="prev"`)
	}
	if len(links) > 0 {
		w.Header().Set("Link", strings.Join(links, ", "))
	}
	writeJSON(w, r, http.StatusOK, "", p)
	return nil
}

// ResponseDocs implements Describer.
func (CursorPage[T]) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{{Status: 200, Type: reflect.TypeFor[CursorPage[T]](),
		Description: "a page of results; the Link header carries rel=next and rel=prev"}}
}

// pageURL is the request's own path and query with the given parameters replaced.
func pageURL(r *http.Request, set map[string]string) string {
	q := r.URL.Query()
	for k, v := range set {
		q.Set(k, v)
	}
	u := url.URL{Path: r.URL.Path, RawQuery: q.Encode()}
	return u.String()
}

// ---- cursors

// ErrInvalidCursor is the 400 for a cursor that is malformed, tampered with or
// from another codec.
var ErrInvalidCursor = errs.BadRequest("INVALID_CURSOR", "the cursor is not valid")

// maxCursorLen bounds what Decode will parse.
const maxCursorLen = 2048

// CursorCodec turns a position (any JSON-encodable value, typically the sort
// key of the last row) into an opaque URL-safe token and back. With a secret
// the token is signed (HMAC-SHA-256), so clients cannot craft cursors that
// point somewhere the server did not hand out. Without one it is only
// obfuscated: treat a decoded value as untrusted input.
type CursorCodec struct {
	secret []byte
}

// NewCursorCodec returns a codec. An empty secret means unsigned cursors.
func NewCursorCodec(secret []byte) *CursorCodec {
	return &CursorCodec{secret: append([]byte(nil), secret...)}
}

var b64 = base64.RawURLEncoding

// Encode returns the cursor token for v.
func (c *CursorCodec) Encode(v any) (string, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return "", errs.Internal(err)
	}
	tok := b64.EncodeToString(payload)
	if len(c.secret) > 0 {
		tok += "." + b64.EncodeToString(c.sign(payload))
	}
	return tok, nil
}

// Decode parses token into v (a pointer). Any problem is ErrInvalidCursor. An
// empty token decodes to nothing and returns (false, nil): the first page.
func (c *CursorCodec) Decode(token string, v any) (ok bool, err error) {
	if token == "" {
		return false, nil
	}
	if len(token) > maxCursorLen {
		return false, ErrInvalidCursor
	}
	body, sig, signed := strings.Cut(token, ".")
	if signed != (len(c.secret) > 0) {
		return false, ErrInvalidCursor
	}
	payload, err := b64.DecodeString(body)
	if err != nil {
		return false, ErrInvalidCursor
	}
	if signed {
		got, err := b64.DecodeString(sig)
		if err != nil || !hmac.Equal(got, c.sign(payload)) {
			return false, ErrInvalidCursor
		}
	}
	if err := json.Unmarshal(payload, v); err != nil {
		return false, ErrInvalidCursor
	}
	return true, nil
}

func (c *CursorCodec) sign(payload []byte) []byte {
	m := hmac.New(sha256.New, c.secret)
	m.Write(payload)
	return m.Sum(nil)
}

// ---- sorting

// SortKey is one sort column parsed by SortKeys.
type SortKey struct {
	Field string
	Desc  bool
}

// ErrInvalidSort is the 400 for a sort parameter naming a field that is not allowed.
var ErrInvalidSort = errs.BadRequest("INVALID_SORT", "cannot sort by that field")

// SortKeys parses "name,-created" (a leading - means descending) against an
// allow-list of sortable fields. Because only listed names are returned, the
// result is safe to map to column names. An empty string yields no keys. A
// field that is not allowed, an empty entry, or a field named twice is
// ErrInvalidSort (so there are never more keys than allowed fields).
func SortKeys(s string, allowed ...string) ([]SortKey, error) {
	if s == "" {
		return nil, nil
	}
	var keys []SortKey
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		k := SortKey{Field: strings.TrimPrefix(part, "-"), Desc: strings.HasPrefix(part, "-")}
		if k.Field == "" || !slices.Contains(allowed, k.Field) {
			return nil, ErrInvalidSort.With("field", part).With("allowed", allowed)
		}
		if slices.ContainsFunc(keys, func(o SortKey) bool { return o.Field == k.Field }) {
			return nil, errs.BadRequest("INVALID_SORT", "a field is named twice in the sort").With("field", k.Field)
		}
		keys = append(keys, k)
	}
	return keys, nil
}
