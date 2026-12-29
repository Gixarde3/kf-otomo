package nsrules_test

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/nsrules"
)

// TestVariantPointsNeverVaryOdds: a variant point in a gacha pool, in the trust policy or in the
// reward classes is refused where the draft is written; one elsewhere in economy.rules is not.
func TestVariantPointsNeverVaryOdds(t *testing.T) {
	point := `{"$experiment":"x","$variants":{"b":{"weight":2}}}`
	for _, tt := range []struct {
		ns, doc string
		want    []string
	}{
		{"economy.gacha", `{"pools":[{"id":"p","entries":[` + point + `]}]}`, []string{"/pools/0/entries/0/$experiment"}},
		{"economy.trust", `{"p2p_host":` + point + `}`, []string{"/p2p_host/$experiment"}},
		{"economy.rules", `{"classes":{"daily":` + point + `}}`, []string{"/classes/daily/$experiment"}},
		{"economy.rules", `{"currencies":[` + point + `]}`, nil},
		{"economy.store_products", `{"products":[` + point + `]}`, []string{"/products/0/$experiment"}},
		{"economy.rules", `not json`, nil},
	} {
		v := nsrules.For(tt.ns)
		if v == nil {
			t.Fatalf("no rule registered for %s", tt.ns)
		}
		var got []string
		for _, is := range v([]byte(tt.doc)) {
			got = append(got, is.Pointer)
			if !strings.Contains(is.Message, "may not vary") && !strings.Contains(is.Message, "may not vary it") {
				t.Errorf("%s: message %q does not say why", tt.ns, is.Message)
			}
		}
		if strings.Join(got, ",") != strings.Join(tt.want, ",") {
			t.Errorf("%s %s: issues at %v, want %v", tt.ns, tt.doc, got, tt.want)
		}
	}
}
