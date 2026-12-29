package cdn

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSignatureWithQueryMatchesAWSVectors checks the canonical query string against two
// more published examples from the same AWS page: a subresource with no value and a list
// with two parameters. The multipart calls depend on both forms.
func TestSignatureWithQueryMatchesAWSVectors(t *testing.T) {
	s := &S3{
		Region:    "us-east-1",
		AccessKey: "AKIAIOSFODNN7EXAMPLE",
		SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Now:       func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) },
	}
	for _, c := range []struct{ raw, sig string }{
		{"https://examplebucket.s3.amazonaws.com/?lifecycle", "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"},
		{"https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	} {
		u, _ := url.Parse(c.raw)
		req := &http.Request{Method: "GET", URL: u, Header: http.Header{}}
		s.sign(req, emptySHA256)
		if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature="+c.sig) {
			t.Errorf("%s: Authorization = %s, want signature %s", c.raw, got, c.sig)
		}
	}
}

// fakeMultipart is just enough of S3's multipart API to check what the client sends: each
// request's signature (recomputed with the same key and clock), each part's digest, and
// the order and ETags of the completion.
type fakeMultipart struct {
	t       *testing.T
	signer  *S3
	mu      sync.Mutex
	parts   map[int][]byte
	done    []byte
	aborted bool
	failAt  int
	cc      string
}

func (f *fakeMultipart) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	check, _ := http.NewRequest(r.Method, "https://"+r.Host+r.URL.RequestURI(), nil)
	f.signer.sign(check, r.Header.Get("x-amz-content-sha256"))
	if check.Header.Get("Authorization") != r.Header.Get("Authorization") {
		f.t.Errorf("%s %s: signature does not verify", r.Method, r.URL.RequestURI())
	}
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.cc = r.Header.Get("Cache-Control")
		_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up/1+x</UploadId></InitiateMultipartUploadResult>`))
	case r.Method == http.MethodPut:
		n, _ := strconv.Atoi(q.Get("partNumber"))
		sum := sha256.Sum256(body)
		if q.Get("uploadId") != "up/1+x" || hex.EncodeToString(sum[:]) != r.Header.Get("x-amz-content-sha256") {
			f.t.Errorf("part %d: upload id %q, digest header %s", n, q.Get("uploadId"), r.Header.Get("x-amz-content-sha256"))
		}
		if n == f.failAt {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.parts[n] = body
		w.Header().Set("ETag", `"etag-`+strconv.Itoa(n)+`"`)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		var c struct {
			Parts []completedPart `xml:"Part"`
		}
		if err := xml.Unmarshal(body, &c); err != nil {
			f.t.Fatal(err)
		}
		sort.Slice(c.Parts, func(i, j int) bool { return c.Parts[i].PartNumber < c.Parts[j].PartNumber })
		for i, p := range c.Parts {
			if p.PartNumber != i+1 || p.ETag != `"etag-`+strconv.Itoa(i+1)+`"` {
				f.t.Errorf("completion part %d = %+v", i, p)
			}
			f.done = append(f.done, f.parts[p.PartNumber]...)
		}
		_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><ETag>"x"</ETag></CompleteMultipartUploadResult>`))
	case r.Method == http.MethodDelete:
		f.aborted = true
		w.WriteHeader(http.StatusNoContent)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL)
	}
}

func TestPutUsesMultipartAboveTheThreshold(t *testing.T) {
	data := make([]byte, 10_000)
	_, _ = rand.Read(data)
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	path := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(failAt int, wantSHA string) (*fakeMultipart, error) {
		f := &fakeMultipart{t: t, parts: map[int][]byte{}, failAt: failAt}
		srv := httptest.NewTLSServer(f)
		t.Cleanup(srv.Close)
		s, err := NewR2(srv.URL, "bkt", "AK", "SK")
		if err != nil {
			t.Fatal(err)
		}
		s.HTTP = srv.Client()
		s.Now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
		s.MultipartThreshold, s.PartSize = 4096, 3000
		f.signer = s
		file, _ := os.Open(path)
		defer file.Close()
		return f, s.Put(context.Background(), "blobs/"+sha, file, int64(len(data)), wantSHA, PutOptions{CacheControl: "immutable"})
	}

	f, err := run(0, sha)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if len(f.parts) != 4 || string(f.done) != string(data) || f.cc != "immutable" || f.aborted {
		t.Fatalf("parts=%d done=%d bytes cc=%q aborted=%t", len(f.parts), len(f.done), f.cc, f.aborted)
	}

	f, err = run(3, sha)
	if err == nil || !f.aborted {
		t.Fatalf("a failed part: err=%v aborted=%t, want an error and an abort", err, f.aborted)
	}

	f, err = run(0, strings.Repeat("0", 64))
	if err == nil || len(f.parts) != 0 {
		t.Fatalf("a file that does not hash to its name: err=%v, %d parts sent", err, len(f.parts))
	}
}
