package httpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// StatusError is returned by the typed helpers for a non-2xx response.
type StatusError struct {
	Method string
	URL    string // without query string
	Status int
	Body   string // the start of the response body, for diagnostics
	// Code and Msg are the code and message of the response when it is a
	// failure envelope (a Graft service's error); empty otherwise.
	Code string
	Msg  string
}

func (e *StatusError) Error() string {
	b := strings.TrimSpace(e.Body)
	if b != "" {
		return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.URL, e.Status, b)
	}
	return fmt.Sprintf("%s %s: HTTP %d", e.Method, e.URL, e.Status)
}

// NotFound reports a 404, the one status callers most often handle specially.
func (e *StatusError) NotFound() bool { return e.Status == http.StatusNotFound }

// IsStatus reports whether err is a *StatusError with the given status.
func IsStatus(err error, status int) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == status
}

// RequestOption customises one typed call.
type RequestOption func(*callOpts)

type callOpts struct {
	header   http.Header
	query    url.Values
	envelope bool
}

// EnvelopeData says the service answers with Graft's response envelope
// ({"status","msg","code","request_id","trace_id","data"}): a 2xx response's
// data is decoded into Res, and a response that is not an envelope is an
// error. Use it to call another Graft service.
func EnvelopeData() RequestOption { return func(o *callOpts) { o.envelope = true } }

// envelope is the response shape of a Graft service, decoded loosely.
type envelope struct {
	Status string          `json:"status"`
	Msg    string          `json:"msg"`
	Code   string          `json:"code"`
	Data   json.RawMessage `json:"data"`
}

// WithHeader sets a request header.
func WithHeader(k, v string) RequestOption {
	return func(o *callOpts) {
		if o.header == nil {
			o.header = http.Header{}
		}
		o.header.Set(k, v)
	}
}

// WithQuery adds a query parameter.
func WithQuery(k, v string) RequestOption {
	return func(o *callOpts) {
		if o.query == nil {
			o.query = url.Values{}
		}
		o.query.Add(k, v)
	}
}

// IdempotencyKey sets the Idempotency-Key header, which also makes a POST
// eligible for retries (the receiving API deduplicates on it).
func IdempotencyKey(key string) RequestOption { return WithHeader("Idempotency-Key", key) }

// Send performs a JSON call: body (any value, nil for none) is encoded as JSON
// and a 2xx response is decoded into Res (with EnvelopeData, the envelope's
// data). An empty body (204) or null data gives the zero Res. Any other status
// is a *StatusError, carrying the code and message when the body is a failure
// envelope.
func Send[Res any](ctx context.Context, c *Client, method, target string, body any, opts ...RequestOption) (Res, error) {
	var zero Res
	var o callOpts
	for _, opt := range opts {
		opt(&o)
	}
	if len(o.query) > 0 {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + o.query.Encode()
	}
	req, err := c.NewRequest(ctx, method, target, body)
	if err != nil {
		return zero, err
	}
	req.Header.Set("Accept", "application/json")
	for k, vs := range o.header {
		req.Header[k] = vs
	}
	resp, err := c.Do(req)
	if err != nil {
		return zero, err
	}
	defer resp.Body.Close()

	limit := c.o.cfg.MaxResponseBytes
	if limit <= 0 {
		limit = 10 << 20
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return zero, fmt.Errorf("httpclient: reading response: %w", err)
	}
	if int64(len(data)) > limit {
		return zero, fmt.Errorf("httpclient: response from %s is larger than the %d byte limit", req.URL.Host, limit)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet := string(data)
		if len(snippet) > 1024 {
			snippet = snippet[:1024] + "…"
		}
		u := *req.URL
		u.RawQuery = ""
		se := &StatusError{Method: method, URL: u.String(), Status: resp.StatusCode, Body: snippet}
		var env envelope
		if json.Unmarshal(data, &env) == nil && env.Status == "failure" {
			se.Code, se.Msg = env.Code, env.Msg
		}
		return zero, se
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return zero, nil
	}
	if o.envelope {
		var env envelope
		if err := json.Unmarshal(data, &env); err != nil || env.Status != "success" {
			return zero, fmt.Errorf("httpclient: the response of %s %s is not a success envelope", method, req.URL.Path)
		}
		data = env.Data
		if len(data) == 0 || string(data) == "null" {
			return zero, nil
		}
	}
	var out Res
	if err := json.Unmarshal(data, &out); err != nil {
		return zero, fmt.Errorf("httpclient: decoding the response of %s %s: %w", method, req.URL.Path, err)
	}
	return out, nil
}

// Get performs a JSON GET.
func Get[Res any](ctx context.Context, c *Client, target string, opts ...RequestOption) (Res, error) {
	return Send[Res](ctx, c, http.MethodGet, target, nil, opts...)
}

// Post performs a JSON POST. Add IdempotencyKey to make it retryable.
func Post[Res any](ctx context.Context, c *Client, target string, body any, opts ...RequestOption) (Res, error) {
	return Send[Res](ctx, c, http.MethodPost, target, body, opts...)
}

// Put performs a JSON PUT.
func Put[Res any](ctx context.Context, c *Client, target string, body any, opts ...RequestOption) (Res, error) {
	return Send[Res](ctx, c, http.MethodPut, target, body, opts...)
}

// Delete performs a DELETE.
func Delete[Res any](ctx context.Context, c *Client, target string, opts ...RequestOption) (Res, error) {
	return Send[Res](ctx, c, http.MethodDelete, target, nil, opts...)
}
