// Row icons for the table editor (design/17 CFG-F5): a single image uploaded through the
// asset upload path, and served back to staff by its hash.
//
// Config does not otherwise interpret an asset's bytes, and the image endpoint is the
// exception: it must, because it hands bytes to a browser under an image type. The rule
// is a sniffed allow-list. A blob is served as image/png or image/webp only when its first
// bytes are that format's signature, and anything else is a 404, so no stored bytes (a
// pack, a config document, an upload that claims to be a picture) can reach a staff
// browser as a type it would render or run. nosniff stops the browser second-guessing.
//
// The upload side applies the same check before a byte is stored, so an asset of kind
// "image" is always one the endpoint will serve.

package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/otomo-live/otomo/services/config/internal/blob"
)

// imagesPath is registered in both the route table and Handlers.implemented.
const imagesPath = "/api/admin/config/images/{sha256}"

// ImageKind is the asset kind an image upload is recorded under. It is reserved: an
// upload that names it goes through the image rules whether or not it set mode=image.
const ImageKind = "image"

// imageMode is the value of the upload's mode= query parameter that selects the image
// rules. It is the only mode there is; an empty mode is an ordinary asset upload.
const imageMode = "image"

// MaxImageBytes caps an image upload, and the endpoint serves nothing larger. A row icon
// is a thumbnail; 4 MiB is generous for one and keeps a table of them cheap to load.
const MaxImageBytes = 4 << 20

// imageSniffLen is how many leading bytes the format check reads: WebP's signature is
// the longest at twelve.
const imageSniffLen = 12

var pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// ImageType returns the Content-Type for an image whose first bytes are head, or "" when
// they are neither PNG nor WebP. head may be shorter than imageSniffLen, in which case
// it is not an image: no PNG or WebP file is that short.
func ImageType(head []byte) string {
	switch {
	case bytes.HasPrefix(head, pngSignature):
		return "image/png"
	case len(head) >= 12 && bytes.Equal(head[0:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")):
		return "image/webp"
	default:
		return ""
	}
}

// readImageHead reads up to imageSniffLen bytes. A short read is not an error: it is an
// input too small to be an image, which ImageType reports.
func readImageHead(r io.Reader) ([]byte, error) {
	head := make([]byte, imageSniffLen)
	n, err := io.ReadFull(r, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return head[:n], nil
}

// imageUploadBody checks an image upload's leading bytes and returns a reader of the
// whole body for blob.Put, so the check costs no temp file and a refused upload stores
// nothing. ok is false when a response has already been written.
func imageUploadBody(w http.ResponseWriter, r *http.Request, body io.Reader) (io.Reader, bool) {
	head, err := readImageHead(body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeImageTooLarge(w, r)
			return nil, false
		}
		WriteError(w, r, http.StatusBadRequest, "bad_request", "could not read the request body")
		return nil, false
	}
	if ImageType(head) == "" {
		WriteError(w, r, http.StatusUnsupportedMediaType, "unsupported_image",
			"an image upload must be a PNG or WebP file")
		return nil, false
	}
	return io.MultiReader(bytes.NewReader(head), body), true
}

func writeImageTooLarge(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
		fmt.Sprintf("an image upload may be at most %d bytes", MaxImageBytes))
}

// getImage serves GET /images/{sha256}. Auth has already established a viewer.
//
// Every refusal is the same 404, whether the hash is malformed, unknown, too large or
// not an image, so the endpoint cannot be used to learn what else the blob store holds.
func (h *Handlers) getImage(w http.ResponseWriter, r *http.Request) {
	if h.Blobs == nil {
		h.internalError(w, r, errors.New("no blob store configured"))
		return
	}
	sha := r.PathValue("sha256")

	f, size, err := h.Blobs.Open(sha)
	switch {
	case errors.Is(err, blob.ErrInvalidHash), errors.Is(err, blob.ErrNotFound):
		writeImageNotFound(w, r)
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}
	defer func() { _ = f.Close() }()

	if size > MaxImageBytes {
		writeImageNotFound(w, r)
		return
	}
	head, err := readImageHead(f)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	contentType := ImageType(head)
	if contentType == "" {
		writeImageNotFound(w, r)
		return
	}

	// The hash names the bytes, so the response never changes: the browser may keep it
	// as long as it likes, privately, since it came from behind a staff token.
	etag := `"` + sha + `"`
	header := w.Header()
	header.Set("Content-Type", contentType)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, max-age=31536000, immutable")
	header.Set("ETag", etag)
	// Opened directly rather than as an <img>, the response is still only a picture.
	header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if match := r.Header.Get("If-None-Match"); match == etag || match == "*" {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	header.Set("Content-Length", fmt.Sprint(size))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(head)
	_, _ = io.Copy(w, f)
}

func writeImageNotFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "not_found", "no image with that hash")
}
