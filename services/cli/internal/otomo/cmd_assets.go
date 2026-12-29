package otomo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Asset uploads (design/02-config.md §4a, §4c). A file up to the chunk size goes up in one
// request (POST /assets); anything larger through an upload session, in chunks, resuming
// from the server's received_bytes after a dropped connection.

const (
	assetsBase       = configBase + "/assets"
	uploadsBase      = assetsBase + "/uploads"
	defaultChunkMiB  = 64
	chunkRetries     = 5
	singleRequestMax = 512 << 20 // CONFIG_MAX_PACK_BYTES's default
)

// chunkRetryPause is the first wait before asking the server where to resume; it grows with
// each retry. A variable so the tests need not wait.
var chunkRetryPause = 2 * time.Second

var assetNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// uploadSession is the part of Config's session answer the CLI reads.
type uploadSession struct {
	UploadID      string         `json:"upload_id"`
	Size          int64          `json:"size"`
	ReceivedBytes int64          `json:"received_bytes"`
	Status        string         `json:"status"`
	ChunkMaxBytes int64          `json:"chunk_max_bytes"`
	Asset         map[string]any `json:"asset"`
}

func assetCommands() []*Command {
	return []*Command{
		{
			Name: "config.assets.list", Summary: "List uploaded assets",
			Help:     "Shows every asset Config holds: name, SHA-256, size, kind, platform and tags.",
			Examples: []string{"otomo config assets list --env staging --json"},
			MinRole:  "viewer", Idempotent: true,
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				return x.GetRaw(ctx, assetsBase, nil)
			},
		},
		{
			Name: "config.assets.upload", Summary: "Upload an asset file, in resumable chunks when it is large",
			Help: "Uploads a file as a release asset. A file up to the chunk size (64 MiB) is sent in one request; a larger one " +
				"(up to the server's CONFIG_MAX_ASSET_BYTES, 4 GiB by default) through an upload session: it is sent in chunks, " +
				"and after a dropped connection the CLI asks the server how much arrived and carries on from there. If the CLI " +
				"itself stops, run the same command with --upload-id (printed when the session starts) to continue that session. " +
				"The server checks the SHA-256 of the whole file before it becomes an asset. The same bytes uploaded again return " +
				"the existing asset. Not available to agents over MCP, since it reads a local file.",
			Examples: []string{
				"otomo config assets upload build/level3.pck --env staging",
				"otomo config assets upload hd_textures.bundle --name hd_textures --kind unity-bundle --platform android --tags hd,dlc",
				"otomo config assets upload hd_textures.bundle --upload-id 3f2a9c... --env staging",
			},
			MinRole: "live_ops", Write: true, Idempotent: true, NoMCP: true,
			Params: []Param{
				{Name: "file", Type: "string", Required: true, Positional: 1, Desc: "The file to upload"},
				{Name: "name", Type: "string", Desc: "Asset name: a lowercase letter, then letters, digits or _ (default: from the file name)"},
				{Name: "kind", Type: "string", Desc: "Asset kind, e.g. godot-pck (the default), unity-bundle, video"},
				{Name: "platform", Type: "string", Enum: []string{"any", "windows", "linux", "macos", "android", "ios", "web"}, Desc: "The platform it is for (default any)"},
				{Name: "tags", Type: "array", Items: "string", Desc: "Tags, repeatable or comma separated"},
				{Name: "chunk_mib", Type: "integer", Desc: "Chunk size in MiB (default 64, at most what the server allows)"},
				{Name: "chunked", Type: "boolean", Desc: "Use an upload session even for a small file"},
				{Name: "upload_id", Type: "string", Desc: "Continue this upload session (from an earlier, interrupted run)"},
			},
			Run: runAssetUpload,
		},
	}
}

// assetNameFrom derives a valid asset name from a file name: lowercased, extension dropped,
// anything else folded to _, starting with a letter.
func assetNameFrom(path string) string {
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	name := b.String()
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		name = "asset_" + name
	}
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func runAssetUpload(ctx context.Context, x *Exec, in Args) (any, error) {
	path := in.String("file")
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil, Fail("usage", "cannot read %s", path)
	}
	name := in.String("name")
	if name == "" {
		name = assetNameFrom(path)
	}
	if !assetNameRE.MatchString(name) {
		return nil, Fail("usage", "asset name %q must match %s", name, assetNameRE)
	}
	tags := stringList(in["tags"])
	chunk := in.Int("chunk_mib", defaultChunkMiB) << 20
	if chunk <= 0 {
		return nil, Fail("usage", "--chunk-mib must be positive")
	}

	x.progress(0, float64(info.Size()), "hashing "+filepath.Base(path))
	sha, size, err := hashFile(path)
	if err != nil {
		return nil, Fail("usage", "cannot read %s: %v", path, err)
	}
	if size == 0 {
		return nil, Fail("usage", "%s is empty", path)
	}

	if !in.Bool("chunked", false) && in.String("upload_id") == "" && size <= chunk && size <= singleRequestMax {
		return uploadWhole(ctx, x, path, name, in, tags)
	}
	return uploadChunked(ctx, x, path, name, sha, size, chunk, in, tags)
}

