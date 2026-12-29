package nsrules

import (
	"encoding/json"

	"github.com/otomo-live/otomo/services/config/internal/experiment"
	"github.com/otomo-live/otomo/services/config/internal/schema"
)

// economyNamespaces are the economy documents that hold gacha rates or loot tables somewhere
// (design/37 §8), and the store products a real-money purchase grants (design/47), which no
// variant may change either. Each is registered with forbiddenPoints, so a variant point that would make
// two players' odds or payouts differ is refused where the draft is written, not only when the
// economy loads the release.
var economyNamespaces = []string{"economy.gacha", "economy.trust", "economy.rules", "economy.store_products"}

// forbiddenPoints returns the validator for namespace: every variant point (design/37 §10.2)
// at a pointer experiment.ForbiddenPoint refuses is an issue. A document that is not JSON is
// skipped; the schema reports it.
func forbiddenPoints(namespace string) Validator {
	return func(doc []byte) []schema.Issue {
		var v any
		if json.Unmarshal(doc, &v) != nil {
			return nil
		}
		var issues []schema.Issue
		for _, p := range experiment.Points(v) {
			if reason, bad := experiment.ForbiddenPoint(namespace, p.Pointer); bad {
				issues = append(issues, schema.Issue{
					Pointer: p.Pointer + "/" + experiment.PointExperiment,
					Message: "a variant point may not be placed here: " + reason,
				})
			}
		}
		return issues
	}
}

// init adds the check to each namespace, after whatever rule the namespace already has (the
// economy's own rules register economy.rules, for one).
func init() {
	for _, ns := range economyNamespaces {
		check := forbiddenPoints(ns)
		if prior, taken := registry[ns]; taken {
			registry[ns] = func(doc []byte) []schema.Issue { return append(prior(doc), check(doc)...) }
		} else {
			registry[ns] = check
		}
	}
}
