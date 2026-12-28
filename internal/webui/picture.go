package webui

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

// Pictures of a repository are served to signed-in readers as what their
// content is, under a policy which runs nothing: an SVG file is a document
// which can hold scripts, and its address can be opened by itself.

const (
	// maxPictureBytes is the largest picture which is served.
	maxPictureBytes = 5 << 20
	// pictureMemory is what all pictures being answered may hold. A request
	// waits for room for the largest one, then keeps what it needs.
	pictureMemory = 4 * maxPictureBytes
	// pictureWrite is how long a reader may take to receive a picture, so that
	// slow ones do not keep that room.
	pictureWrite = 30 * time.Second
)

const (
	picturePolicy = "default-src 'none'; frame-ancestors 'none'; sandbox"
	// An SVG file brings its own styles. The sandbox still forbids scripts.
	svgPolicy = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; frame-ancestors 'none'; sandbox"
)

// isPicture reports a name which may be a picture. The content decides what it
// is served as, and whether it is served.
func isPicture(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg":
		return true
	default:
		return false
	}
}

func pictureURL(repo, rel string) string {
	return "/ui/img/" + url.PathEscape(repo) + "/" + escapedPath(rel)
}

// pictureType is the media type of a picture by its content, or empty.
func pictureType(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	case isSVG(data):
		return "image/svg+xml"
	default:
		return ""
	}
}

// maxSVGProlog is how far the first element of an SVG file is looked for.
const maxSVGProlog = 64 << 10

// isSVG reports XML whose first element is svg, with any prefix. Only the name
// of that element is read. Its attributes can be longer than the window, as
// where an editor keeps its own copy of a drawing, and can use entities which
// the document declares and this decoder does not know. An answer under the
// content policy of SVG runs nothing, whatever the namespace of the element.
func isSVG(data []byte) bool {
	data = bytes.TrimPrefix(data, []byte("\ufeff"))
	data = data[:min(len(data), maxSVGProlog)]
	decoder := xml.NewDecoder(bytes.NewReader(data))
	// Only markup and white space are read before the element, which every
	// encoding in use writes as ASCII.
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	for {
		rest := data[decoder.InputOffset():]
		if len(rest) > 1 && rest[0] == '<' && rest[1] != '?' && rest[1] != '!' {
			return isSVGName(rest[1:])
		}
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if t, ok := token.(xml.CharData); ok && len(bytes.TrimSpace(t)) > 0 {
			return false
		}
	}
}

// isSVGName reports markup which starts with the name of an svg element.
func isSVGName(markup []byte) bool {
	end := bytes.IndexAny(markup, " \t\r\n/>")
	if end < 0 {
		return false
	}
	prefix, local, prefixed := bytes.Cut(markup[:end], []byte(":"))
	if !prefixed {
		return string(prefix) == "svg"
	}
	return len(prefix) > 0 && !bytes.ContainsAny(prefix, "<&\"'=") && string(local) == "svg"
}

func (h *Handler) picture(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.find(r.PathValue("repo"))
	rel := r.PathValue("path")
	if !ok || rel == "" || !cleanPath(rel) || !isPicture(rel) {
		http.NotFound(w, r)
		return
	}
	id, size, err := h.source.AssetSize(r.Context(), repo.Name, path.Join(rootOf(repo), rel))
	if err != nil || size > maxPictureBytes {
		h.noPicture(w, r, repo.Name, rel, err)
		return
	}
	if err := h.pictures.Acquire(r.Context(), maxPictureBytes); err != nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "server busy", http.StatusServiceUnavailable)
		return
	}
	h.pictures.Release(maxPictureBytes - size)
	defer h.pictures.Release(size)
	data, err := h.source.ReadAsset(r.Context(), repo.Name, id, size)
	if err != nil {
		h.noPicture(w, r, repo.Name, rel, err)
		return
	}
	contentType := pictureType(data)
	if contentType == "" {
		http.NotFound(w, r)
		return
	}
	header := w.Header()
	header.Set("Content-Type", contentType)
	header.Set("Content-Length", strconv.Itoa(len(data)))
	policy := picturePolicy
	if contentType == "image/svg+xml" {
		policy = svgPolicy
	}
	header.Set("Content-Security-Policy", policy)
	// The deadline is that of the connection, so it is taken back afterwards.
	// A writer without one, as in tests, is left as it is.
	control := http.NewResponseController(w)
	if control.SetWriteDeadline(time.Now().Add(pictureWrite)) == nil {
		defer func() {
			if control.Flush() == nil {
				_ = control.SetWriteDeadline(time.Time{})
			}
		}()
	}
	_, _ = w.Write(data)
}

// noPicture answers a picture which is not there or cannot be read now.
func (h *Handler) noPicture(w http.ResponseWriter, r *http.Request, repo, rel string, err error) {
	if err == nil || errors.Is(err, indexer.ErrDocumentNotFound) {
		http.NotFound(w, r)
		return
	}
	h.warn(r.Context(), "web picture unavailable", repo, rel)
	http.Error(w, "source unavailable", http.StatusServiceUnavailable)
}