// uploadWhole is the single-request upload: the file is the body, the metadata the query.
func uploadWhole(ctx context.Context, x *Exec, path, name string, in Args, tags []string) (any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, Fail("usage", "cannot read %s: %v", path, err)
	}
	q := url.Values{"name": {name}}
	if k := in.String("kind"); k != "" {
		q.Set("kind", k)
	}
	if p := in.String("platform"); p != "" {
		q.Set("platform", p)
	}
	if len(tags) > 0 {
		q.Set("tags", strings.Join(tags, ","))
	}
	var out map[string]any
	sent, err := x.Send(ctx, Request{Method: "POST", Path: assetsBase, Query: q, RawBody: raw}, &out)
	if err != nil || !sent {
		return nil, err
	}
	return map[string]any{"asset": out, "chunked": false}, nil
}

// uploadChunked runs (or continues) an upload session and completes it.
func uploadChunked(ctx context.Context, x *Exec, path, name, sha string, size, chunk int64, in Args, tags []string) (any, error) {
	var s uploadSession
	if id := in.String("upload_id"); id != "" {
		if err := x.Get(ctx, uploadsBase+"/"+url.PathEscape(id), nil, &s); err != nil {
			return nil, err
		}
		if s.Size != size {
			return nil, Fail("usage", "upload %s is for a %d-byte file, %s has %d bytes", id, s.Size, path, size)
		}
	} else {
		body := map[string]any{"name": name, "size": size, "sha256": sha}
		if k := in.String("kind"); k != "" {
			body["kind"] = k
		}
		if p := in.String("platform"); p != "" {
			body["platform"] = p
		}
		if len(tags) > 0 {
			body["tags"] = tags
		}
		sent, err := x.Send(ctx, Request{Method: "POST", Path: uploadsBase, Body: body}, &s)
		if err != nil || !sent {
			return nil, err
		}
	}
	if s.ChunkMaxBytes > 0 && chunk > s.ChunkMaxBytes {
		chunk = s.ChunkMaxBytes
	}
	x.progress(float64(s.ReceivedBytes), float64(size), "upload "+s.UploadID+" started; continue it with --upload-id "+s.UploadID)

	f, err := os.Open(path)
	if err != nil {
		return nil, Fail("usage", "cannot read %s: %v", path, err)
	}
	defer f.Close()

	resumes := 0
	received := s.ReceivedBytes
	for s.Status == "open" && received < size {
		n := min(chunk, size-received)
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, received); err != nil {
			return nil, Fail("usage", "cannot read %s: %v", path, err)
		}
		var next uploadSession
		_, err := x.Send(ctx, Request{
			Method: "PUT", Path: uploadsBase + "/" + s.UploadID, RawBody: buf,
			Headers: map[string]string{"Content-Range": fmt.Sprintf("bytes %d-%d/%d", received, received+n-1, size)},
		}, &next)
		if err == nil {
			received = next.ReceivedBytes
			x.progress(float64(received), float64(size), fmt.Sprintf("uploaded %d of %d bytes", received, size))
			continue
		}
		e := AsError(err)
		if e.Upstream != nil && e.Upstream.Code == "upload_offset_mismatch" {
			if v, ok := e.Upstream.Details["received_bytes"].(float64); ok {
				received = int64(v)
				resumes++
				continue
			}
		}
		if e.Code != "upstream_unavailable" && (e.Upstream == nil || e.Upstream.Status < 500) {
			return nil, withResumeHint(e, s.UploadID)
		}
		// The connection dropped or the server stumbled: ask how much arrived and go on.
		if resumes >= chunkRetries {
			return nil, withResumeHint(e, s.UploadID)
		}
		resumes++
		select {
		case <-ctx.Done():
			return nil, withResumeHint(Fail("upstream_unavailable", "cancelled"), s.UploadID)
		case <-time.After(chunkRetryPause * time.Duration(resumes)):
		}
		var cur uploadSession
		if gerr := x.Get(ctx, uploadsBase+"/"+s.UploadID, nil, &cur); gerr != nil {
			continue // still unreachable: the next attempt asks again
		}
		received = cur.ReceivedBytes
		x.progress(float64(received), float64(size), fmt.Sprintf("resuming at byte %d", received))
	}

	var done uploadSession
	if _, err := x.Send(ctx, Request{Method: "POST", Path: uploadsBase + "/" + s.UploadID + "/complete"}, &done); err != nil {
		return nil, withResumeHint(AsError(err), s.UploadID)
	}
	return map[string]any{"asset": done.Asset, "chunked": true, "upload_id": s.UploadID, "resumed": resumes}, nil
}

func withResumeHint(e *Error, id string) *Error {
	if e.Upstream != nil && (e.Upstream.Code == "hash_mismatch" || e.Upstream.Code == "upload_closed") {
		return e
	}
	return e.WithHint("Run the same command with --upload-id " + id + " to continue this upload where it stopped.")
}
