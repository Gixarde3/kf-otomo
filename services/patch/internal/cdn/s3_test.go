package cdn

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSignatureMatchesAWSVector checks the SigV4 signer against the GET Object example
// in the AWS S3 documentation (Signature Calculations for the Authorization Header),
// the one request whose published signature can be reproduced here. Matching it means a
// real S3-compatible endpoint will agree with the canonicalisation and key derivation.
func TestSignatureMatchesAWSVector(t *testing.T) {
	s := &S3{
		Region:    "us-east-1",
		AccessKey: "AKIAIOSFODNN7EXAMPLE",
		SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Now:       func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) },
	}
	u, _ := url.Parse("https://examplebucket.s3.amazonaws.com/test.txt")
	req := &http.Request{Method: "GET", URL: u, Header: http.Header{}}
	req.Header.Set("Range", "bytes=0-9")
	s.signWith(req, emptySHA256, "range")

	const want = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization =\n%s\nwant\n%s", got, want)
	}
}

func TestHeadAndPut(t *testing.T) {
	var gotPut []byte
	var putHash, putCC, putAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/bkt/") {
			t.Errorf("path = %q, want it under /bkt/", r.URL.Path)
		}
		switch {
		case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/missing"):
			w.WriteHeader(404)
		case r.Method == http.MethodHead:
			w.Header().Set("Content-Length", "5")
		case r.Method == http.MethodPut:
			gotPut, _ = io.ReadAll(r.Body)
			putHash = r.Header.Get("x-amz-content-sha256")
			putCC = r.Header.Get("Cache-Control")
			putAuth = r.Header.Get("Authorization")
		}
	}))
	defer srv.Close()

	s, err := NewR2(srv.URL, "bkt", "AK", "SK")
	if err != nil {
		t.Fatal(err)
	}
	s.HTTP = srv.Client()

	if size, found, err := s.Head(context.Background(), "blobs/a"); err != nil || !found || size != 5 {
		t.Fatalf("Head(existing) = %d, %t, %v", size, found, err)
	}
	if _, found, err := s.Head(context.Background(), "missing"); err != nil || found {
		t.Fatalf("Head(missing) found=%t err=%v", found, err)
	}

	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(path)
	defer f.Close()
	const sha = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" // sha256("hello")
	if err := s.Put(context.Background(), "blobs/x", f, 5, sha, PutOptions{CacheControl: "immutable"}); err != nil {
		t.Fatal(err)
	}
	if string(gotPut) != "hello" || putHash != sha || putCC != "immutable" || !strings.HasPrefix(putAuth, "AWS4-HMAC-SHA256 ") {
		t.Errorf("put body=%q hash=%q cc=%q auth=%q", gotPut, putHash, putCC, putAuth)
	}
}

func TestNewR2RequiresKeysAndURL(t *testing.T) {
	if _, err := NewR2("https://x.example.com", "b", "", "s"); err == nil {
		t.Error("an empty access key must be refused")
	}
	if _, err := NewR2("not a url", "b", "a", "s"); err == nil {
		t.Error("a non-URL endpoint must be refused")
	}
}
