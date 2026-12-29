package experiment

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"strconv"
	"testing"
)

// vectorsPath is the file every implementation of the assignment replays: this package (the
// authority) and any SDK or service that computes a bucket itself.
const vectorsPath = "../../../../testdata/experiment_assignment_vectors.json"

// update rewrites the vector file from this implementation:
//
//	go test ./internal/experiment -run TestAssignmentVectors -update
//
// The inputs are the ones vectorInputs lists; review the diff, since a changed bucket is a
// changed assignment for every player of every running experiment.
var update = flag.Bool("update", false, "rewrite testdata/experiment_assignment_vectors.json from this implementation")

type vectorFile struct {
	About    []string        `json:"about"`
	Buckets  []bucketVector  `json:"buckets"`
	Variants []variantVector `json:"variants"`
}

type bucketVector struct {
	Salt     string `json:"salt"`
	PlayerID string `json:"player_id"`
	// HMAC is the full HMAC-SHA256 in lower-case hex, so an implementation that disagrees can see
	// whether its hash or its reduction is wrong.
	HMAC string `json:"hmac_sha256"`
	// First8 is the first 8 bytes as an unsigned big-endian integer, in decimal (as a string,
	// since it does not fit a JSON number's exact range).
	First8 string `json:"first8_be_uint64"`
	Bucket int    `json:"bucket"`
}

type variantVector struct {
	Weights  []int          `json:"weights"`
	ByBucket map[string]int `json:"variant_index_by_bucket"`
}

func vectorInputs() [][2]string {
	return [][2]string{
		{"exp-salt-0001", "00000000-0000-0000-0000-000000000000"},
		{"exp-salt-0001", "8d6f1c9e-3b2a-4c1d-9e7f-5a4b3c2d1e0f"},
		{"exp-salt-0001", "player-1"},
		{"exp-salt-0001", "player-2"},
		{"exp-salt-0002", "player-1"},
		{"onboarding_v2_2026", "f47ac10b-58cc-4372-a567-0e02b2c3d479"},
		{"onboarding_v2_2026", "F47AC10B-58CC-4372-A567-0E02B2C3D479"},
		{"onboarding_v2_2026", ""},
		{"salt with spaces ", "player-1"},
		{"ソルト-日本語-salt", "プレイヤー-42"},
		{"emoji-salt-\U0001F3B2", "café"},
		{"emoji-salt-\U0001F3B2", "café"},
		{"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "a-player-id-longer-than-the-sha256-block-size-of-sixty-four-bytes-0123456789"},
	}
}

func variantInputs() [][]int {
	return [][]int{{5000, 5000}, {3334, 3333, 3333}, {100, 100}, {0, 9000, 1000}}
}

func buildVectors() vectorFile {
	f := vectorFile{About: []string{
		"Experiment assignment vectors (design/37-experiments.md section 5): (salt, player id) -> bucket.",
		"bucket = HMAC-SHA256(key = UTF-8 bytes of salt, message = UTF-8 bytes of player id); take the first 8 bytes of the MAC as an unsigned 64-bit big-endian integer; bucket = that integer mod 10000.",
		"Strings are used exactly as stored: no Unicode normalisation, trimming or case folding (two of the vectors differ only by that).",
		"variants: weights in declaration order own consecutive bucket ranges [0, w1), [w1, w1+w2), ...; a bucket at or past the sum of the weights is in no variant (index -1).",
		"Regenerate with: go test ./internal/experiment -run TestAssignmentVectors -update (from services/config).",
	}}
	for _, in := range vectorInputs() {
		mac := hmac.New(sha256.New, []byte(in[0]))
		mac.Write([]byte(in[1]))
		sum := mac.Sum(nil)
		var first8 uint64
		for _, b := range sum[:8] {
			first8 = first8<<8 | uint64(b)
		}
		f.Buckets = append(f.Buckets, bucketVector{
			Salt: in[0], PlayerID: in[1],
			HMAC:   hex.EncodeToString(sum),
			First8: strconv.FormatUint(first8, 10),
			Bucket: Bucket(in[0], in[1]),
		})
	}
	for _, w := range variantInputs() {
		vs := variantsOf(w)
		total := 0
		for _, x := range w {
			total += x
		}
		by := map[string]int{}
		// The edges of every range, and the first unassigned bucket.
		probe := []int{0, Buckets - 1, total - 1, total}
		end := 0
		for _, x := range w {
			probe = append(probe, end, end+x-1, end+x)
			end += x
		}
		for _, b := range probe {
			if b < 0 || b >= Buckets {
				continue
			}
			by[strconv.Itoa(b)] = indexOf(vs, VariantForBucket(vs, b))
		}
		f.Variants = append(f.Variants, variantVector{Weights: w, ByBucket: by})
	}
	return f
}

func variantsOf(weights []int) []Variant {
	vs := make([]Variant, len(weights))
	for i, w := range weights {
		vs[i] = Variant{ID: fmt.Sprintf("v%d", i), Weight: w}
	}
	return vs
}

func indexOf(vs []Variant, id string) int {
	for i, v := range vs {
		if v.ID == id {
			return i
		}
	}
	return -1
}

func TestAssignmentVectors(t *testing.T) {
	want := buildVectors()
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	e.SetIndent("", " ")
	if err := e.Encode(want); err != nil {
		t.Fatal(err)
	}
	enc := buf.Bytes()
	if *update {
		if err := os.WriteFile(vectorsPath, enc, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("read vectors (run with -update to create): %v", err)
	}
	// Compare decoded, so a checkout that rewrites line endings does not fail the test.
	var file vectorFile
	if err := json.Unmarshal(got, &file); err != nil {
		t.Fatal(err)
	}
	for i, v := range file.Buckets {
		if b := Bucket(v.Salt, v.PlayerID); b != v.Bucket {
			t.Errorf("vector %d (%q, %q): Bucket = %d, file says %d", i, v.Salt, v.PlayerID, b, v.Bucket)
		}
	}
	for i, v := range file.Variants {
		vs := variantsOf(v.Weights)
		for b, idx := range v.ByBucket {
			n, _ := strconv.Atoi(b)
			if got := indexOf(vs, VariantForBucket(vs, n)); got != idx {
				t.Errorf("variants %d %v: bucket %d → %d, file says %d", i, v.Weights, n, got, idx)
			}
		}
	}
	if !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), enc) {
		t.Error("the vector file differs from what this implementation writes; run with -update and review the diff")
	}
}

