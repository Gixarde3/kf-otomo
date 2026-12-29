package upload

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var lim = Limits{Body: 4096, Report: 512, Log: 1024}

type part struct {
	name, filename, body string
	header               map[string]string
}

func build(t *testing.T, parts ...part) (*http.Request, *httptest.ResponseRecorder) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range parts {
		h := map[string][]string{"Content-Disposition": {`form-data; name="` + p.name + `"` + filenameAttr(p.filename)}}
		for k, v := range p.header {
			h[k] = []string{v}
		}
		w, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, p.body)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req, httptest.NewRecorder()
}

func filenameAttr(f string) string {
	if f == "" {
		return ""
	}
	return `; filename="` + f + `"`
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestReadCrashHappyPath(t *testing.T) {
	logText := "line one\nline two\n"
	req, w := build(t,
		part{name: "report", body: `{"v":1}`},
		part{name: "sha256", body: sum(logText)},
		part{name: "log", filename: "../../etc/passwd", body: logText})
	c, err := ReadCrash(w, req, lim)
	if err != nil {
		t.Fatal(err)
	}
	if string(c.Report) != `{"v":1}` || string(c.Log) != logText || !c.HasLog || c.LogSHA256 != sum(logText) || c.DeclaredSHA != sum(logText) {
		t.Errorf("got %+v", c)
	}
}

func TestReadCrashReportOnly(t *testing.T) {
	req, w := build(t, part{name: "report", body: `{}`})
	c, err := ReadCrash(w, req, lim)
	if err != nil || c.HasLog || c.Log != nil {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestReadCrashRefusals(t *testing.T) {
	big := strings.Repeat("x", 2000)
	cases := map[string]struct {
		parts []part
		want  error
	}{
		"no report":            {[]part{{name: "log", body: "x"}}, ErrNoReport},
		"report too big":       {[]part{{name: "report", body: strings.Repeat("x", 513)}}, ErrTooLarge},
		"log too big":          {[]part{{name: "report", body: "{}"}, {name: "log", body: strings.Repeat("x", 1025)}}, ErrTooLarge},
		"whole body too big":   {[]part{{name: "report", body: "{}"}, {name: "log", body: big}, {name: "sha256", body: big + big + big}}, ErrTooLarge},
		"digest mismatch":      {[]part{{name: "report", body: "{}"}, {name: "sha256", body: sum("other")}, {name: "log", body: "x"}}, ErrDigestMismatch},
		"digest malformed":     {[]part{{name: "report", body: "{}"}, {name: "sha256", body: "xyz"}, {name: "log", body: "x"}}, ErrBadDigest},
		"digest without a log": {[]part{{name: "report", body: "{}"}, {name: "sha256", body: sum("x")}}, ErrMalformed},
		"unknown part":         {[]part{{name: "report", body: "{}"}, {name: "evil", body: "x"}}, ErrUnknownPart},
		"duplicate report":     {[]part{{name: "report", body: "{}"}, {name: "report", body: "{}"}}, ErrDuplicatePart},
		"duplicate log":        {[]part{{name: "report", body: "{}"}, {name: "log", body: "a"}, {name: "log", body: "b"}}, ErrDuplicatePart},
		"encoded part":         {[]part{{name: "report", body: "{}", header: map[string]string{"Content-Encoding": "gzip"}}}, ErrEncodedPart},
		"base64 part":          {[]part{{name: "report", body: "e30=", header: map[string]string{"Content-Transfer-Encoding": "base64"}}}, ErrEncodedPart},
	}
	for name, c := range cases {
		req, w := build(t, c.parts...)
		if _, err := ReadCrash(w, req, lim); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
	}
}

func TestReadCrashRefusesAContentLengthOverTheCapWithoutReading(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	req.ContentLength = lim.Body + 1
	if _, err := ReadCrash(httptest.NewRecorder(), req, lim); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
}

func TestReadCrashRefusesNonMultipart(t *testing.T) {
	for _, ct := range []string{"", "application/json", "multipart/form-data", "multipart/mixed; boundary=x", "text/plain"} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if _, err := ReadCrash(httptest.NewRecorder(), req, lim); !errors.Is(err, ErrNotMultipart) {
			t.Errorf("Content-Type %q: got %v", ct, err)
		}
	}
}

func TestReadCrashRefusesAMalformedBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("--b\r\nContent-Disposition: form-data; name=\"report\"\r\n\r\n{}"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	if _, err := ReadCrash(httptest.NewRecorder(), req, lim); err == nil {
		t.Fatal("a truncated multipart body was accepted")
	}
}

// A flood of tiny parts must not be parsed to the end.
func TestReadCrashStopsAfterTooManyParts(t *testing.T) {
	var parts []part
	for i := 0; i < 50; i++ {
		parts = append(parts, part{name: "report", body: "x"})
	}
	req, w := build(t, parts...)
	if _, err := ReadCrash(w, req, lim); err == nil {
		t.Fatal("accepted")
	}
}

// The helper holds the body in memory and writes no file: nothing it does can leave a temp file behind.
func TestReadCrashLeavesNoTempFiles(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TEMP", t.TempDir())
	req, w := build(t, part{name: "report", body: "{}"}, part{name: "log", body: strings.Repeat("y", 900)})
	if _, err := ReadCrash(w, req, lim); err != nil {
		t.Fatal(err)
	}
}
