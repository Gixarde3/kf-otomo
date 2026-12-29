package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/config"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// TestBundleSourceReadsTheReplicaAndFallsBack: with CONFIG_DATABASE_READ_URL set, the bundle
// route's read goes to the replica, and a replica that cannot answer (down, or behind the
// release asked for) costs nothing but a second read on the primary (design/46 §2).
func TestBundleSourceReadsTheReplicaAndFallsBack(t *testing.T) {
	primary := testDB(t)
	url := os.Getenv("CONFIG_TEST_DATABASE_URL")
	ctx := context.Background()

	head, err := primary.HeadRelease(ctx, "dev")
	if err != nil {
		t.Fatalf("HeadRelease: %v", err)
	}
	want, err := primary.BundleSource(ctx, head)
	if err != nil {
		t.Fatalf("BundleSource on the primary: %v", err)
	}

	for _, tc := range []struct {
		name, read string
	}{
		{"replica answers", url},
		{"replica unreachable", "postgres://nobody:none@127.0.0.1:1/config?sslmode=disable&connect_timeout=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.NewPool(ctx, config.Config{DatabaseURL: url, DBMaxConns: 2, DatabaseReadURL: tc.read + "&application_name=replica", DBReadMaxConns: 2})
			if err != nil {
				t.Fatalf("NewPool with a read URL: %v", err)
			}
			defer db.Close()
			if db.Read == nil {
				t.Fatal("a read URL different from the primary's opened no read pool")
			}
			got, err := db.BundleSource(ctx, head)
			if err != nil {
				t.Fatalf("BundleSource: %v", err)
			}
			if got.ReleaseID != want.ReleaseID || got.Channel != want.Channel || len(got.Entries) != len(want.Entries) {
				t.Errorf("BundleSource = %+v, want %+v", got, want)
			}
		})
	}

	same, err := store.NewPool(ctx, config.Config{DatabaseURL: url, DBMaxConns: 2, DatabaseReadURL: url, DBReadMaxConns: 2})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer same.Close()
	if same.Read != nil {
		t.Error("a read URL equal to the primary's opened a second pool")
	}
}
