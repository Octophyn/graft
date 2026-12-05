package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft/errs"
)

// StaticOption configures Static.
type StaticOption func(*staticOpts)

type staticOpts struct {
	index     string
	spa       string
	cache     string
	dotfiles  bool
	auth      *AuthSpec
	authIsSet bool
}

// StaticIndex sets the file served for a directory (default "index.html").
// An empty name turns index files off: a directory is then a 404 (there are
// never directory listings).
func StaticIndex(name string) StaticOption { return func(o *staticOpts) { o.index = name } }

// StaticSPA serves fallback (typically "index.html") for any path that is not
// a file and has no extension, so a single-page application's client-side
// routes load the application. Paths with an extension (a missing .js or
// .png) stay 404.
func StaticSPA(fallback string) StaticOption { return func(o *staticOpts) { o.spa = fallback } }

// StaticCache sets Cache-Control. The default, "no-cache", lets browsers
// keep files but revalidate them on every use (a 304 when unchanged, thanks to
// the ETag). For fingerprinted assets (app.3f9a2c.js), use
// StaticCache(365*24*time.Hour, true): cached for a year, never revalidated.
func StaticCache(maxAge time.Duration, immutable bool) StaticOption {
	return func(o *staticOpts) {
		o.cache = "public, max-age=" + strconv.FormatInt(int64(maxAge/time.Second), 10)
		if immutable {
			o.cache += ", immutable"
		}
	}
}

// StaticDotfiles serves files and directories whose names start with a dot.
// They are refused by default, so a stray .git or .env is never published.
func StaticDotfiles() StaticOption { return func(o *staticOpts) { o.dotfiles = true } }

// StaticAuth requires access for every file, as Endpoint.Auth does (for
// example web.Authenticated()). Without it, static files are public.
func StaticAuth(a *AuthSpec) StaticOption {
	return func(o *staticOpts) { o.auth, o.authIsSet = a, true }
}

// Static serves the files of fsys under prefix: an embed.FS compiled into the
// binary, or os.DirFS for files on disk.
//
//	//go:embed dist
//	var dist embed.FS
//	sub, _ := fs.Sub(dist, "dist")
//	web.Static(r, "/app", sub, web.StaticSPA("index.html"))
//
// GET and HEAD are answered with the file, its content type, a strong ETag
// (from the content) and Cache-Control; If-None-Match and If-Modified-Since
// give 304, Range requests are honoured. When the client accepts it, a
// precompressed sibling (name.br, name.gz) is sent instead, with
// Content-Encoding. There are no directory listings, dotfiles are refused
// (see StaticDotfiles), and a path cannot leave fsys. A missing file is a 404
// failure envelope. Static routes are not part of the API descriptor.
func Static(r *Router, prefix string, fsys fs.FS, opts ...StaticOption) {
	if fsys == nil {
		panic("web: Static needs a file system")
	}
	o := staticOpts{index: "index.html", cache: "no-cache"}
	for _, opt := range opts {
		opt(&o)
	}
	prefix = "/" + strings.Trim(prefix, "/")
	if prefix == "/" {
		prefix = ""
	}
	s := &staticServer{fsys: fsys, o: o, etags: map[string]string{}}
	access := Access{Endpoint: "static " + prefix + "/", Auth: o.auth, Public: !o.authIsSet}
	core := r.core
	h := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if g := core.loadGuard(); g != nil {
			var err error
			if req, err = g.Authorize(req, access); err != nil {
				WriteError(w, req, err)
				return
			}
		} else if access.Auth != nil {
			WriteError(w, req, errAuthNotConfigured) // fail closed, as endpoints do
			return
		}
		s.serve(w, req)
	})
	meta := &Route{Name: access.Endpoint, Public: access.Public, Auth: o.auth, Internal: true}
	r.handle("GET "+prefix+"/{file...}", h, meta)
	if prefix != "" {
		r.handle("GET "+prefix, h, meta)
	}
}

var errFileNotFound = errs.NotFound("FILE_NOT_FOUND", "no such file")

