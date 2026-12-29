package cdn

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Store is the slice of an S3-compatible object store the CDN sync needs: ask whether
// an object exists and how large it is, and write one from a local file.
//
// It is an interface so another provider can be added without touching the sync worker,
// and so tests can use an in-memory store. R2 is the only implementation today.
type Store interface {
	// Head reports whether key exists and its size.
	Head(ctx context.Context, key string) (size int64, found bool, err error)
	// Put writes f (size bytes) under key. sha256hex is the SHA-256 of the whole
	// content; the store verifies the body against it, so a corrupt local file is
	// refused instead of being published under a content-addressed name.
	Put(ctx context.Context, key string, f *os.File, size int64, sha256hex string, o PutOptions) error
}

// PutOptions are the object headers a Put sets.
type PutOptions struct {
	ContentType  string
	CacheControl string
}

// S3 is a minimal path-style S3 client with SigV4 request signing. It exists instead of
// the AWS SDK because Patch needs exactly two calls (HEAD and a single streamed PUT of a
// file), and the SDK would add a large dependency tree and buffer memory on a host that
// has little to spare. A single PUT carries objects up to 5 GiB; a larger blob (Config's
// chunked uploads allow more, design/02-config.md §4c) goes up as a multipart upload.
type S3 struct {
	Endpoint  *url.URL // e.g. https://<account>.r2.cloudflarestorage.com
	Bucket    string
	Region    string // "auto" for R2
	AccessKey string
	SecretKey string
	HTTP      *http.Client
	Now       func() time.Time // tests pin the clock

	// MultipartThreshold is the size above which Put uses a multipart upload, and PartSize
	// the size of each part. Zero means 4 GiB and 256 MiB; tests set small values.
	MultipartThreshold int64
	PartSize           int64
}

// NewR2 builds the client for a Cloudflare R2 bucket.
func NewR2(endpoint, bucket, accessKey, secretKey string) (*S3, error) {
	if accessKey == "" || secretKey == "" {
		return nil, errNoKeys
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("cdn: endpoint %q is not an absolute URL", endpoint)
	}
	return &S3{
		Endpoint:  u,
		Bucket:    bucket,
		Region:    "auto",
		AccessKey: accessKey,
		SecretKey: secretKey,
		// No client-wide timeout, because a large upload is legitimately long; the sync worker
		// caller's context bounds each attempt.
		HTTP: &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute,
			MaxIdleConnsPerHost:   2,
		}},
		Now: time.Now,
	}, nil
}

func (s *S3) objectURL(key string) *url.URL {
	u := *s.Endpoint
	u.Path = "/" + s.Bucket + "/" + key
	u.RawPath = ""
	return &u
}

// Head implements Store.
func (s *S3) Head(ctx context.Context, key string) (int64, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, s.objectURL(key).String(), nil)
	if err != nil {
		return 0, false, err
	}
	s.sign(req, emptySHA256)
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		n, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("cdn: head %s: bad Content-Length %q", key, resp.Header.Get("Content-Length"))
		}
		return n, true, nil
	case http.StatusNotFound:
		return 0, false, nil
	default:
		return 0, false, fmt.Errorf("cdn: head %s: %s", key, resp.Status)
	}
}

// Put implements Store. The payload hash is signed into the request (x-amz-content-sha256
// carries the real digest, not UNSIGNED-PAYLOAD), so the store rejects a body that does
// not hash to it.
func (s *S3) Put(ctx context.Context, key string, f *os.File, size int64, sha256hex string, o PutOptions) error {
	if size > s.multipartThreshold() {
		return s.putMultipart(ctx, key, f, size, sha256hex, o)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.objectURL(key).String(), io.NewSectionReader(f, 0, size))
	if err != nil {
		return err
	}
	req.ContentLength = size
	if o.ContentType != "" {
		req.Header.Set("Content-Type", o.ContentType)
	}
	if o.CacheControl != "" {
		req.Header.Set("Cache-Control", o.CacheControl)
	}
	s.sign(req, sha256hex)
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("cdn: put %s: %s: %s", key, resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

var (
	emptySHA256 = hex.EncodeToString(sum256(nil))
	errNoKeys   = errors.New("cdn: access key and secret key are required")
)

func sum256(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

func hmac256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// sign adds an AWS Signature Version 4 Authorization header to req. Signed headers are
// host, x-amz-content-sha256 and x-amz-date; Content-Type and Cache-Control are sent but
// not signed, which S3 and R2 both accept.
func (s *S3) sign(req *http.Request, payloadSHA string) {
	s.signWith(req, payloadSHA)
}

// signWith is sign with extra header names added to the signed set. The upload path never
// needs extras; the parameter exists so the signer can be checked against AWS published
// test vector, which signs a Range header.
func (s *S3) signWith(req *http.Request, payloadSHA string, extra ...string) {
	now := s.Now().UTC()
	date := now.Format("20060102")
	stamp := now.Format("20060102T150405Z")
	req.Header.Set("x-amz-date", stamp)
	req.Header.Set("x-amz-content-sha256", payloadSHA)

	host := req.URL.Host
	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	names := append([]string{"host", "x-amz-content-sha256", "x-amz-date"}, extra...)
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, n := range names {
		v := strings.TrimSpace(req.Header.Get(n))
		if n == "host" {
			v = host
		}
		canonHeaders.WriteString(n + ":" + v + "\n")
	}
	signedHeaders := strings.Join(names, ";")
	canonical := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery(req.URL),
		canonHeaders.String(),
		signedHeaders,
		payloadSHA,
	}, "\n")

	scope := date + "/" + s.Region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(sum256([]byte(canonical)))

	k := hmac256([]byte("AWS4"+s.SecretKey), date)
	k = hmac256(k, s.Region)
	k = hmac256(k, "s3")
	k = hmac256(k, "aws4_request")
	sig := hex.EncodeToString(hmac256(k, toSign))

	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.AccessKey+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+sig)
}
