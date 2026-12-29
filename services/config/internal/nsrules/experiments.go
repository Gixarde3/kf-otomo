package nsrules

import (
	"github.com/otomo-live/otomo/services/config/internal/experiment"
	"github.com/otomo-live/otomo/services/config/internal/schema"
)

// Experiments checks the `experiments` namespace (design/37-experiments.md §4.2). The rules
// live in the experiment package, which a second service copies; this only carries its
// problems over as issues.
func Experiments(doc []byte) []schema.Issue {
	problems := experiment.Validate(doc)
	if len(problems) == 0 {
		return nil
	}
	issues := make([]schema.Issue, len(problems))
	for i, p := range problems {
		issues[i] = schema.Issue{Pointer: p.Pointer, Message: p.Message}
	}
	return issues
}
