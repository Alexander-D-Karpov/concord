// Package testutil provides helpers for database-backed tests: a pool, table
// truncation, and fixture seeders (SeedUser, SeedGuild, SeedRoom, SeedMembership,
// SeedRole, SeedEveryoneRole, SeedMemberRole, SeedDMChannel).
//
// SeedGuild gives every seeded guild an @everyone role, because the permission
// resolver grants nothing at all in a guild that has none — without it, every
// seeded member would be denied for a reason no test intended to set up.
//
// It connects to a real Postgres derived from test environment variables, so tests
// that import it require a live database (Pool skips the test when Postgres is
// unreachable). Each test process gets its own freshly-created, migrated database
// (concord_test_<pid>_<n>), so packages running in parallel never race on shared
// tables — one package's Truncate cannot affect another. Drop the per-run
// databases with `make test-cleanup`. Seeders take *testing.T and fail fast.
package testutil
