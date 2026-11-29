package web

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// CompressOption tunes Compress.
type CompressOption func(*compressConfig)

type compressConfig struct {
	minBytes int
	level    int
	types    func(contentType string) bool
}

// CompressMinBytes sets the smallest response that is compressed (default
// 1024; a negative value is 0). Smaller bodies grow or gain nothing once the
// gzip header is added.
func CompressMinBytes(n int) CompressOption {
	return func(c *compressConfig) { c.minBytes = max(0, n) }
}

// CompressLevel sets the gzip level, 1 (fastest) to 9 (smallest); default 5.
// Compress panics on any other level.
func CompressLevel(level int) CompressOption { return func(c *compressConfig) { c.level = level } }

// CompressTypes replaces the test for which Content-Types are compressed. The
// argument is the media type without parameters, lower-cased.
func CompressTypes(f func(mediaType string) bool) CompressOption {
	return func(c *compressConfig) { c.types = f }
}

// Compress gzips responses for clients that send Accept-Encoding: gzip.
//
// It compresses only text-like media types (JSON, XML, text/*, JavaScript,
// SVG, CSV, anything ending in +json or +xml) of at least CompressMinBytes,
// and leaves alone: HEAD requests, Range requests, responses that already
// have a Content-Encoding, event streams (they must flush promptly) and
// bodiless statuses. Vary: Accept-Encoding is set on every response that could
// have been compressed, and a strong ETag becomes weak when the body is
// compressed.
//
// Compressing a response that mixes a secret with attacker-chosen input can
// leak the secret through its size (BREACH). Do not enable it on endpoints that
// reflect request data next to tokens, or add per-response padding.
//
// A handler that panics is not answered by Compress: nothing it held back is
// sent, so a Recover outside it (as in the default stack, or a group's own) can
// still write the 500. A panic after compressed bytes were sent aborts the
// response, as it would without compression.
//
// Compression is off by default; turn it on with server.compression: true, or
// add Compress to a router or group yourself. A reverse proxy that compresses
// makes it unnecessary.
func Compress(opts ...CompressOption) Middleware {
	cfg := compressConfig{minBytes: 1024, level: 5, types: compressible}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.level < flate.BestSpeed || cfg.level > flate.BestCompression {
		panic("web: CompressLevel must be between 1 and 9")
	}
	pool := &sync.Pool{New: func() any {
		zw, _ := gzip.NewWriterLevel(nil, cfg.level)
		return zw
	}}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead || r.Header.Get("Range") != "" || !acceptsGzip(r.Header) {
				next.ServeHTTP(w, r)
				return
			}
			cw := &compressWriter{ResponseWriter: w, cfg: &cfg, pool: pool}
			defer func() {
				if p := recover(); p != nil {
					cw.abandon()
					panic(p)
				}
				cw.finish()
			}()
			next.ServeHTTP(cw, r)
		})
	}
}

type compressWriter struct {
	http.ResponseWriter
	cfg  *compressConfig
	pool *sync.Pool

	status  int
	decided bool // headers sent downstream
	zw      *gzip.Writer
	buf     []byte // body held back until minBytes is known
}

func (w *compressWriter) WriteHeader(code int) {
	if w.decided || w.status != 0 {
		return
	}
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code) // informational: pass through, final status follows
		return
	}
	w.status = code
	// When the size is already known to be small, or the type is not
	// compressible, decide now; otherwise wait for the first bytes.
	h := w.Header()
	if !w.eligible(h) {
		w.commit(false)
		return
	}
	if cl := h.Get("Content-Length"); cl != "" {
		if n, err := strconv.Atoi(cl); err == nil && n < w.cfg.minBytes {
			w.commit(false)
		}
	}
}

func (w *compressWriter) eligible(h http.Header) bool {
	if bodiless(w.status) || h.Get("Content-Encoding") != "" {
		return false
	}
	ct := h.Get("Content-Type")
	if ct == "" {
		return true // decided on the first bytes (sniffed below)
	}
	mt, _, _ := mime.ParseMediaType(ct)
	return w.cfg.types(strings.ToLower(mt))
}

