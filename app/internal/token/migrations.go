package token

import "embed"

// Migrations are the migrations of the tables this feature owns:
// one_time_tokens.
//
//go:embed migrations/*.sql
var Migrations embed.FS
