package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/testdb"
	"github.com/otomo-live/otomo/services/auth/internal/token"
)

// captureOutput runs f with os.Stdout and os.Stderr redirected, and returns what it
// wrote to both. serve logs JSON to stdout and prints configuration errors to stderr.
func captureOutput(t *testing.T, f func() int) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	done := make(chan string)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	code := f()
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = w.Close()
	return code, <-done
}

// serveEnv is enough configuration for serve to get past config.Load. The database
// URL points at a port nothing listens on: every case here must fail before it is
// dialled.
func serveEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@127.0.0.1:1/auth?connect_timeout=1")
	t.Setenv("AUTH_SIGNING_KEY_PATH", filepath.Join(t.TempDir(), "auth_signing_key.pem"))
	t.Setenv("AUTH_LOG_LEVEL", "info")
}

func TestServeExitsWhenThePepperFileIsUnset(t *testing.T) {
	serveEnv(t)
	t.Setenv("AUTH_DEVICE_PEPPER_FILE", "")
	code, out := captureOutput(t, func() int { return run([]string{"serve"}) })
	if code != 1 {
		t.Fatalf("serve exited %d, want 1; output:\n%s", code, out)
	}
	if !strings.Contains(out, "AUTH_DEVICE_PEPPER_FILE") {
		t.Errorf("the error does not name AUTH_DEVICE_PEPPER_FILE:\n%s", out)
	}
}