func (w *compressWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.decided {
		if w.zw != nil {
			return w.zw.Write(b)
		}
		return w.ResponseWriter.Write(b)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", http.DetectContentType(b))
		if !w.eligible(w.Header()) {
			w.commit(false)
			return w.ResponseWriter.Write(b)
		}
	}
	w.buf = append(w.buf, b...)
	if len(w.buf) >= w.cfg.minBytes {
		w.commit(true)
	}
	return len(b), nil
}

// commit sends the headers (and any buffered body), compressing or not.
func (w *compressWriter) commit(compress bool) {
	if w.decided {
		return
	}
	w.decided = true
	h := w.Header()
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if !bodiless(w.status) {
		h.Add("Vary", "Accept-Encoding")
	}
	if compress {
		h.Set("Content-Encoding", "gzip")
		h.Del("Content-Length")
		if et := h.Get("ETag"); et != "" && !strings.HasPrefix(et, "W/") {
			h.Set("ETag", "W/"+et)
		}
		w.zw = w.pool.Get().(*gzip.Writer)
		w.zw.Reset(w.ResponseWriter)
	}
	w.ResponseWriter.WriteHeader(w.status)
	if len(w.buf) > 0 {
		if w.zw != nil {
			_, _ = w.zw.Write(w.buf)
		} else {
			_, _ = w.ResponseWriter.Write(w.buf)
		}
		w.buf = nil
	}
}

// Flush commits to compression (a handler that flushes is streaming) and pushes
// the compressed bytes to the client.
func (w *compressWriter) Flush() {
	if !w.decided {
		if w.status == 0 {
			w.status = http.StatusOK
		}
		w.commit(w.eligible(w.Header()))
	}
	if w.zw != nil {
		_ = w.zw.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// finish runs when the handler returns.
func (w *compressWriter) finish() {
	if !w.decided {
		if w.status == 0 {
			w.status = http.StatusOK
		}
		// Whatever is buffered is all there is: compress it only if it reached the minimum.
		w.commit(w.eligible(w.Header()) && len(w.buf) >= w.cfg.minBytes)
	}
	if w.zw != nil {
		_ = w.zw.Close()
		w.pool.Put(w.zw)
		w.zw = nil
	}
}

// abandon runs when the handler panicked: nothing held back is sent, and a
// gzip stream already started is left unterminated so the client cannot take
// a truncated body for a complete one.
func (w *compressWriter) abandon() {
	w.buf = nil
	if !w.decided {
		w.decided = true // later writes (an outer Recover) go straight through
		return
	}
	if w.zw != nil {
		w.zw.Reset(io.Discard)
		w.pool.Put(w.zw)
		w.zw = nil
	}
}

func (w *compressWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack lets WebSocket upgrades through: an upgraded connection is never compressed.
func (w *compressWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("web: the underlying ResponseWriter does not support hijacking")
	}
	w.decided = true
	return h.Hijack()
}

func bodiless(status int) bool {
	return status == http.StatusNoContent || status == http.StatusNotModified || (status >= 100 && status < 200)
}

func acceptsGzip(h http.Header) bool {
	for _, v := range h.Values("Accept-Encoding") {
		for _, part := range strings.Split(v, ",") {
			name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
			if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
				continue
			}
			if q, ok := strings.CutPrefix(strings.ReplaceAll(strings.TrimSpace(params), " ", ""), "q="); ok {
				if f, err := strconv.ParseFloat(q, 64); err == nil && f <= 0 {
					return false
				}
			}
			return true
		}
	}
	return false
}

func compressible(mt string) bool {
	switch {
	case mt == "text/event-stream":
		return false
	case strings.HasPrefix(mt, "text/"), strings.HasSuffix(mt, "+json"), strings.HasSuffix(mt, "+xml"):
		return true
	}
	switch mt {
	case "application/json", "application/xml", "application/javascript", "application/x-javascript",
		"application/x-www-form-urlencoded", "application/problem+json", "image/svg+xml", "application/graphql-response+json":
		return true
	}
	return false
}
