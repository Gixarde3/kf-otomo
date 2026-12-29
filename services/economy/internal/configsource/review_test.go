package configsource

// Review tests (2026-10-28) for the bundle reader's limits and the 304 path.

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/metrics"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

type member struct {
	name, body, link string
	typ              byte
	size             int64 // when > len(body), the rest is zeros
}

func tarGz(t *testing.T, members []member) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	tw := tar.NewWriter(gz)
	for _, m := range members {
		size := int64(len(m.body))
		if m.size > size {
			size = m.size
		}
		typ := m.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		if typ != tar.TypeReg {
			size = 0
		}
		if err := tw.WriteHeader(&tar.Header{Name: m.name, Mode: 0o600, Size: size, Typeflag: typ, Linkname: m.link}); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := io.WriteString(tw, m.body); err != nil {
				t.Fatal(err)
			}
			if _, err := io.CopyN(tw, zeros{}, size-int64(len(m.body))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// TestReviewDecompressedSizeIsUnbounded: maxBundleBytes limits the *compressed* stream. A member this
// service skips is still inflated in full, so a small bundle can cost gigabytes of inflate work. It
// costs no memory (the skipped member is never buffered), which is why this is a CPU/time concern
// and not an allocation one.
func TestReviewDecompressedSizeIsUnbounded(t *testing.T) {
	const inflated = 1 << 30
	body := tarGz(t, []member{
		{name: "config/" + rules.NamespaceRules + ".json", body: goodRulesDoc},
		{name: "config/padding.json", size: inflated},
	})
	start := time.Now()
	docs, err := readBundle(io.LimitReader(bytes.NewReader(body), maxBundleBytes))
	t.Logf("compressed %d bytes (limit %d), inflated >%d bytes, err=%v, docs=%d, took %s",
		len(body), maxBundleBytes, inflated, err, len(docs), time.Since(start).Round(time.Millisecond))
}

// TestReviewMemberShapes: names and types a hostile or corrupt archive could carry.
func TestReviewMemberShapes(t *testing.T) {
	cases := []struct {
		name    string
		members []member
	}{
		{"symlink posing as a document", []member{
			{name: "config/" + rules.NamespaceRules + ".json", body: goodRulesDoc},
			{name: "config/" + rules.NamespaceShop + ".json", typ: tar.TypeSymlink, link: "../../etc/passwd"}}},
		{"traversal name", []member{
			{name: "config/../config/" + rules.NamespaceRules + ".json", body: goodRulesDoc}}},
		{"absolute name", []member{
			{name: "/config/" + rules.NamespaceRules + ".json", body: goodRulesDoc}}},
		{"oversized wanted member", []member{
			{name: "config/" + rules.NamespaceRules + ".json", body: goodRulesDoc, size: maxMemberBytes + 1}}},
		{"duplicate member, second wins", []member{
			{name: "config/" + rules.NamespaceRules + ".json", body: goodRulesDoc},
			{name: "./config/" + rules.NamespaceRules + ".json", body: `{"currencies":[]}`}}},
	}
	for _, c := range cases {
		docs, err := readBundle(bytes.NewReader(tarGz(t, c.members)))
		keys := make([]string, 0, len(docs))
		for k, v := range docs {
			keys = append(keys, fmt.Sprintf("%s(%dB)", k, len(v)))
		}
		var loadErr error
		if err == nil {
			_, loadErr = rules.Load(docs, "1", "config")
		}
		t.Logf("%-32s readBundle err=%v docs=%v load err=%v", c.name, err, keys, firstLine(loadErr))
	}
}

func firstLine(err error) string {
	if err == nil {
		return "<nil>"
	}
	return strings.SplitN(err.Error(), ";", 2)[0]
}

// TestReview304WithABody: a 304 must not have a body, and Go's transport does not read one. If
// something between economy and Config sends one anyway (with a Content-Length), the stray bytes
// stay on the kept-alive connection. This pins what the *next* refresh sees.
func TestReview304WithABody(t *testing.T) {
	good := tarGz(t, []member{{name: "config/" + rules.NamespaceRules + ".json", body: goodRulesDoc}})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					req, err := http.ReadRequest(r)
					if err != nil {
						return
					}
					_, _ = io.Copy(io.Discard, req.Body)
					if req.Header.Get("If-None-Match") == "" {
						fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nETag: \"1\"\r\nX-Otomo-Release: 1\r\nContent-Length: %d\r\n\r\n", len(good))
						_, _ = c.Write(good)
						continue
					}
					fmt.Fprintf(c, "HTTP/1.1 304 Not Modified\r\nETag: \"1\"\r\nContent-Length: 12\r\n\r\nstray-bytes!")
				}
			}(conn)
		}
	}()

	srv := &fakeSrv{URL: "http://" + ln.Addr().String()}
	client, holder := newClientURL(t, srv.URL)
	for i := 1; i <= 4; i++ {
		err := client.Refresh(context.Background())
		t.Logf("refresh %d: err=%v release=%s", i, err, holder.Set().Release())
	}
}

type fakeSrv struct{ URL string }

func newClientURL(t *testing.T, base string) (*Client, *Holder) {
	t.Helper()
	keyPath := filepath.Join(t.TempDir(), "config_service.key")
	if err := os.WriteFile(keyPath, []byte("c2VydmljZS1rZXktZm9yLXRlc3RzLW9ubHktMzJieXRlcw==\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	holder := &Holder{}
	client, err := New(base, "staging", keyPath, holder, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	return client, holder
}
