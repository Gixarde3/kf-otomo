package modmanifest

import _ "embed"

// SchemaJSON is module.schema.json, the manifest's JSON Schema, for editors and for tools
// that check a manifest before otomo sees it. Validate is authoritative; a test keeps the
// two in step.
//
//go:embed module.schema.json
var SchemaJSON []byte
