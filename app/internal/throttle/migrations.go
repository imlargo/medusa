package throttle

import "embed"

// Migrations are the migrations of the tables this feature owns:
// login_attempts.
//
//go:embed migrations/*.sql
var Migrations embed.FS
