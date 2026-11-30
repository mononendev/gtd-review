// Package migrations embeds the SQL migration files, applied in name order by db.Migrate.
package migrations

import "embed"

// The pattern is `*` (not `*.sql`) so the package still builds while no migration exists; db.Migrate globs `*.sql`.
//
//go:embed *
var FS embed.FS
