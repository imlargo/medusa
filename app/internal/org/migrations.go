package org

import "embed"

// Migrations are the migrations of the tables this feature owns:
// organizations and memberships.
//
//go:embed migrations/*.sql
var Migrations embed.FS
