// Package migrations embeds the client's local SQLite schema.
package migrations

import _ "embed"

// Workspace creates schema version 1 inside the caller's transaction.
//
//go:embed 001_workspace.sql
var Workspace string
