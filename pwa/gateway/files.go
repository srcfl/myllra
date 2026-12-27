package gateway

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// files is the built app in memory: each file as it is, and as the build compressed it.
type files struct {
	byPath map[string]*file
	index  *file
	policy string
}

type file struct {
	contentType string
	etag        string
	cache       string
	plain       []byte
	packed      map[string][]byte // by content encoding
}

var packings = []struct{ encoding, suffix string }{{"br", ".br"}, {"gzip", ".gz"}}

var contentTypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".svg":         "image/svg+xml; charset=utf-8",
	".png":         "image/png",
	".ico":         "image/x-icon",
	".woff2":       "font/woff2",
	".txt":         "text/plain; charset=utf-8",
	".json":        "application/json",
	".webmanifest": "application/manifest+json",
}

func readFiles(app fs.FS) (*files, error) {
	f := &files{byPath: map[string]*file{}}
	if app == nil {
		return f, nil
	}
	err := fs.WalkDir(app, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(name, ".br") || strings.HasSuffix(name, ".gz") {
			return err
		}
		body, err := fs.ReadFile(app, name)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		one := &file{plain: body, packed: map[string][]byte{}, etag: `"` + hex.EncodeToString(sum[:12]) + `"`, cache: "no-cache"}
		if one.contentType = contentTypes[path.Ext(name)]; one.contentType == "" {
			if one.contentType = mime.TypeByExtension(path.Ext(name)); one.contentType == "" {
				one.contentType = "application/octet-stream"
			}
		}
		// The build puts a hash of the content in these names.
		if strings.HasPrefix(name, "assets/") {
			one.cache = "public, max-age=31536000, immutable"
		}
		for _, p := range packings {
			if packed, err := fs.ReadFile(app, name+p.suffix); err == nil {
				one.packed[p.encoding] = packed
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		f.byPath["/"+name] = one
		return nil
	})
	if err != nil {
		return nil, err
	}
	f.index = f.byPath["/index.html"]
	if f.index == nil {
		return nil, errors.New("the built app has no index.html")
	}
	f.policy = policy(f.index.plain)
	return f, nil
}

var inlineStyle = regexp.MustCompile(`(?s)<style>(.*?)</style>`)

// policy is the Content-Security-Policy of the app's page. The page shows what others wrote, so
// nothing runs but the app's own files, and only the page's own inline style counts.
func policy(index []byte) string {
	styles := "'self'"
	for _, m := range inlineStyle.FindAllSubmatch(index, -1) {
		sum := sha256.Sum256(m[1])
		styles += " 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	return "default-src 'none'; script-src 'self'; style-src " + styles + "; font-src 'self'; img-src 'self' data: blob:; " +
		"connect-src 'self'; manifest-src 'self'; worker-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'; " +
		"require-trusted-types-for 'script'; trusted-types myllra"
}

// serve gives a file, or the app's page for every address that is one of its views.
func (f *files) serve(w http.ResponseWriter, r *http.Request) {
	if f.index == nil {
		http.Error(w, "The app is not built into this gateway. Run npm ci and npm run build in pwa/web, then build the gateway again.", http.StatusServiceUnavailable)
		return
	}
	one := f.byPath[r.URL.Path]
	if one == nil {
		// A missing script must not be answered with a page.
		if strings.HasPrefix(r.URL.Path, "/assets/") || strings.HasPrefix(r.URL.Path, "/auth/") || strings.HasPrefix(r.URL.Path, "/push/") || path.Ext(r.URL.Path) != "" {
			http.NotFound(w, r)
			return
		}
		one = f.index
	}
	h := w.Header()
	if one == f.index {
		h.Set("Content-Security-Policy", f.policy)
	} else {
		// A worker takes the policy of its own file: what it may fetch, and nothing else.
		h.Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; script-src 'self'")
	}
	h.Set("Content-Type", one.contentType)
	h.Set("Cache-Control", one.cache)
	h.Set("ETag", one.etag)
	h.Add("Vary", "Accept-Encoding")
	if matches(r.Header.Get("If-None-Match"), one.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body := one.plain
	for _, p := range packings {
		if packed := one.packed[p.encoding]; packed != nil && accepts(r, p.encoding) {
			h.Set("Content-Encoding", p.encoding)
			body = packed
			break
		}
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

func matches(header, etag string) bool {
	for one := range strings.SplitSeq(header, ",") {
		if strings.TrimPrefix(strings.TrimSpace(one), "W/") == etag {
			return true
		}
	}
	return false
}

// accepts reports whether the client takes this content encoding.
func accepts(r *http.Request, encoding string) bool {
	for one := range strings.SplitSeq(r.Header.Get("Accept-Encoding"), ",") {
		name, weight, _ := strings.Cut(one, ";")
		if strings.TrimSpace(name) == encoding {
			q, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(weight), "q="), 64)
			return weight == "" || err != nil || q > 0
		}
	}
	return false
}
