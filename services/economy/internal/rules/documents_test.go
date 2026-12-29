package rules

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLoadsADirectoryOfDocuments loads a deployment's four documents from a directory and prints
// what it found. It is the check to run before a release is published, and the one that caught the
// first draft of a set that had a limit window written as a bare number:
//
//	ECONOMY_DOCS_DIR=/path/to/economy/docs go test -run LoadsADirectory -v ./internal/rules/
//
// It is skipped without the variable, because the documents belong to a game and not to this
// repository: a fixture here would be a fixture that drifts.
func TestLoadsADirectoryOfDocuments(t *testing.T) {
	dir := os.Getenv("ECONOMY_DOCS_DIR")
	if dir == "" {
		t.Skip("ECONOMY_DOCS_DIR not set")
	}
	docs := map[string][]byte{}
	for _, ns := range Namespaces() {
		raw, err := os.ReadFile(filepath.Join(dir, ns+".json"))
		if err != nil {
			if (ns == NamespaceTrust || ns == NamespaceHooks || ns == NamespaceStoreProducts) && os.IsNotExist(err) {
				continue // the trust, hooks and store product documents are optional
			}
			t.Fatalf("%s: %v", ns, err)
		}
		docs[ns] = raw
	}
	set, err := Load(docs, "kf-test", "config")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	t.Logf("currencies=%v items=%d classes=%d offers=%d pools=%d tracks=%d",
		set.Currencies(), len(set.Items()), len(set.classes), len(set.Offers()), len(set.Pools()), len(set.Tracks()))
	if c, ok := set.Class("milestone.b"); ok {
		t.Logf("milestone.b pays %d grants", len(c.Grants))
	}
	if p, ok := set.Pool("cosmetic.standard"); ok {
		t.Logf("pool total weight %d over %d entries, pity after %d", p.TotalWeight(), len(p.Entries), p.Pity.After)
	}
}
