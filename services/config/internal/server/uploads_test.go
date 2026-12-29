package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/api"
	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

const uploadsBase = "/api/admin/config/assets/uploads"

type uploadView struct {
	UploadID      string `json:"upload_id"`
	Size          int64  `json:"size"`
	ReceivedBytes int64  `json:"received_bytes"`
	Status        string `json:"status"`
	ChunkMaxBytes int64  `json:"chunk_max_bytes"`
	Kind          string `json:"kind"`
	Platform      string `json:"platform"`
	Created       *bool  `json:"created"`
	Asset         *struct {
		AssetID string   `json:"asset_id"`
		Name    string   `json:"name"`
		SHA256  string   `json:"sha256"`
		Size    int64    `json:"size"`
		Kind    string   `json:"kind"`
		Tags    []string `json:"tags"`
	} `json:"asset"`
}

type errorView struct {
	Error struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

func uploadHarness(t *testing.T, mut func(*api.Handlers)) (*harness, *store.DB, *blob.Store, string) {
	t.Helper()
	db := openTestDB(t)
	root := t.TempDir()
	blobs, err := blob.NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	h := &api.Handlers{
		Store: db, Blobs: blobs, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		UploadChunkMaxBytes: 1 << 20, MaxAssetBytes: 8 << 20,
	}
	if mut != nil {
		mut(h)
	}
	return newHarness(t, nil, h), db, blobs, root
}

func randomBytes(t *testing.T, n int) ([]byte, string) {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:])
}

func decode[T any](t *testing.T, r response) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(r.body), &v); err != nil {
		t.Fatalf("decode %q: %v", r.body, err)
	}
	return v
}

func (h *harness) chunk(t *testing.T, token, id string, data []byte, first, size int64) response {
	t.Helper()
	last := first + int64(len(data)) - 1
	return h.doJSONHeaders(t, http.MethodPut, uploadsBase+"/"+id, token, string(data),
		map[string]string{"Content-Range": fmt.Sprintf("bytes %d-%d/%d", first, last, size)})
}

