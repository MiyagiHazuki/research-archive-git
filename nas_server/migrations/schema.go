// Package migrations bundles the SQL shipped with ragd.
package migrations

import _ "embed"

// Each migration step reads the previous version's schema and stamps its own.
// Latest is the version this build creates, migrates to and accepts; a
// database at any other version is refused.
const (
	V1     = 1
	V2     = 2
	V3     = 3
	V4     = 4
	V5     = 5
	V6     = 6
	V7     = 7
	V8     = 8
	V9     = 9
	V10    = 10
	V11    = 11
	V12    = 12
	Latest = V12
)

//go:embed 001_users.sql
var UsersV1 string

//go:embed 002_tokens.sql
var TokensV2 string

//go:embed 003_repositories.sql
var RepositoriesV3 string

//go:embed 004_objects.sql
var ObjectsV4 string

//go:embed 005_transfers.sql
var TransfersV5 string

//go:embed 006_volume_binding.sql
var VolumeV6 string

//go:embed 007_block_intents.sql
var IntentsV7 string

//go:embed 008_restore.sql
var RestoreV8 string

//go:embed 009_lifecycle.sql
var LifecycleV9 string

// The three maintenance components upgrade together in one transaction.
//
//go:embed 010_gc.sql
var gcV10 string

//go:embed 010_jobs.sql
var jobsV10 string

//go:embed 010_audit.sql
var auditV10 string

//go:embed 011_backup.sql
var BackupV11 string

//go:embed 012_language.sql
var LanguageV12 string

// Steps contains immutable forward migrations in schema-version order.
var Steps = [Latest]string{UsersV1, TokensV2, RepositoriesV3, ObjectsV4, TransfersV5, VolumeV6, IntentsV7, RestoreV8, LifecycleV9, gcV10 + "\n" + jobsV10 + "\n" + auditV10, BackupV11, LanguageV12}
