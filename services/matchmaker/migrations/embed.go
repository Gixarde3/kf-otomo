// Package migrations embeds the goose migration files, so the compiled binary carries
// its own schema and can apply it from a distroless image with no .sql files on disk.
package migrations

import "embed"

// FS holds the migration files. matchmaker.go passes it to goose with SetBaseFS and "." as
// the directory.
//
//go:embed *.sql
var FS embed.FS