func (h *harness) startUpload(t *testing.T, token, name, sha string, size int64, extra string) uploadView {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"size":%d,"sha256":%q%s}`, name, size, sha, extra)
	resp := h.doJSON(t, http.MethodPost, uploadsBase, token, body)
	if resp.status != http.StatusCreated {
		t.Fatalf("create upload = %d, want 201 (%s)", resp.status, resp.body)
	}
	return decode[uploadView](t, resp)
}

// TestChunkedUploadResumesAndCompletes is the whole flow: a session, chunks, an interruption
// (a chunk from the wrong offset is refused with the offset to resume from), the status a
// resuming client reads, completion into an asset and a blob, and a repeated complete.
func TestChunkedUploadResumesAndCompletes(t *testing.T) {
	h, _, blobs, root := uploadHarness(t, nil)
	token := h.token(t, []string{"live_ops"}, nil)
	data, sha := randomBytes(t, 2<<20+12345)
	size := int64(len(data))
	name := fmt.Sprintf("chunked_%d", time.Now().UnixNano())

	u := h.startUpload(t, token, name, sha, size, `,"kind":"unity-bundle","platform":"android","tags":["hd","dlc"]`)
	if u.Status != "open" || u.ReceivedBytes != 0 || u.ChunkMaxBytes != 1<<20 || u.Kind != "unity-bundle" || u.Platform != "android" {
		t.Fatalf("new session = %+v", u)
	}

	const step = 1 << 20
	if r := h.chunk(t, token, u.UploadID, data[:step], 0, size); r.status != http.StatusOK {
		t.Fatalf("chunk 1 = %d (%s)", r.status, r.body)
	}
	// An interrupted client that thinks it sent less: refused, told where to resume.
	r := h.chunk(t, token, u.UploadID, data[10:10+step], 10, size)
	e := decode[errorView](t, r)
	if r.status != http.StatusConflict || e.Error.Code != "upload_offset_mismatch" || e.Error.Details["received_bytes"] != float64(step) {
		t.Fatalf("wrong offset = %d %s", r.status, r.body)
	}
	// A chunk larger than the limit is refused before it is read.
	if r := h.chunk(t, token, u.UploadID, data[step:step+step+1], step, size); r.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized chunk = %d (%s)", r.status, r.body)
	}
	// Completing early says how far it got.
	r = h.doJSON(t, http.MethodPost, uploadsBase+"/"+u.UploadID+"/complete", token, "")
	if e := decode[errorView](t, r); r.status != http.StatusConflict || e.Error.Code != "upload_incomplete" {
		t.Fatalf("early complete = %d %s", r.status, r.body)
	}

	// The resuming client reads the offset and carries on.
	st := decode[uploadView](t, h.doJSON(t, http.MethodGet, uploadsBase+"/"+u.UploadID, token, ""))
	if st.ReceivedBytes != step {
		t.Fatalf("received = %d, want %d", st.ReceivedBytes, step)
	}
	for off := st.ReceivedBytes; off < size; off += step {
		end := min(off+step, size)
		if r := h.chunk(t, token, u.UploadID, data[off:end], off, size); r.status != http.StatusOK {
			t.Fatalf("chunk at %d = %d (%s)", off, r.status, r.body)
		}
	}

	r = h.doJSON(t, http.MethodPost, uploadsBase+"/"+u.UploadID+"/complete", token, "")
	if r.status != http.StatusCreated {
		t.Fatalf("complete = %d, want 201 (%s)", r.status, r.body)
	}
	done := decode[uploadView](t, r)
	if done.Created == nil || !*done.Created || done.Status != "complete" || done.Asset == nil || done.Asset.SHA256 != sha || done.Asset.Size != size ||
		done.Asset.Name != name || done.Asset.Kind != "unity-bundle" || len(done.Asset.Tags) != 2 {
		t.Fatalf("completed session = %s", r.body)
	}
	rc, n, err := blobs.Open(sha)
	if err != nil || n != size {
		t.Fatalf("blob: %v, %d bytes", err, n)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != string(data) {
		t.Fatal("the stored blob differs from the uploaded bytes")
	}
	if left, _ := os.ReadDir(filepath.Join(root, "uploads")); len(left) != 0 {
		t.Fatalf("uploads/ still holds %d files", len(left))
	}

	// Completing again answers the same asset; a chunk now is refused.
	again := h.doJSON(t, http.MethodPost, uploadsBase+"/"+u.UploadID+"/complete", token, "")
	if again.status != http.StatusOK || decode[uploadView](t, again).Asset.AssetID != done.Asset.AssetID {
		t.Fatalf("second complete = %d %s", again.status, again.body)
	}
	if c := decode[uploadView](t, again).Created; c != nil && *c {
		t.Fatalf("second complete = %d %s", again.status, again.body)
	}
	if r := h.chunk(t, token, u.UploadID, data[:1], 0, size); r.status != http.StatusConflict {
		t.Fatalf("chunk after complete = %d", r.status)
	}

	// The same bytes again through a new session: the existing asset, 200.
	u2 := h.startUpload(t, token, name+"_again", sha, size, "")
	for off := int64(0); off < size; off += step {
		end := min(off+step, size)
		h.chunk(t, token, u2.UploadID, data[off:end], off, size)
	}
	r = h.doJSON(t, http.MethodPost, uploadsBase+"/"+u2.UploadID+"/complete", token, "")
	if dup := decode[uploadView](t, r); r.status != http.StatusOK || dup.Asset.AssetID != done.Asset.AssetID || dup.Created == nil || *dup.Created {
		t.Fatalf("duplicate content = %d %s", r.status, r.body)
	}
}

// TestChunkedUploadHashMismatchFailsTheSession: bytes that do not hash to the declared
// sha256 never become a blob, and the session takes nothing more.
func TestChunkedUploadHashMismatchFailsTheSession(t *testing.T) {
	h, _, blobs, _ := uploadHarness(t, nil)
	token := h.token(t, []string{"live_ops"}, nil)
	data, _ := randomBytes(t, 5000)
	_, other := randomBytes(t, 5000)
	u := h.startUpload(t, token, "mismatch_pack", other, int64(len(data)), "")
	if r := h.chunk(t, token, u.UploadID, data, 0, int64(len(data))); r.status != http.StatusOK {
		t.Fatalf("chunk = %d %s", r.status, r.body)
	}
	r := h.doJSON(t, http.MethodPost, uploadsBase+"/"+u.UploadID+"/complete", token, "")
	if e := decode[errorView](t, r); r.status != http.StatusUnprocessableEntity || e.Error.Code != "hash_mismatch" {
		t.Fatalf("complete = %d %s", r.status, r.body)
	}
	if ok, _ := blobs.Exists(other); ok {
		t.Fatal("a mismatching upload was stored")
	}
	r = h.doJSON(t, http.MethodPost, uploadsBase+"/"+u.UploadID+"/complete", token, "")
	if e := decode[errorView](t, r); r.status != http.StatusConflict || e.Error.Code != "upload_closed" {
		t.Fatalf("complete after failure = %d %s", r.status, r.body)
	}
}

// TestChunkedUploadRefusals: the size cap, validation, roles, a malformed range, and an
// abort that makes the session disappear.
func TestChunkedUploadRefusals(t *testing.T) {
	h, _, _, _ := uploadHarness(t, nil)
	live := h.token(t, []string{"live_ops"}, nil)
	viewer := h.token(t, []string{"viewer"}, nil)
	_, sha := randomBytes(t, 10)

	cases := []struct {
		body, code string
		status     int
	}{
		{fmt.Sprintf(`{"name":"big","size":%d,"sha256":%q}`, 9<<20, sha), "asset_too_large", 413},
		{fmt.Sprintf(`{"name":"Bad Name","size":10,"sha256":%q}`, sha), "validation_failed", 400},
		{`{"name":"x","size":10,"sha256":"ABC"}`, "validation_failed", 400},
		{fmt.Sprintf(`{"name":"x","size":0,"sha256":%q}`, sha), "validation_failed", 400},
		{fmt.Sprintf(`{"name":"x","size":10,"sha256":%q,"platform":"dreamcast"}`, sha), "validation_failed", 400},
		{fmt.Sprintf(`{"name":"x","size":10,"sha256":%q,"surprise":1}`, sha), "invalid_json", 400},
	}
	for _, c := range cases {
		r := h.doJSON(t, http.MethodPost, uploadsBase, live, c.body)
		if e := decode[errorView](t, r); r.status != c.status || e.Error.Code != c.code {
			t.Errorf("%s = %d %s, want %d %s", c.body, r.status, r.body, c.status, c.code)
		}
	}
	if r := h.doJSON(t, http.MethodPost, uploadsBase, viewer, fmt.Sprintf(`{"name":"x","size":10,"sha256":%q}`, sha)); r.status != http.StatusForbidden {
		t.Errorf("viewer create = %d, want 403", r.status)
	}

	u := h.startUpload(t, live, "refusals", sha, 10, "")
	for _, cr := range []string{"", "bytes 0-9", "bytes 0-9/11", "bytes 5-2/10", "bytes 0-10/10", "items 0-9/10"} {
		r := h.doJSONHeaders(t, http.MethodPut, uploadsBase+"/"+u.UploadID, live, "0123456789", map[string]string{"Content-Range": cr})
		if r.status != http.StatusBadRequest {
			t.Errorf("Content-Range %q = %d, want 400", cr, r.status)
		}
	}
	// A body longer or shorter than its range.
	if r := h.doJSONHeaders(t, http.MethodPut, uploadsBase+"/"+u.UploadID, live, "01234", map[string]string{"Content-Range": "bytes 0-9/10"}); r.status != http.StatusBadRequest {
		t.Errorf("short body = %d, want 400", r.status)
	}
	if r := h.doJSONHeaders(t, http.MethodPut, uploadsBase+"/"+u.UploadID, viewer, "0123456789", map[string]string{"Content-Range": "bytes 0-9/10"}); r.status != http.StatusForbidden {
		t.Errorf("viewer chunk = %d, want 403", r.status)
	}

	if r := h.doJSON(t, http.MethodDelete, uploadsBase+"/"+u.UploadID, live, ""); r.status != http.StatusNoContent {
		t.Fatalf("abort = %d", r.status)
	}
	if r := h.doJSON(t, http.MethodGet, uploadsBase+"/"+u.UploadID, live, ""); r.status != http.StatusNotFound {
		t.Fatalf("after abort = %d, want 404", r.status)
	}
	if r := h.doJSON(t, http.MethodGet, uploadsBase+"/not-an-id", live, ""); r.status != http.StatusNotFound {
		t.Fatalf("bad id = %d, want 404", r.status)
	}
}

// TestUploadSweepIsLeaderSafeAndRemovesExpired: an expired session and its file go; a
// replica that cannot get the advisory lock does nothing; a stray file with no session goes.
func TestUploadSweepIsLeaderSafeAndRemovesExpired(t *testing.T) {
	h, db, blobs, root := uploadHarness(t, func(h *api.Handlers) { h.UploadTTL = time.Second })
	token := h.token(t, []string{"live_ops"}, nil)
	data, sha := randomBytes(t, 100)
	u := h.startUpload(t, token, "sweep_me", sha, 200, "")
	if r := h.chunk(t, token, u.UploadID, data, 0, 200); r.status != http.StatusOK {
		t.Fatalf("chunk = %d %s", r.status, r.body)
	}
	stray := filepath.Join(root, "uploads", "0123456789abcdef0123456789abcdef.part")
	if err := os.WriteFile(stray, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(stray, old, old)
	time.Sleep(1100 * time.Millisecond)
	ctx := context.Background()

	// Another replica holds the lock: nothing happens here.
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, store.UploadSweepLockKey); err != nil {
		t.Fatal(err)
	}
	if s, f, err := api.SweepUploadsOnce(ctx, db, blobs, time.Second, time.Now()); err != nil || s != 0 || f != 0 {
		t.Fatalf("sweep while locked = %d, %d, %v", s, f, err)
	}
	_ = tx.Rollback(ctx)
	if _, err := db.GetUpload(ctx, u.UploadID); err != nil {
		t.Fatalf("the session went while another replica held the lock: %v", err)
	}

	s, f, err := api.SweepUploadsOnce(ctx, db, blobs, time.Second, time.Now())
	if err != nil || s < 1 || f < 1 {
		t.Fatalf("sweep = %d sessions, %d files, %v", s, f, err)
	}
	if _, err := db.GetUpload(ctx, u.UploadID); err != store.ErrUploadNotFound {
		t.Fatalf("expired session still there: %v", err)
	}
	part, _ := blobs.PartPath(u.UploadID)
	for _, p := range []string{part, stray} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists", filepath.Base(p))
		}
	}
	var n int
	_ = db.Pool.QueryRow(ctx, `SELECT count(*) FROM asset_upload WHERE upload_id = $1`, u.UploadID).Scan(&n)
	if n != 0 {
		t.Fatal("row left")
	}
}