func TestServeExitsWhenThePepperIsShorterThan32Bytes(t *testing.T) {
	serveEnv(t)
	short := filepath.Join(t.TempDir(), "device_pepper")
	if err := os.WriteFile(short, bytes.Repeat([]byte{9}, 16), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AUTH_DEVICE_PEPPER_FILE", short)
	code, out := captureOutput(t, func() int { return run([]string{"serve"}) })
	if code != 1 {
		t.Fatalf("serve exited %d, want 1; output:\n%s", code, out)
	}
	if !strings.Contains(out, "AUTH_DEVICE_PEPPER_FILE") || !strings.Contains(out, "16 bytes") {
		t.Errorf("the error does not explain the short pepper:\n%s", out)
	}
	if strings.Contains(out, "postgres") {
		t.Errorf("serve reached the database before checking the pepper:\n%s", out)
	}
}

func TestServeExitsWhenThePepperFileIsMissing(t *testing.T) {
	serveEnv(t)
	t.Setenv("AUTH_DEVICE_PEPPER_FILE", filepath.Join(t.TempDir(), "absent"))
	code, out := captureOutput(t, func() int { return run([]string{"serve"}) })
	if code != 1 || !strings.Contains(out, "AUTH_DEVICE_PEPPER_FILE") {
		t.Fatalf("serve exited %d, want 1 naming the variable; output:\n%s", code, out)
	}
}

func TestGenkeyPepperWritesOnceAndRefusesToOverwrite(t *testing.T) {
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@127.0.0.1:1/auth")
	path := filepath.Join(t.TempDir(), "device_pepper")
	t.Setenv("AUTH_DEVICE_PEPPER_FILE", path)

	code, out := captureOutput(t, func() int { return run([]string{"genkey", "-pepper"}) })
	if code != 0 {
		t.Fatalf("genkey -pepper exited %d:\n%s", code, out)
	}
	first, err := os.ReadFile(path)
	if err != nil || len(first) != 32 {
		t.Fatalf("pepper file = %d bytes, %v; want 32", len(first), err)
	}
	if strings.Contains(out, string(first)) {
		t.Error("genkey printed the pepper")
	}

	code, out = captureOutput(t, func() int { return run([]string{"genkey", "-pepper"}) })
	if code != 1 || !strings.Contains(out, "refusing to overwrite") {
		t.Fatalf("second genkey -pepper exited %d, want 1 with a refusal:\n%s", code, out)
	}
	if again, _ := os.ReadFile(path); !bytes.Equal(first, again) {
		t.Error("the second run changed the pepper")
	}
}

func TestGenkeyPepperNeedsThePepperPath(t *testing.T) {
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@127.0.0.1:1/auth")
	t.Setenv("AUTH_DEVICE_PEPPER_FILE", "")
	if code, out := captureOutput(t, func() int { return run([]string{"genkey", "-pepper"}) }); code != 2 {
		t.Fatalf("genkey -pepper without a path exited %d, want 2:\n%s", code, out)
	}
}

// TestGenkeyWritesThePepperOnceBesideTheSigningKey is 01-auth §13 item 4 against a
// real database: the first run writes the key and the pepper, the second refuses and
// leaves both files as they were.
func TestGenkeyWritesThePepperOnceBesideTheSigningKey(t *testing.T) {
	url := testdb.URL(t)
	testdb.Migrate(t, url)
	dir := t.TempDir()
	key, pep := filepath.Join(dir, "k.pem"), filepath.Join(dir, "device_pepper")
	t.Setenv("AUTH_DATABASE_URL", url)
	t.Setenv("AUTH_DEVICE_PEPPER_FILE", pep)
	kid := "genkey-test-" + uuid.New().String()

	code, out := captureOutput(t, func() int { return run([]string{"genkey", "-kid", kid, "-out", key}) })
	if code != 0 {
		t.Fatalf("genkey exited %d:\n%s", code, out)
	}
	keyBytes, kerr := os.ReadFile(key)
	pepBytes, perr := os.ReadFile(pep)
	if kerr != nil || perr != nil || len(pepBytes) != 32 {
		t.Fatalf("after genkey: key %v, pepper %d bytes %v", kerr, len(pepBytes), perr)
	}

	code, out = captureOutput(t, func() int { return run([]string{"genkey", "-kid", kid + "-2", "-out", key}) })
	if code != 1 {
		t.Fatalf("second genkey exited %d, want 1:\n%s", code, out)
	}
	k2, _ := os.ReadFile(key)
	p2, _ := os.ReadFile(pep)
	if !bytes.Equal(keyBytes, k2) || !bytes.Equal(pepBytes, p2) {
		t.Error("the second genkey changed the key or the pepper")
	}
}

// keyDB is a migrated database of its own, because these tests count the active keys
// and another package's tests add keys to the shared one.
func keyDB(t *testing.T) *store.DB {
	t.Helper()
	url := testdb.Scratch(t)
	testdb.Migrate(t, url)
	t.Setenv("AUTH_DATABASE_URL", url)
	ctx := context.Background()
	db, err := store.NewPool(ctx, config.Config{DatabaseURL: url, DBMaxConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

// signFor signs a token for one player with the key file at path, under kid.
func signFor(t *testing.T, path, kid string) string {
	t.Helper()
	priv, err := token.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s := &token.Signer{Kid: kid, PrivateKey: priv, Issuer: "iss", Audience: "aud", TTL: time.Minute}
	signed, err := s.Issue(uuid.New().String(), uuid.New().String(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// TestKeyRotateThenRetire is F-10 end to end against a real database: both keys verify
// while both are active, and the retired key's tokens fail after the next reload, which
// is what SIGHUP does through publishJWKS.
func TestKeyRotateThenRetire(t *testing.T) {
	db := keyDB(t)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.pem"), filepath.Join(dir, "second.pem")
	exported := filepath.Join(dir, "player_jwks.json")
	t.Setenv("AUTH_SIGNING_KEY_PATH", "")

	if code, out := captureOutput(t, func() int { return run([]string{"genkey", "-kid", "old", "-out", first}) }); code != 0 {
		t.Fatalf("genkey exited %d:\n%s", code, out)
	}
	if code, out := captureOutput(t, func() int { return run([]string{"key", "rotate", "-kid", "new", "-out", second}) }); code != 0 {
		t.Fatalf("key rotate exited %d:\n%s", code, out)
	}

	cache := &token.JWKSCache{}
	verifier := &token.Verifier{Keys: cache, Issuer: "iss", Audience: "aud", Leeway: time.Second}
	reload := func() int {
		t.Helper()
		n, err := publishJWKS(context.Background(), db, cache, exported)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	if n := reload(); n != 2 {
		t.Fatalf("active keys after rotate = %d, want 2", n)
	}
	oldToken, newToken := signFor(t, first, "old"), signFor(t, second, "new")
	for name, signed := range map[string]string{"old": oldToken, "new": newToken} {
		if _, reason := verifier.Verify(signed); reason != "" {
			t.Errorf("%s key's token refused while both are active: %s", name, reason)
		}
	}

	if code, out := captureOutput(t, func() int { return run([]string{"key", "retire", "-kid", "old"}) }); code != 0 {
		t.Fatalf("key retire exited %d:\n%s", code, out)
	}
	if _, reason := verifier.Verify(oldToken); reason != "" {
		t.Errorf("the old token was refused before the reload: %s", reason)
	}
	if n := reload(); n != 1 {
		t.Fatalf("active keys after retire = %d, want 1", n)
	}
	if _, reason := verifier.Verify(oldToken); reason != token.ReasonInvalidSignature {
		t.Errorf("the retired key's token after the reload = %q, want %q", reason, token.ReasonInvalidSignature)
	}
	if _, reason := verifier.Verify(newToken); reason != "" {
		t.Errorf("the new key's token after the reload: %s", reason)
	}
	raw, err := os.ReadFile(exported)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, cache.Bytes()) || bytes.Contains(raw, []byte(`"old"`)) {
		t.Errorf("the exported JWKS still lists the retired key, or differs from the endpoint: %s", raw)
	}
}

func TestKeyRetireRefusesTheOnlyActiveKey(t *testing.T) {
	keyDB(t)
	dir := t.TempDir()
	t.Setenv("AUTH_SIGNING_KEY_PATH", "")
	if code, out := captureOutput(t, func() int { return run([]string{"genkey", "-kid", "only", "-out", filepath.Join(dir, "k.pem")}) }); code != 0 {
		t.Fatalf("genkey exited %d:\n%s", code, out)
	}

	code, out := captureOutput(t, func() int { return run([]string{"key", "retire", "-kid", "only"}) })
	if code != 1 || !strings.Contains(out, "only active key") {
		t.Fatalf("key retire exited %d, want 1 naming the rule:\n%s", code, out)
	}
}

func TestKeyRetireRefusesTheKeyThisConfigurationSignsWith(t *testing.T) {
	db := keyDB(t)
	dir := t.TempDir()
	current := filepath.Join(dir, "current.pem")
	t.Setenv("AUTH_SIGNING_KEY_PATH", current)
	if code, out := captureOutput(t, func() int { return run([]string{"genkey", "-kid", "current"}) }); code != 0 {
		t.Fatalf("genkey exited %d:\n%s", code, out)
	}
	if code, out := captureOutput(t, func() int {
		return run([]string{"key", "rotate", "-kid", "next", "-out", filepath.Join(dir, "next.pem")})
	}); code != 0 {
		t.Fatalf("key rotate exited %d:\n%s", code, out)
	}

	code, out := captureOutput(t, func() int { return run([]string{"key", "retire", "-kid", "current"}) })
	if code != 1 || !strings.Contains(out, "move the service to the new key first") {
		t.Fatalf("key retire exited %d, want 1:\n%s", code, out)
	}
	keys, err := db.ListActiveSigningKeys(context.Background())
	if err != nil || len(keys) != 2 {
		t.Fatalf("active keys = %d (%v), want both left active", len(keys), err)
	}
}

func TestKeyRotateRefusesToOverwriteAFile(t *testing.T) {
	keyDB(t)
	out := filepath.Join(t.TempDir(), "existing.pem")
	if err := os.WriteFile(out, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output := captureOutput(t, func() int { return run([]string{"key", "rotate", "-kid", "next", "-out", out}) })
	if code != 1 || !strings.Contains(output, "refusing to overwrite") {
		t.Fatalf("key rotate exited %d, want 1:\n%s", code, output)
	}
	if got, _ := os.ReadFile(out); string(got) != "keep me" {
		t.Errorf("the file was changed: %q", got)
	}
}

func TestKeyRotateDefaultsBesideTheSigningKey(t *testing.T) {
	keyDB(t)
	current := filepath.Join(t.TempDir(), "auth_signing_key.pem")
	t.Setenv("AUTH_SIGNING_KEY_PATH", current)
	code, out := captureOutput(t, func() int { return run([]string{"key", "rotate"}) })
	if code != 0 {
		t.Fatalf("key rotate exited %d:\n%s", code, out)
	}
	if _, err := token.Load(current + ".new"); err != nil {
		t.Errorf("no key at the default path: %v", err)
	}
	if _, err := os.Stat(current); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the signing key path itself was written: %v", err)
	}
}

func TestKeyCommandNeedsAKnownSubcommandAndAKid(t *testing.T) {
	for _, args := range [][]string{{"key"}, {"key", "promote"}, {"key", "retire"}} {
		if code, _ := captureOutput(t, func() int { return run(args) }); code != 2 {
			t.Errorf("%v exited %d, want 2", args, code)
		}
	}
}

// fakeKeys is a signing_key table in memory.
type fakeKeys struct {
	keys []store.SigningKey
	err  error
}

func (f *fakeKeys) ListActiveSigningKeys(context.Context) ([]store.SigningKey, error) {
	return f.keys, f.err
}

func signingKey(t *testing.T, kid string) store.SigningKey {
	t.Helper()
	pub, _, err := token.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return store.SigningKey{Kid: kid, PublicKey: pub}
}

// TestExportFileIsByteIdenticalToTheEndpoint is 01-auth R33: the file the verifiers
// read and /.well-known/jwks.json are the same bytes, keys sorted by kid.
func TestExportFileIsByteIdenticalToTheEndpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	keys := &fakeKeys{keys: []store.SigningKey{signingKey(t, "k-2"), signingKey(t, "k-1")}}
	cache := &token.JWKSCache{}
	n, err := publishJWKS(context.Background(), keys, cache, path)
	if err != nil || n != 2 {
		t.Fatalf("publishJWKS = %d, %v", n, err)
	}
	file, _ := os.ReadFile(path)
	w := httptest.NewRecorder()
	api.JWKS(cache).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json", nil))
	if !bytes.Equal(file, w.Body.Bytes()) {
		t.Errorf("export file and endpoint differ:\nfile     %s\nendpoint %s", file, w.Body.Bytes())
	}
	if i1, i2 := bytes.Index(file, []byte(`"k-1"`)), bytes.Index(file, []byte(`"k-2"`)); i1 < 0 || i1 > i2 {
		t.Errorf("keys are not sorted by kid: %s", file)
	}
}

// TestRebuildPicksUpAKeyAddedBySQL is 01-auth R4: a reload rebuilds from the table, so
// a key inserted without genkey reaches the file.
func TestRebuildPicksUpAKeyAddedBySQL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	keys := &fakeKeys{keys: []store.SigningKey{signingKey(t, "k-1")}}
	cache := &token.JWKSCache{}
	if _, err := publishJWKS(context.Background(), keys, cache, path); err != nil {
		t.Fatal(err)
	}
	keys.keys = append(keys.keys, signingKey(t, "k-added-by-sql"))

	sig := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		// An hour: only the signal can trigger this reload.
		reloadLoop(ctx, sig, time.Hour, func(signalled bool) {
			if !signalled {
				t.Error("reload without a signal")
			}
			if _, _, err := rebuildJWKS(ctx, keys, cache, path, signalled); err != nil {
				t.Errorf("reload: %v", err)
			}
			close(done)
		})
	}()
	sig <- syscall.SIGHUP
	<-done
	cancel()

	file, _ := os.ReadFile(path)
	if !bytes.Contains(file, []byte(`"k-added-by-sql"`)) || !bytes.Equal(file, cache.Bytes()) {
		t.Errorf("after the signal the file is %s, want both keys and the served bytes", file)
	}
}

// TestPeriodicReloadReachesEveryCopy is design/38-replica-audit.md (auth): with two
// copies sharing one export file, a key added by `key rotate` and a SIGHUP that reaches
// only copy A is picked up by copy B on its own timer, so B serves and verifies the same
// key set as A instead of rejecting tokens signed with the new key.
func TestPeriodicReloadReachesEveryCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	keys := &fakeKeys{keys: []store.SigningKey{signingKey(t, "k-1")}}
	copyA, copyB := &token.JWKSCache{}, &token.JWKSCache{}
	for _, c := range []*token.JWKSCache{copyA, copyB} {
		if _, err := publishJWKS(context.Background(), keys, c, path); err != nil {
			t.Fatal(err)
		}
	}
	// The rotation lands before either loop starts, so the fake is never written
	// while a loop reads it.
	keys.keys = append(keys.keys, signingKey(t, "k-2"))

	// Every loop has stopped before the test returns, so none touches the temporary
	// directory after it is removed.
	ctx, cancel := context.WithCancel(context.Background())
	var loops sync.WaitGroup
	defer loops.Wait()
	defer cancel()
	run := func(sig <-chan os.Signal, interval time.Duration, reload func(bool)) {
		loops.Add(1)
		go func() {
			defer loops.Done()
			reloadLoop(ctx, sig, interval, reload)
		}()
	}

	sigA := make(chan os.Signal, 1)
	reloaded := make(chan struct{}, 1)
	run(sigA, time.Hour, func(signalled bool) {
		if _, _, err := rebuildJWKS(ctx, keys, copyA, path, signalled); err != nil {
			t.Errorf("copy A: %v", err)
		}
		reloaded <- struct{}{}
	})
	sigA <- syscall.SIGHUP
	<-reloaded
	if !bytes.Contains(copyA.Bytes(), []byte(`"k-2"`)) {
		t.Fatalf("copy A after its signal: %s", copyA.Bytes())
	}
	if bytes.Contains(copyB.Bytes(), []byte(`"k-2"`)) {
		t.Fatal("copy B changed before its own reload ran")
	}

	// Copy B gets no signal, only its timer.
	run(make(chan os.Signal), 10*time.Millisecond, func(signalled bool) {
		if signalled {
			t.Error("copy B got a signal")
		}
		if _, _, err := rebuildJWKS(ctx, keys, copyB, path, signalled); err != nil {
			t.Errorf("copy B: %v", err)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for !bytes.Equal(copyB.Bytes(), copyA.Bytes()) {
		if time.Now().After(deadline) {
			t.Fatalf("copy B never picked up the new key: %s", copyB.Bytes())
		}
		time.Sleep(5 * time.Millisecond)
	}
	file, _ := os.ReadFile(path)
	if !bytes.Equal(file, copyA.Bytes()) {
		t.Errorf("the shared export file is %s, want both copies' document", file)
	}
}

// TestPeriodicReloadLeavesAnUnchangedDocumentAlone: the timer's rebuild of an unchanged
// key set swaps nothing and does not touch the export file (a file removed by hand stays
// removed), while a forced rebuild (SIGHUP) writes it again. A failing database changes
// nothing either way.
func TestPeriodicReloadLeavesAnUnchangedDocumentAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	keys := &fakeKeys{keys: []store.SigningKey{signingKey(t, "k-1")}}
	cache := &token.JWKSCache{}
	if _, err := publishJWKS(context.Background(), keys, cache, path); err != nil {
		t.Fatal(err)
	}
	served := cache.Bytes()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	n, changed, err := rebuildJWKS(context.Background(), keys, cache, path, false)
	if err != nil || changed || n != 1 {
		t.Fatalf("unchanged rebuild = %d, %v, %v; want 1, false, nil", n, changed, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("an unchanged rebuild wrote the file: %v", err)
	}

	keys.err = errors.New("connection refused")
	if _, changed, err := rebuildJWKS(context.Background(), keys, cache, path, false); err == nil || changed {
		t.Errorf("rebuild with a failing database = %v, %v", changed, err)
	}
	if !bytes.Equal(served, cache.Bytes()) {
		t.Error("a failed rebuild changed the served document")
	}

	keys.err = nil
	if _, changed, err := rebuildJWKS(context.Background(), keys, cache, path, true); err != nil || !changed {
		t.Fatalf("forced rebuild = %v, %v", changed, err)
	}
	if file, _ := os.ReadFile(path); !bytes.Equal(file, served) {
		t.Errorf("forced rebuild wrote %s, want %s", file, served)
	}
}

// TestAFailedRebuildKeepsTheLastDocument: a database error during a reload changes
// neither the file nor the served document.
func TestAFailedRebuildKeepsTheLastDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	keys := &fakeKeys{keys: []store.SigningKey{signingKey(t, "k-1")}}
	cache := &token.JWKSCache{}
	if _, err := publishJWKS(context.Background(), keys, cache, path); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	served := cache.Bytes()

	keys.err = errors.New("connection refused")
	if _, err := publishJWKS(context.Background(), keys, cache, path); err == nil {
		t.Fatal("publishJWKS succeeded with a failing database")
	}
	keys.err, keys.keys = nil, nil
	if _, err := publishJWKS(context.Background(), keys, cache, path); err == nil {
		t.Fatal("publishJWKS published an empty key set")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) || !bytes.Equal(served, cache.Bytes()) {
		t.Error("a failed rebuild changed the file or the served document")
	}
}

// 01-auth §13 item 15 runs the reaper once by hand, with auth stopped: `auth reap`
// sweeps once with the configured retention and grace, reports what it deleted, and
// exits 0. A spent row rotated moments ago survives it.
func TestReapRunsOneSweepByHand(t *testing.T) {
	db, ctx := testdb.Open(t)
	t.Setenv("AUTH_DATABASE_URL", testdb.URL(t))
	account, _, err := db.FindOrCreateAccount(ctx, "test-method", uuid.New().String())
	if err != nil {
		t.Fatal(err)
	}
	spent := []byte(uuid.New().String())
	if _, err := db.Pool.Exec(ctx,
		`INSERT INTO refresh_token (token_id, account_id, family_id, token_hash, revoked, rotated_at, expires_at)
		 VALUES (gen_random_uuid(), $1, gen_random_uuid(), $2, true, now() - interval '5 seconds', now() + interval '1 hour')`,
		account, spent); err != nil {
		t.Fatal(err)
	}

	code, out := captureOutput(t, func() int { return run([]string{"reap"}) })
	if code != 0 {
		t.Fatalf("reap exited %d:\n%s", code, out)
	}
	if !strings.Contains(out, `"msg":"reaper swept"`) || !strings.Contains(out, `"refresh_tokens"`) {
		t.Errorf("reap did not report its sweep:\n%s", out)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM refresh_token WHERE token_hash = $1`, spent).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Error("reap deleted a row rotated 5 s ago")
	}
}

// 01-auth §13 item 22: with AUTH_PROTOTYPE_ENABLED=true and AUTH_ENV=production, serve
// exits 1 at startup, before it touches the network, and says why.
func TestServeExitsWhenThePrototypeIsOnOutsideDev(t *testing.T) {
	serveEnv(t)
	t.Setenv("AUTH_DEVICE_PEPPER_FILE", filepath.Join(t.TempDir(), "device_pepper"))
	t.Setenv("AUTH_PROTOTYPE_ENABLED", "true")
	t.Setenv("AUTH_ENV", "production")
	code, out := captureOutput(t, func() int { return run([]string{"serve"}) })
	if code != 1 {
		t.Fatalf("serve exited %d, want 1:\n%s", code, out)
	}
	if !strings.Contains(out, "AUTH_PROTOTYPE_ENABLED") || !strings.Contains(out, "AUTH_ENV=dev") {
		t.Errorf("the error does not say the prototype needs AUTH_ENV=dev:\n%s", out)
	}
}
