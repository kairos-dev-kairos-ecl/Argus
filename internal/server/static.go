package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

// contentTypes are the types of the files in a built dashboard. The mime package
// would also ask the system, and the registry of Windows can say anything.
var contentTypes = map[string]string{
	".css":   "text/css; charset=utf-8",
	".html":  "text/html; charset=utf-8",
	".ico":   "image/x-icon",
	".jpg":   "image/jpeg",
	".js":    "text/javascript; charset=utf-8",
	".json":  "application/json",
	".png":   "image/png",
	".svg":   "image/svg+xml",
	".ttf":   "font/ttf",
	".txt":   "text/plain; charset=utf-8",
	".wasm":  "application/wasm",
	".webp":  "image/webp",
	".woff":  "font/woff",
	".woff2": "font/woff2",
}

// Dashboard serves the web interface: its files, and for every other path the app,
// which finds out by itself what to show.
type Dashboard struct {
	files map[string]staticFile // by path, without the slash in front
}

type staticFile struct {
	contentType string
	cache       string
	plain       encoded
	gzip        encoded // without content if it would not be smaller
}

// encoded is a file as it is sent.
type encoded struct {
	content []byte
	etag    string
}

func newEncoded(content []byte) encoded {
	return encoded{content: content, etag: fmt.Sprintf(`"%x"`, sha256.Sum256(content))}
}

// compressible are the types that gzip makes smaller. Images and web fonts are
// compressed already.
var compressible = map[string]bool{
	".css": true, ".html": true, ".js": true, ".json": true, ".svg": true, ".ttf": true, ".txt": true, ".wasm": true,
}

func compress(content []byte) ([]byte, error) {
	var b bytes.Buffer
	w, err := gzip.NewWriterLevel(&b, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(content); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// acceptsGzip reads the Accept-Encoding header (RFC 9110, section 12.5.3).
func acceptsGzip(r *http.Request) bool {
	others := false
	for entry := range strings.SplitSeq(strings.Join(r.Header.Values("Accept-Encoding"), ","), ",") {
		coding, weight, weighted := strings.Cut(entry, ";")
		wanted := true
		if weighted {
			name, value, _ := strings.Cut(strings.TrimSpace(weight), "=")
			q, err := strconv.ParseFloat(value, 64)
			wanted = strings.EqualFold(name, "q") && err == nil && q > 0
		}
		switch strings.ToLower(strings.TrimSpace(coding)) {
		case "gzip":
			return wanted
		case "*":
			others = wanted
		}
	}
	return others
}

// NewDashboard returns a Dashboard with the files of a build. There are none if the
// program was built without the dashboard.
func NewDashboard(files fs.FS) (*Dashboard, error) {
	d := &Dashboard{files: map[string]staticFile{}}
	// Only what is found here can ever be served
	err := fs.WalkDir(files, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			return err
		}
		content, err := fs.ReadFile(files, name)
		if err != nil {
			return err
		}
		f := staticFile{plain: newEncoded(content), contentType: contentTypes[path.Ext(name)], cache: "no-cache"} // ask each time
		if compressible[path.Ext(name)] {
			packed, err := compress(content) // once, not for every request
			if err != nil {
				return err
			}
			if len(packed) < len(content) {
				f.gzip = newEncoded(packed)
			}
		}
		if f.contentType == "" {
			f.contentType = "application/octet-stream"
		}
		if isAsset(name) {
			f.cache = "public, max-age=31536000, immutable"
		}
		d.files[name] = f
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("dashboard: %w", err)
	}
	return d, nil
}

// isAsset reports whether Vite has put the file there, with a hash of the content in
// its name.
func isAsset(name string) bool { return strings.HasPrefix(name, "assets/") }

// Built reports whether there is a dashboard to serve.
func (d *Dashboard) Built() bool {
	_, ok := d.files["index.html"]
	return ok
}

func (d *Dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !d.Built() {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("This argus was built without the dashboard. The API works.\n" +
			"To add it, run \"npm ci\" and \"npm run build\" in the web directory, and then build argus again.\n"))
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	f, ok := d.files[name]
	if !ok {
		// An old page can ask for a file of the build before
		if isAsset(name + "/") {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		f = d.files["index.html"]
	}
	h := w.Header()
	h.Set("Content-Type", f.contentType)
	h.Set("Cache-Control", f.cache)
	body := f.plain
	if f.gzip.content != nil {
		h.Add("Vary", "Accept-Encoding")
		if acceptsGzip(r) {
			body = f.gzip
			h.Set("Content-Encoding", "gzip")
			// ServeContent leaves it out for an encoded file, unless it sends a range
			h.Set("Content-Length", strconv.Itoa(len(body.content)))
		}
	}
	h.Set("ETag", body.etag)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body.content))
}
