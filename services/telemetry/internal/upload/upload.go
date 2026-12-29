// Package upload reads a crash upload's multipart body under hard limits.
//
// It is the small streaming-upload helper this service owns instead of sharing one: services copy the
// few dozen lines they need rather than importing another service's internals (services/auth/README.md,
// "Scope"), so a change to Patch's recording upload can never change what this service accepts.
//
// What it guarantees, and each is a test:
//
//   - A byte cap on the whole body, enforced by http.MaxBytesReader before the multipart parser sees a
//     byte, and a cap on each part, enforced while reading it. An oversized upload costs the cap plus one
//     byte of memory, never as much as the client cares to send.
//   - Nothing is written to disk here. The report and the log are read into bounded buffers; the caller
//     decides what to keep and writes it to the service's own volume. There is no temp file outside that
//     volume because there is no temp file.
//   - The log's SHA-256 is computed while it is read and compared with the one the client declared. A
//     mismatch is refused, so a truncated upload is not stored as if it were whole.
//   - Parts are named from a closed set, each at most once. A part's file name is never read, so a name
//     like ../../etc/passwd has nothing to attach to.
//   - A part that declares a content transfer encoding other than identity is refused, and the helper
//     never decompresses anything: there is no decompression bomb because there is no decompression.
package upload

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
)

// Limits are the per-upload caps.
type Limits struct {
	Body   int64 // the whole request body, boundaries and headers included
	Report int64 // the "report" part
	Log    int64 // the "log" part
}

// Crash is what a crash upload carries.
type Crash struct {
	Report      []byte
	Log         []byte // nil when no log part was sent
	LogSHA256   string // computed over the bytes received, lowercase hex; "" with no log
	HasLog      bool
	DeclaredSHA string // what the client said, lowercase; "" when absent
}

// Errors, each mapped by the handler to one status and code.
var (
	ErrNotMultipart   = errors.New("the body must be multipart/form-data")
	ErrTooLarge       = errors.New("the upload is larger than the limit")
	ErrMalformed      = errors.New("the multipart body is malformed")
	ErrTimeout        = errors.New("the body took too long to arrive")
	ErrUnknownPart    = errors.New("an unknown part name")
	ErrDuplicatePart  = errors.New("a part was sent twice")
	ErrNoReport       = errors.New("the report part is required")
	ErrEncodedPart    = errors.New("a part declares a content encoding; only identity is accepted")
	ErrDigestMismatch = errors.New("the log does not hash to the declared sha256")
	ErrBadDigest      = errors.New("the declared sha256 is not 64 hex characters")
)

// ReadCrash parses a crash upload from r. w is passed to MaxBytesReader so the connection is closed
// after an oversized body rather than drained.
func ReadCrash(w http.ResponseWriter, r *http.Request, lim Limits) (*Crash, error) {
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return nil, ErrNotMultipart
	}
	if r.ContentLength > lim.Body {
		return nil, ErrTooLarge
	}
	r.Body = http.MaxBytesReader(w, r.Body, lim.Body)
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, ErrNotMultipart
	}

	out := &Crash{}
	seen := map[string]bool{}
	for parts := 0; ; parts++ {
		if parts > 8 { // three are allowed; a flood of empty parts is not a form
			return nil, ErrMalformed
		}
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, classify(err)
		}
		name := part.FormName()
		if seen[name] {
			_ = part.Close()
			return nil, ErrDuplicatePart
		}
		seen[name] = true
		if enc := part.Header.Get("Content-Transfer-Encoding"); enc != "" && !isIdentity(enc) {
			return nil, ErrEncodedPart
		}
		if part.Header.Get("Content-Encoding") != "" {
			return nil, ErrEncodedPart
		}
		switch name {
		case "report":
			b, err := readCapped(part, lim.Report)
			if err != nil {
				return nil, err
			}
			out.Report = b
		case "sha256":
			b, err := readCapped(part, 128)
			if err != nil {
				return nil, err
			}
			d := strings.ToLower(strings.TrimSpace(string(b)))
			if len(d) != 64 || !isHex(d) {
				return nil, ErrBadDigest
			}
			out.DeclaredSHA = d
		case "log":
			h := sha256.New()
			b, err := readCapped(io.TeeReader(part, h), lim.Log)
			if err != nil {
				return nil, err
			}
			out.Log, out.HasLog = b, true
			out.LogSHA256 = hex.EncodeToString(h.Sum(nil))
		default:
			return nil, ErrUnknownPart
		}
	}
	if out.Report == nil {
		return nil, ErrNoReport
	}
	if out.DeclaredSHA != "" && out.HasLog && out.DeclaredSHA != out.LogSHA256 {
		return nil, ErrDigestMismatch
	}
	if out.DeclaredSHA != "" && !out.HasLog {
		return nil, ErrMalformed
	}
	return out, nil
}

// readCapped reads at most max bytes. One more than max is read to tell "exactly at the cap" from
// "over it", and the extra byte is never kept.
func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, classify(err)
	}
	if int64(len(b)) > max {
		return nil, ErrTooLarge
	}
	return b, nil
}

func classify(err error) error {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return ErrTooLarge
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return ErrTimeout
	}
	return ErrMalformed
}

func isIdentity(enc string) bool {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "7bit", "8bit", "binary", "identity":
		return true
	}
	return false
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
