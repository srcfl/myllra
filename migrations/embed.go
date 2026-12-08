// Package migrations embeds the SQL migrations the Rust build embeds with sqlx::migrate!, from
// this very folder, so both builds run the same files. sqlx reads only names of the form
// <version>_<description>.sql, so it skips this file; keep any Go file here free of '_'.
package migrations

import "embed"

// FS holds every migration, NNNN_description.sql.
//
//go:embed *.sql
var FS embed.FS
