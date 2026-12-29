// Package nsrules holds cross-field rules for specific namespaces.
//
// JSON Schema checks each value on its own; some documents have rules that span values
// (a window must end after it starts, two rows must not share a key), which a schema
// cannot say. A namespace that has such rules registers one Validator here, keyed by its
// name, and Config applies it wherever a draft is written. A namespace with no entry is
// not checked, so this is opt-in per namespace and a custom namespace is never affected.
package nsrules

import (
	"github.com/otomo-live/otomo/services/config/internal/experiment"
	"github.com/otomo-live/otomo/services/config/internal/schema"
)

// Validator inspects a whole draft document and returns the rules it breaks, each
// located by a JSON Pointer. It must tolerate a document that does not satisfy the
// namespace's schema (a draft is work in progress): anything it cannot interpret is
// skipped, never reported, because shape errors are the schema's to report.
type Validator func(doc []byte) []schema.Issue

// registry maps a namespace name to its validator. Add a namespace here and nowhere else.
var registry = map[string]Validator{
	"announcements":      Announcements,
	experiment.Namespace: Experiments,
	"economy.rules":      EconomyRules,
	"economy.tasks":      EconomyTasks,
}

// For returns the validator registered for namespace, or nil when it has none.
func For(namespace string) Validator {
	return registry[namespace]
}
