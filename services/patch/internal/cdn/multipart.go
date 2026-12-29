package cdn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultMultipartThreshold = 4 << 30
	defaultPartSize           = 256 << 20
	maxParts                  = 10000 // S3's limit on parts per upload
)

func (s *S3) multipartThreshold() int64 {
	if s.MultipartThreshold > 0 {
		return s.MultipartThreshold
	}
	return defaultMultipartThreshold
}

func (s *S3) partSize(size int64) int64 {
	p := s.PartSize
	if p <= 0 {
		p = defaultPartSize
	}
	// Grow the parts for a blob that would otherwise need more than S3 allows.
	if least := (size + maxParts - 1) / maxParts; p < least {
		p = least
	}
	return p
}

// putMultipart uploads f as an S3 multipart upload: initiate, one signed PUT per part (each
// part's own SHA-256 in x-amz-content-sha256, so the store checks every part), complete. A
// multipart object has no whole-body digest the store can check, so the local file is hashed
// against sha256hex first: a corrupt file is refused here instead of being published under a
// content-addressed name. On any failure the upload is aborted, so no parts are left billed.
func (s *S3) putMultipart(ctx context.Context, key string, f *os.File, size int64, sha256hex string, o PutOptions) error {
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, size)); err != nil {
		return fmt.Errorf("cdn: hash %s: %w", key, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha256hex {
		return fmt.Errorf("cdn: local file for %s hashes to %s, want %s", key, got, sha256hex)
	}

	init := s.objectRequest(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, nil)
	if o.ContentType != "" {
		init.Header.Set("Content-Type", o.ContentType)
	}
	if o.CacheControl != "" {
		init.Header.Set("Cache-Control", o.CacheControl)
	}
	s.sign(init, emptySHA256)
	var started struct {
		UploadID string `xml:"UploadId"`
	}
	if err := s.doXML(init, &started); err != nil {
		return fmt.Errorf("cdn: start multipart upload of %s: %w", key, err)
	}
	if started.UploadID == "" {
		return fmt.Errorf("cdn: start multipart upload of %s: no UploadId in the answer", key)
	}

	err := s.uploadParts(ctx, key, started.UploadID, f, size)
	if err != nil {
		// Abort on a fresh context: the caller's may be the reason we are here.
		actx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		abort := s.objectRequest(actx, http.MethodDelete, key, url.Values{"uploadId": {started.UploadID}}, nil)
		s.sign(abort, emptySHA256)
		if resp, aerr := s.HTTP.Do(abort); aerr == nil {
			resp.Body.Close()
		}
		return err
	}
	return nil
}

type completedPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

func (s *S3) uploadParts(ctx context.Context, key, uploadID string, f *os.File, size int64) error {
	part := s.partSize(size)
	var parts []completedPart
	for n, off := 1, int64(0); off < size; n, off = n+1, off+part {
		length := min(part, size-off)
		ph := sha256.New()
		if _, err := io.Copy(ph, io.NewSectionReader(f, off, length)); err != nil {
			return fmt.Errorf("cdn: hash part %d of %s: %w", n, key, err)
		}
		req := s.objectRequest(ctx, http.MethodPut, key,
			url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {uploadID}}, io.NewSectionReader(f, off, length))
		req.ContentLength = length
		s.sign(req, hex.EncodeToString(ph.Sum(nil)))
		resp, err := s.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("cdn: put part %d of %s: %w", n, key, err)
		}
		etag := resp.Header.Get("ETag")
		err = statusErr(resp, fmt.Sprintf("put part %d of %s", n, key))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if etag == "" {
			return fmt.Errorf("cdn: put part %d of %s: no ETag in the answer", n, key)
		}
		parts = append(parts, completedPart{PartNumber: n, ETag: etag})
	}

	body, err := xml.Marshal(struct {
		XMLName xml.Name        `xml:"CompleteMultipartUpload"`
		Parts   []completedPart `xml:"Part"`
	}{Parts: parts})
	if err != nil {
		return err
	}
	req := s.objectRequest(ctx, http.MethodPost, key, url.Values{"uploadId": {uploadID}}, bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/xml")
	s.sign(req, hex.EncodeToString(sum256(body)))
	// CompleteMultipartUpload can answer 200 with an <Error> body; doXML treats that as a failure.
	var done struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if err := s.doXML(req, &done); err != nil {
		return fmt.Errorf("cdn: complete multipart upload of %s: %w", key, err)
	}
	if done.XMLName.Local == "Error" {
		return fmt.Errorf("cdn: complete multipart upload of %s: %s: %s", key, done.Code, done.Message)
	}
	return nil
}

// objectRequest builds a request for key with a query encoded exactly as the signer
// canonicalises it.
func (s *S3) objectRequest(ctx context.Context, method, key string, q url.Values, body io.Reader) *http.Request {
	u := s.objectURL(key)
	u.RawQuery = encodeQuery(q)
	req, _ := http.NewRequestWithContext(ctx, method, u.String(), body)
	return req
}

func (s *S3) doXML(req *http.Request, out any) error {
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := statusErr(resp, ""); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if err := xml.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("unreadable answer: %w", err)
	}
	return nil
}

func statusErr(resp *http.Response, what string) error {
	if resp.StatusCode/100 == 2 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := strings.TrimSpace(string(body))
	if what != "" {
		return fmt.Errorf("cdn: %s: %s: %s", what, resp.Status, msg)
	}
	return errors.New(resp.Status + ": " + msg)
}

// awsEscape is SigV4's URI encoding: every byte except A-Z a-z 0-9 - _ . ~ as %XX.
func awsEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// encodeQuery is the canonical query string: keys sorted, then values, each key and value
// escaped with awsEscape, a key without a value written as "key=".
func encodeQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, awsEscape(k)+"="+awsEscape(v))
		}
	}
	return strings.Join(parts, "&")
}

// canonicalQuery is the query part of the canonical request: "" for none.
func canonicalQuery(u *url.URL) string {
	if u.RawQuery == "" {
		return ""
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return u.RawQuery
	}
	return encodeQuery(q)
}
