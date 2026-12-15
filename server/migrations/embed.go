package migrations

import "embed"

// FS embeds the platform SQL migrations and amended.json metadata.
//
//go:embed *.sql amended.json
var FS embed.FS