// TestAppendingAVariantMovesNoOne is the stability property design/37 §5.2 promises: adding a
// variant at the end, with the earlier variants' weights unchanged, leaves every player who was
// in a variant in the same one. Only players from the unenrolled buckets join the new variant.
func TestAppendingAVariantMovesNoOne(t *testing.T) {
	before := Definition{Salt: "append-test-salt", Variants: []Variant{{ID: "control", Weight: 3000}, {ID: "a", Weight: 3000}}}
	after := before
	after.Variants = append(append([]Variant(nil), before.Variants...), Variant{ID: "b", Weight: 3000})

	moved, joined := 0, 0
	for i := range 100000 {
		id := fmt.Sprintf("player-%06d", i)
		was, is := Assign(before, id), Assign(after, id)
		switch {
		case was != "" && was != is:
			moved++
		case was == "" && is == "b":
			joined++
		case was == "" && is != "":
			t.Fatalf("%s was unenrolled and is now in %q, not the new variant", id, is)
		}
	}
	if moved != 0 {
		t.Errorf("%d enrolled players changed variant when one was appended", moved)
	}
	// About 30% of players are in the new variant's buckets.
	if joined < 29000 || joined > 31000 {
		t.Errorf("%d players joined the new variant, want about 30000", joined)
	}

	// The converse, so the test above cannot pass by accident: changing an earlier weight does
	// move players.
	shifted := before
	shifted.Variants = []Variant{{ID: "control", Weight: 2000}, {ID: "a", Weight: 3000}}
	moved = 0
	for i := range 10000 {
		id := fmt.Sprintf("player-%06d", i)
		if was := Assign(before, id); was != "" && was != Assign(shifted, id) {
			moved++
		}
	}
	if moved == 0 {
		t.Error("changing the first weight moved no one; the ranges are not consecutive")
	}
}

func TestVariantForBucket(t *testing.T) {
	vs := []Variant{{ID: "a", Weight: 2500}, {ID: "z", Weight: 0}, {ID: "b", Weight: 2500}}
	for _, c := range []struct {
		b    int
		want string
	}{{0, "a"}, {2499, "a"}, {2500, "b"}, {4999, "b"}, {5000, ""}, {9999, ""}, {-1, ""}} {
		if got := VariantForBucket(vs, c.b); got != c.want {
			t.Errorf("bucket %d: %q, want %q", c.b, got, c.want)
		}
	}
}

// TestBucketsAreUniform: across many players the buckets are spread evenly (a chi-square
// statistic over 100 groups of 100 buckets, far from its critical value), and two salts
// assign independently.
func TestBucketsAreUniform(t *testing.T) {
	const players = 200000
	var groups [100]int
	same := 0
	for i := range players {
		id := fmt.Sprintf("uniform-%d", i)
		b := Bucket("uniform-salt-1", id)
		groups[b/100]++
		if b/5000 == Bucket("uniform-salt-2", id)/5000 {
			same++
		}
	}
	var chi2 float64
	exp := float64(players) / 100
	for _, g := range groups {
		chi2 += (float64(g) - exp) * (float64(g) - exp) / exp
	}
	// The 0.999 quantile of chi-square with 99 degrees of freedom is about 148.2.
	if chi2 > 148.2 {
		t.Errorf("chi-square over 100 groups = %.1f, buckets are not uniform", chi2)
	}
	// Independent halves agree half the time.
	if r := float64(same) / players; math.Abs(r-0.5) > 0.01 {
		t.Errorf("two salts agree on the half %.3f of the time, want 0.5", r)
	}
}
