package otomo

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeUploads is Config's upload session API in miniature, with two faults on demand: a
// chunk whose connection drops before anything is stored, and one that is stored but whose
// answer never arrives (the client then learns the offset from upload_offset_mismatch).
type fakeUploads struct {
	mu        sync.Mutex
	size      int64
	sha       string
	data      []byte
	puts      int
	dropAt    map[int]bool // the n-th PUT drops before storing
	loseReply map[int]bool // the n-th PUT is stored, then the connection drops
	whole     int          // single-request uploads
}

var rangeRE = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+)$`)

func (f *fakeUploads) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	session := func(status int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"upload_id": "0123456789abcdef0123456789abcdef", "size": f.size,
			"received_bytes": len(f.data), "status": "open", "chunk_max_bytes": 1 << 20})
	}
	drop := func() {
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		_ = conn.Close()
	}
	switch {
	case r.Method == "POST" && r.URL.Path == uploadsBase:
		var body struct {
			Size   int64  `json:"size"`
			SHA256 string `json:"sha256"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.size, f.sha = body.Size, body.SHA256
		session(http.StatusCreated)
	case r.Method == "GET":
		session(http.StatusOK)
	case r.Method == "PUT":
		f.puts++
		m := rangeRE.FindStringSubmatch(r.Header.Get("Content-Range"))
		first, _ := strconv.ParseInt(m[1], 10, 64)
		body, _ := io.ReadAll(r.Body)
		if f.dropAt[f.puts] {
			drop()
			return
		}
		if first != int64(len(f.data)) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "upload_offset_mismatch",
				"message": "x", "details": map[string]any{"received_bytes": len(f.data)}}})
			return
		}
		f.data = append(f.data, body...)
		if f.loseReply[f.puts] {
			drop()
			return
		}
		session(http.StatusOK)
	case r.Method == "POST" && r.URL.Path == uploadsBase+"/0123456789abcdef0123456789abcdef/complete":
		sum := sha256.Sum256(f.data)
		if hex.EncodeToString(sum[:]) != f.sha {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":{"code":"hash_mismatch","message":"x"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "complete", "asset": map[string]any{"sha256": f.sha, "size": len(f.data)}})
	case r.Method == "POST" && r.URL.Path == assetsBase:
		f.whole++
		body, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"name": r.URL.Query().Get("name"), "sha256": hex.EncodeToString(sum[:]), "kind": r.URL.Query().Get("kind")})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func uploadExec(t *testing.T, h http.Handler) *Exec {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Exec{Env: Environment{Name: "staging", BaseURL: srv.URL}, Client: NewClient(Environment{Name: "staging", BaseURL: srv.URL}, TokenSource{Token: "t"})}
}

func TestChunkedUploadResumesAfterDroppedConnections(t *testing.T) {
	pause := chunkRetryPause
	chunkRetryPause = time.Millisecond
	t.Cleanup(func() { chunkRetryPause = pause })
	data := make([]byte, 3<<20+777)
	_, _ = rand.Read(data)
	path := filepath.Join(t.TempDir(), "Big Level.bundle")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakeUploads{dropAt: map[int]bool{2: true}, loseReply: map[int]bool{3: true}}
	x := uploadExec(t, f)

	out, err := runAssetUpload(context.Background(), x, Args{"file": path, "chunk_mib": int64(1), "kind": "unity-bundle"})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	res := out.(map[string]any)
	if res["chunked"] != true || res["resumed"].(int) < 2 {
		t.Fatalf("result = %v", res)
	}
	if string(f.data) != string(data) {
		t.Fatalf("the server holds %d bytes that differ from the file's %d", len(f.data), len(data))
	}
	if f.whole != 0 {
		t.Fatal("a large file went up in one request")
	}
}

func TestSmallFileGoesUpInOneRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "3-Intro.pck")
	if err := os.WriteFile(path, []byte("GDPC small"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakeUploads{}
	out, err := runAssetUpload(context.Background(), uploadExec(t, f), Args{"file": path, "kind": "godot-pck"})
	if err != nil {
		t.Fatal(err)
	}
	asset := out.(map[string]any)["asset"].(map[string]any)
	if f.whole != 1 || asset["name"] != "asset_3_intro" || asset["kind"] != "godot-pck" {
		t.Fatalf("whole=%d asset=%v", f.whole, asset)
	}
	if got := fmt.Sprint(assetNameFrom("HD Textures.v2.bundle")); got != "hd_textures_v2" {
		t.Errorf("assetNameFrom = %q", got)
	}
}
