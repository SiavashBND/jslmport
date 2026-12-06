// Package migrations embeds the SQL migrations so the service binary can
// apply them (`server migrate up`) without extra tooling.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