type staticServer struct {
	fsys fs.FS
	o    staticOpts

	mu    sync.Mutex
	etags map[string]string // name|size|modtime -> ETag
}

func (s *staticServer) serve(w http.ResponseWriter, req *http.Request) {
	name := path.Clean("/" + req.PathValue("file"))[1:]
	if name == "" {
		name = "."
	}
	if !fs.ValidPath(name) || (!s.o.dotfiles && hasDotSegment(name)) {
		WriteError(w, req, errFileNotFound)
		return
	}
	info, err := fs.Stat(s.fsys, name)
	if err == nil && info.IsDir() {
		if s.o.index == "" {
			err = fs.ErrNotExist
		} else {
			name = path.Join(name, s.o.index)
			info, err = fs.Stat(s.fsys, name)
		}
	}
	if err != nil && s.o.spa != "" && path.Ext(name) == "" {
		name = s.o.spa
		info, err = fs.Stat(s.fsys, name)
		w.Header().Set("Cache-Control", "no-cache") // the shell must always be fresh
	}
	if err != nil || info.IsDir() {
		WriteError(w, req, errFileNotFound)
		return
	}
	h := w.Header()
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", s.o.cache)
	}
	// A precompressed sibling, when the client accepts its encoding.
	served, sinfo := name, info
	for _, enc := range []struct{ ext, name string }{{".br", "br"}, {".gz", "gzip"}} {
		if !acceptsEncoding(req.Header.Get("Accept-Encoding"), enc.name) {
			continue
		}
		if ci, err := fs.Stat(s.fsys, name+enc.ext); err == nil && !ci.IsDir() {
			served, sinfo = name+enc.ext, ci
			h.Set("Content-Encoding", enc.name)
			break
		}
	}
	if served != name || s.hasVariant(name) {
		h.Add("Vary", "Accept-Encoding")
	}
	f, err := s.fsys.Open(served)
	if err != nil {
		WriteError(w, req, errFileNotFound)
		return
	}
	defer f.Close()
	content, ok := f.(io.ReadSeeker)
	if !ok {
		b, err := io.ReadAll(f)
		if err != nil {
			WriteError(w, req, errs.Internal(err))
			return
		}
		content = bytes.NewReader(b)
	}
	etag, err := s.etag(served, sinfo, content)
	if err != nil {
		WriteError(w, req, errs.Internal(err))
		return
	}
	h.Set("ETag", etag)
	// The name, not the served variant's: the content type is the original's.
	http.ServeContent(w, req, path.Base(name), sinfo.ModTime(), content)
}

func (s *staticServer) hasVariant(name string) bool {
	for _, ext := range []string{".br", ".gz"} {
		if _, err := fs.Stat(s.fsys, name+ext); err == nil {
			return true
		}
	}
	return false
}

// etag is a strong ETag from the file's content, computed once per version
// of the file (its name, size and modification time).
func (s *staticServer) etag(name string, info fs.FileInfo, content io.ReadSeeker) (string, error) {
	key := name + "|" + strconv.FormatInt(info.Size(), 10) + "|" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
	s.mu.Lock()
	tag, ok := s.etags[key]
	s.mu.Unlock()
	if ok {
		return tag, nil
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, content); err != nil {
		return "", err
	}
	if _, err := content.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	tag = `"` + hex.EncodeToString(sum.Sum(nil)[:16]) + `"`
	s.mu.Lock()
	s.etags[key] = tag
	s.mu.Unlock()
	return tag, nil
}

func hasDotSegment(name string) bool {
	for _, seg := range strings.Split(name, "/") {
		if strings.HasPrefix(seg, ".") && seg != "." {
			return true
		}
	}
	return false
}

// acceptsEncoding reports whether an Accept-Encoding header allows enc (not
// listed with q=0).
func acceptsEncoding(header, enc string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), enc) && strings.TrimSpace(name) != "*" {
			continue
		}
		params = strings.ReplaceAll(strings.ToLower(params), " ", "")
		return params != "q=0" && params != "q=0.0" && params != "q=0.00" && params != "q=0.000"
	}
	return false
}
