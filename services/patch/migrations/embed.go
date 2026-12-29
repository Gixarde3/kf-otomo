// Package migrations embeds the goose migration files, so the compiled binary carries
// its own schema and can apply it from a distroless image that has no .sql files on
// disk.
//
// This is Patch's own schema, in Patch's own database. It holds the recording index and
// nothing else: release manifests still come from Config's database, read-only, and are
// not described here.
package migrations

import "embed"

// FS holds the migration files. patch.go passes it to goose with SetBaseFS and "." as
// the directory, so every *.sql at this package's root is a migration.
//
//go:embed *.sql
var FS embed.FS
