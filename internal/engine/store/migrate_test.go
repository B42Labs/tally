package store_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/b42labs/tally/internal/core/application"
	"github.com/b42labs/tally/internal/engine/store"
	"github.com/b42labs/tally/internal/engine/store/storetest"
	enginemigrations "github.com/b42labs/tally/migrations/engine"
)

// chainVersions is every version of the embedded engine chain, oldest first.
// The chain is numbered sequentially from 1, so its highest version names the
// whole of it; a gap in the numbering fails the tests below.
var chainVersions = func() []int64 {
	versions := make([]int64, 0, enginemigrations.Version)
	for version := int64(1); version <= enginemigrations.Version; version++ {
		versions = append(versions, version)
	}
	return versions
}()

// wantTables is every table the embedded chain creates, sorted. Goose's own
// bookkeeping table is not part of the schema and the queries below exclude it.
var wantTables = []string{
	"adjustment_records",
	"billing_periods",
	"correction_deltas",
	"cost_snapshot_records",
	"cost_snapshot_resources",
	"cost_snapshot_totals",
	"cost_snapshots",
	"pricing_models",
	"project_statements",
	"rated_records",
	"runs",
	"usage_records",
}

// consoleReaderTables is what migration 0003 grants the console's reader role
// SELECT on, sorted: every table of the schema as it stood then. The cost
// snapshot tables of migration 0006 are the Reporting API's alone.
var consoleReaderTables = []string{
	"adjustment_records",
	"billing_periods",
	"correction_deltas",
	"pricing_models",
	"project_statements",
	"rated_records",
	"runs",
	"usage_records",
}

// costSnapshotTables are the two tables migration 0006 creates and the ones
// migrations 0007 and 0009 create, sorted.
var costSnapshotTables = []string{
	"cost_snapshot_records", "cost_snapshot_resources", "cost_snapshot_totals", "cost_snapshots",
}

// belowApplication is the version below migration 0010, the one that adds the
// application to the usage records and the correction deltas.
const belowApplication = 9

// belowSnapshotRecords is the version below migration 0009, the one that
// creates the per-draft amounts of a cost snapshot.
const belowSnapshotRecords = 8

// belowPricingGrant is the version below migration 0008, the one that grants
// the Reporting API's reader role SELECT on the pricing model.
const belowPricingGrant = 7

// belowSnapshotResources is the version below migration 0007, the one that
// creates the per-resource amounts of a cost snapshot.
const belowSnapshotResources = 6

// belowCostSnapshots is the version below migration 0006, the one that creates
// the cost snapshot tables.
const belowCostSnapshots = 5

// belowConsoleReaderRole is the version below migration 0003, so a rollback to
// it runs that migration's Down and a run up from it creates the role.
const belowConsoleReaderRole = 2

// belowReportingReaderRole is the version below migration 0004, the one that
// creates the Reporting API's reader role.
const belowReportingReaderRole = 3

// reportingReaderTables is what migrations 0004 and 0006 to 0009 grant the
// Reporting API's reader role SELECT on, sorted: every table of the schema.
var reportingReaderTables = []string{
	"adjustment_records",
	"billing_periods",
	"correction_deltas",
	"cost_snapshot_records",
	"cost_snapshot_resources",
	"cost_snapshot_totals",
	"cost_snapshots",
	"pricing_models",
	"project_statements",
	"rated_records",
	"runs",
	"usage_records",
}

// applicationTables are the two tables migration 0010 gives an application.
var applicationTables = []string{"usage_records", "correction_deltas"}

// The period every seeded run meters. The month is the concept's worked
// example, which nothing here depends on beyond being a valid half-open month.
var (
	periodFrom = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	periodTo   = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
)

func TestMigrate(t *testing.T) {
	db := storetest.NewDB(t)

	t.Run("an empty database receives the whole chain", func(t *testing.T) {
		fresh := db.NewSiblingDB(t, "migrate_fresh")

		applied, err := store.Migrate(t.Context(), fresh)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if !slices.Equal(applied, chainVersions) {
			t.Errorf("Migrate() = %v, want %v", applied, chainVersions)
		}

		s, err := store.New(t.Context(), fresh)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		if tables := publicTables(t, s); !slices.Equal(tables, wantTables) {
			t.Errorf("tables = %v, want the twelve of the schema %v", tables, wantTables)
		}
		// The role is there from the database the container was migrated with,
		// so this chain met it already created and has to grant all the same.
		assertConsoleReaderGrants(t, s)
		assertReportingReaderGrants(t, s)
	})

	t.Run("a second run applies nothing", func(t *testing.T) {
		applied, err := store.Migrate(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if len(applied) != 0 {
			t.Errorf("Migrate() = %v, want nothing applied to a database already on the chain", applied)
		}
	})

	t.Run("the chain gives the console's reader role SELECT and nothing else", func(t *testing.T) {
		// The role the console reads through, without a login of its own:
		// tally-engine ensure-console-role makes tally_console a member of it.
		var canLogin bool
		err := db.Store.Pool().QueryRow(t.Context(),
			`SELECT rolcanlogin FROM pg_roles WHERE rolname = 'tally_console_reader'`).Scan(&canLogin)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			t.Fatal("the chain left no role tally_console_reader, so the console has nothing to read the engine database through")
		case err != nil:
			t.Fatalf("querying pg_roles: %v", err)
		case canLogin:
			t.Error("tally_console_reader may log in, want a group role whose password nobody has to keep")
		}

		assertConsoleReaderGrants(t, db.Store)
		if consoleReaderMay(t, db.Store, "goose_db_version_engine", "SELECT") {
			t.Error("tally_console_reader may read goose_db_version_engine, want the chain's bookkeeping left out of the grant")
		}
		for _, table := range wantTables {
			if consoleReaderMay(t, db.Store, table, "INSERT, UPDATE, DELETE, TRUNCATE") {
				t.Errorf("tally_console_reader may change %s, want SELECT and nothing else", table)
			}
		}
		// The console shows runs, and a cost snapshot is not one.
		for _, table := range costSnapshotTables {
			if consoleReaderMay(t, db.Store, table, "SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER") {
				t.Errorf("tally_console_reader holds a privilege on %s, want none", table)
			}
		}
	})

	t.Run("the chain gives the Reporting API's reader role SELECT on twelve tables and nothing else", func(t *testing.T) {
		// The role the Reporting API reads through, without a login of its own:
		// tally-engine ensure-reporting-role makes tally_reporting a member of it.
		var canLogin bool
		err := db.Store.Pool().QueryRow(t.Context(),
			`SELECT rolcanlogin FROM pg_roles WHERE rolname = 'tally_reporting_reader'`).Scan(&canLogin)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			t.Fatal("the chain left no role tally_reporting_reader, so the Reporting API has nothing to read the engine database through")
		case err != nil:
			t.Fatalf("querying pg_roles: %v", err)
		case canLogin:
			t.Error("tally_reporting_reader may log in, want a group role whose password nobody has to keep")
		}

		assertReportingReaderGrants(t, db.Store)
		// The chain's bookkeeping is nobody's business but the migrator's, so
		// it is granted nothing.
		if roleMay(t, db.Store, store.ReportingReaderRole, "goose_db_version_engine",
			"SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER") {
			t.Error("tally_reporting_reader holds a privilege on goose_db_version_engine, want none")
		}
		for _, table := range wantTables {
			if roleMay(t, db.Store, store.ReportingReaderRole, table, "INSERT, UPDATE, DELETE, TRUNCATE") {
				t.Errorf("tally_reporting_reader may change %s, want SELECT and nothing else", table)
			}
		}
	})

	t.Run("a rollback to 5 drops the cost snapshot tables", func(t *testing.T) {
		rolledBack, err := store.MigrateDownTo(t.Context(), db.URL, belowCostSnapshots)
		if err != nil {
			t.Fatalf("MigrateDownTo(%d) error = %v, want nil", belowCostSnapshots, err)
		}
		if want := []int64{10, 9, 8, 7, 6}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(%d) = %v, want %v", belowCostSnapshots, rolledBack, want)
		}
		if tables := publicTables(t, db.Store); !slices.Equal(tables, consoleReaderTables) {
			t.Errorf("tables after the rollback = %v, want the eight of migration 5 %v", tables, consoleReaderTables)
		}

		applied, err := store.Migrate(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if want := []int64{6, 7, 8, 9, 10}; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}
		if tables := publicTables(t, db.Store); !slices.Equal(tables, wantTables) {
			t.Errorf("tables after migrating up again = %v, want %v", tables, wantTables)
		}
		assertReportingReaderGrants(t, db.Store)
	})

	t.Run("a rollback to 6 drops the per-resource amounts and their index", func(t *testing.T) {
		const index = "idx_rated_usage_record"
		if !indexExists(t, db.Store, index) {
			t.Fatalf("the chain left no %s", index)
		}

		rolledBack, err := store.MigrateDownTo(t.Context(), db.URL, belowSnapshotResources)
		if err != nil {
			t.Fatalf("MigrateDownTo(%d) error = %v, want nil", belowSnapshotResources, err)
		}
		if want := []int64{10, 9, 8, 7}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(%d) = %v, want %v", belowSnapshotResources, rolledBack, want)
		}
		if tables := publicTables(t, db.Store); slices.Contains(tables, "cost_snapshot_resources") {
			t.Errorf("tables after the rollback = %v, want cost_snapshot_resources dropped", tables)
		}
		if indexExists(t, db.Store, index) {
			t.Errorf("%s survived the rollback to %d", index, belowSnapshotResources)
		}

		applied, err := store.Migrate(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if want := []int64{7, 8, 9, 10}; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}
		if tables := publicTables(t, db.Store); !slices.Equal(tables, wantTables) {
			t.Errorf("tables after migrating up again = %v, want %v", tables, wantTables)
		}
		if !indexExists(t, db.Store, index) {
			t.Errorf("%s is missing after migrating up again", index)
		}
		assertReportingReaderGrants(t, db.Store)
	})

	// The records of a finalized run are immutable, and the migration has to
	// leave them so: the column arrives through its default, which rewrites no
	// row and fires no trigger. The database is one of its own, because a
	// finalized run cannot be removed from it again.
	t.Run("a rollback to 9 drops the application and a run up reads a finalized run as untagged", func(t *testing.T) {
		url := db.NewSiblingDB(t, "migrate_application")
		if _, err := store.Migrate(t.Context(), url); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), url)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		rolledBack, err := store.MigrateDownTo(t.Context(), url, belowApplication)
		if err != nil {
			t.Fatalf("MigrateDownTo(%d) error = %v, want nil", belowApplication, err)
		}
		if want := []int64{10}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(%d) = %v, want %v", belowApplication, rolledBack, want)
		}
		for _, table := range applicationTables {
			if columnExists(t, s, table, "application") {
				t.Errorf("%s still carries an application after the rollback, want the column dropped", table)
			}
		}

		// A run the release before this migration metered and closed.
		runID := seedRun(t, s)
		seedRecords(t, s, runID, "closed")
		if _, err := s.Pool().Exec(t.Context(),
			`UPDATE runs SET status = 'finalized', completed_at = now() WHERE id = $1`, runID); err != nil {
			t.Fatalf("finalizing the run: %v", err)
		}

		applied, err := store.Migrate(t.Context(), url)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil over the records of a finalized run", err)
		}
		if want := []int64{10}; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}
		for _, table := range applicationTables {
			if got, want := applicationsOf(t, s, table, runID), []string{application.Untagged}; !slices.Equal(got, want) {
				t.Errorf("the applications of the finalized run in %s = %q, want %q", table, got, want)
			}
		}

		// Down with that run in place: what is dropped is a column, so the
		// triggers that hold its records do not refuse it, and the next run up
		// finds the records as they were written.
		if _, err := store.MigrateDownTo(t.Context(), url, belowApplication); err != nil {
			t.Fatalf("MigrateDownTo(%d) error = %v, want nil over the records of a finalized run",
				belowApplication, err)
		}
		if _, err := store.Migrate(t.Context(), url); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		for _, table := range applicationTables {
			if got, want := applicationsOf(t, s, table, runID), []string{application.Untagged}; !slices.Equal(got, want) {
				t.Errorf("the applications of the finalized run in %s after the second run up = %q, want %q",
					table, got, want)
			}
		}
		assertRefused(t, s, "giving a usage record of the finalized run another application",
			`UPDATE usage_records SET application = 'shop' WHERE run_id = $1`, runID,
			"records of finalized run", "are immutable")
		assertRefused(t, s, "giving a correction delta of the finalized run another application",
			`UPDATE correction_deltas SET application = 'shop' WHERE run_id = $1`, runID,
			"records of finalized run", "are immutable")
	})

	t.Run("a rollback to 8 drops the per-draft amounts", func(t *testing.T) {
		rolledBack, err := store.MigrateDownTo(t.Context(), db.URL, belowSnapshotRecords)
		if err != nil {
			t.Fatalf("MigrateDownTo(%d) error = %v, want nil", belowSnapshotRecords, err)
		}
		if want := []int64{10, 9}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(%d) = %v, want %v", belowSnapshotRecords, rolledBack, want)
		}
		want := slices.DeleteFunc(slices.Clone(wantTables), func(table string) bool {
			return table == "cost_snapshot_records"
		})
		if tables := publicTables(t, db.Store); !slices.Equal(tables, want) {
			t.Errorf("tables after the rollback = %v, want %v", tables, want)
		}

		applied, err := store.Migrate(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if want := []int64{9, 10}; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}
		if tables := publicTables(t, db.Store); !slices.Equal(tables, wantTables) {
			t.Errorf("tables after migrating up again = %v, want %v", tables, wantTables)
		}
		assertReportingReaderGrants(t, db.Store)
	})

	t.Run("a rollback to 7 revokes the Reporting API's read of the pricing model", func(t *testing.T) {
		rolledBack, err := store.MigrateDownTo(t.Context(), db.URL, belowPricingGrant)
		if err != nil {
			t.Fatalf("MigrateDownTo(%d) error = %v, want nil", belowPricingGrant, err)
		}
		if want := []int64{10, 9, 8}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(%d) = %v, want %v", belowPricingGrant, rolledBack, want)
		}
		if roleMay(t, db.Store, store.ReportingReaderRole, "pricing_models", "SELECT") {
			t.Error("tally_reporting_reader still reads pricing_models after the rollback, want the grant revoked")
		}
		for _, table := range reportingReaderTables {
			// Migration 9's table is rolled back as well.
			if table == "pricing_models" || table == "cost_snapshot_records" {
				continue
			}
			if !roleMay(t, db.Store, store.ReportingReaderRole, table, "SELECT") {
				t.Errorf("tally_reporting_reader holds no SELECT on %s after the rollback, want the grants of 4, 6 and 7 kept", table)
			}
		}
		// The console reads the pricing model through migration 3's grant,
		// which the rollback leaves alone.
		assertConsoleReaderGrants(t, db.Store)

		applied, err := store.Migrate(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if want := []int64{8, 9, 10}; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}
		assertReportingReaderGrants(t, db.Store)
	})

	t.Run("a rollback below the Reporting API's reader role revokes its grants and keeps the role", func(t *testing.T) {
		above := chainVersions[belowReportingReaderRole:]

		rolledBack, err := store.MigrateDownTo(t.Context(), db.URL, belowReportingReaderRole)
		if err != nil {
			t.Fatalf("MigrateDownTo(%d) error = %v, want nil", belowReportingReaderRole, err)
		}
		want := slices.Clone(above)
		slices.Reverse(want)
		if !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(%d) = %v, want %v", belowReportingReaderRole, rolledBack, want)
		}

		var kept bool
		if err := db.Store.Pool().QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tally_reporting_reader')`).Scan(&kept); err != nil {
			t.Fatalf("querying pg_roles: %v", err)
		}
		if !kept {
			t.Error("the rollback dropped tally_reporting_reader, want it revoked and kept")
		}
		// The tables of migration 0003's schema, the ones that exist at this
		// version.
		for _, table := range consoleReaderTables {
			if roleMay(t, db.Store, store.ReportingReaderRole, table, "SELECT") {
				t.Errorf("tally_reporting_reader still reads %s after the rollback, want the grant revoked", table)
			}
		}
		// The console's reader belongs to migration 3, which stays applied.
		assertConsoleReaderGrants(t, db.Store)

		applied, err := store.Migrate(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if !slices.Equal(applied, above) {
			t.Errorf("Migrate() = %v, want %v", applied, above)
		}
		assertReportingReaderGrants(t, db.Store)
	})

	t.Run("a rollback below the console's reader role revokes its grants and keeps the role", func(t *testing.T) {
		above := chainVersions[belowConsoleReaderRole:]

		rolledBack, err := store.MigrateDownTo(t.Context(), db.URL, belowConsoleReaderRole)
		if err != nil {
			t.Fatalf("MigrateDownTo(%d) error = %v, want nil", belowConsoleReaderRole, err)
		}
		want := slices.Clone(above)
		slices.Reverse(want)
		if !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(%d) = %v, want %v", belowConsoleReaderRole, rolledBack, want)
		}

		// Another database of the server may hold memberships in the role, so the
		// rollback leaves it where it is.
		var kept bool
		if err := db.Store.Pool().QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tally_console_reader')`).Scan(&kept); err != nil {
			t.Fatalf("querying pg_roles: %v", err)
		}
		if !kept {
			t.Error("the rollback dropped tally_console_reader, want it revoked and kept")
		}
		for _, table := range consoleReaderTables {
			if consoleReaderMay(t, db.Store, table, "SELECT") {
				t.Errorf("tally_console_reader still reads %s after the rollback, want the grant revoked", table)
			}
		}

		applied, err := store.Migrate(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if !slices.Equal(applied, above) {
			t.Errorf("Migrate() = %v, want %v", applied, above)
		}
		assertConsoleReaderGrants(t, db.Store)
	})

	t.Run("the chain rolls down to zero and up again", func(t *testing.T) {
		rolledBack, err := store.MigrateDownTo(t.Context(), db.URL, 0)
		if err != nil {
			t.Fatalf("MigrateDownTo(0) error = %v, want nil", err)
		}
		// Newest first, the order a rollback has to run in.
		want := slices.Clone(chainVersions)
		slices.Reverse(want)
		if !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(0) = %v, want %v", rolledBack, want)
		}
		if tables := publicTables(t, db.Store); len(tables) != 0 {
			t.Errorf("tables after the rollback = %v, want an empty schema", tables)
		}
		// The tables took their triggers with them. The two functions behind those
		// triggers are the part a rollback has to drop by name, and one left
		// behind fails the next up migration on a duplicate.
		if left := triggerFunctions(t, db.Store); left != 0 {
			t.Errorf("immutability trigger functions after the rollback = %d, want none left", left)
		}

		applied, err := store.Migrate(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if !slices.Equal(applied, chainVersions) {
			t.Errorf("Migrate() = %v, want %v", applied, chainVersions)
		}
		if tables := publicTables(t, db.Store); !slices.Equal(tables, wantTables) {
			t.Errorf("tables after migrating up again = %v, want %v", tables, wantTables)
		}
	})
}

// TestMigrateDownWithoutTheConsoleReaderRole covers the branch of 0003's
// rollback guard the rollbacks above cannot reach: they roll down with
// tally_console_reader in place, while the guard is there for the server where
// someone dropped the role by hand.
//
// Roles are server-wide, so the drop reaches every database of the server. It
// runs in a container of its own for that reason.
func TestMigrateDownWithoutTheConsoleReaderRole(t *testing.T) {
	db := storetest.NewDB(t)

	// The operator's own DROP, which takes the grants of this database with it.
	for _, stmt := range []string{
		"DROP OWNED BY tally_console_reader",
		"DROP ROLE tally_console_reader",
	} {
		if _, err := db.Store.Pool().Exec(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	if _, err := store.MigrateDownTo(t.Context(), db.URL, belowConsoleReaderRole); err != nil {
		t.Fatalf("MigrateDownTo(%d) error = %v, want the rollback to tolerate the role that is gone",
			belowConsoleReaderRole, err)
	}
}

// TestMigrateUpAgainstAConcurrentConsoleRoleCreation covers the race 0003's
// guard names: two chains on the same server reaching that migration together.
// Roles are server-wide while goose's advisory lock is not, so nothing
// serializes them, and the loser has to read the role the winner created as its
// own rather than failing the deployment it is halfway through.
//
// The other session is held uncommitted rather than raced, so the outcome is
// the same on every run. It is what makes the loser's error unique_violation
// and not duplicate_object: CREATE ROLE reports duplicate_object from a catalog
// lookup, which cannot see a role no session has committed yet, so this chain
// walks past it into the unique index over pg_authid.rolname, waits there for
// the other transaction, and fails on the index when it commits.
func TestMigrateUpAgainstAConcurrentConsoleRoleCreation(t *testing.T) {
	db := storetest.NewDB(t)

	if _, err := store.MigrateDownTo(t.Context(), db.URL, belowConsoleReaderRole); err != nil {
		t.Fatalf("MigrateDownTo(%d): %v", belowConsoleReaderRole, err)
	}
	if _, err := db.Store.Pool().Exec(t.Context(), "DROP ROLE tally_console_reader"); err != nil {
		t.Fatalf("dropping the role the run below creates: %v", err)
	}

	// The other chain, on another database of the same server.
	other, err := pgx.Connect(t.Context(), db.NewSiblingDB(t, "concurrent_console_role"))
	if err != nil {
		t.Fatalf("connecting to the sibling database: %v", err)
	}
	defer func() { _ = other.Close(t.Context()) }()

	tx, err := other.Begin(t.Context())
	if err != nil {
		t.Fatalf("opening the other session's transaction: %v", err)
	}
	if _, err := tx.Exec(t.Context(), "CREATE ROLE tally_console_reader NOLOGIN"); err != nil {
		t.Fatalf("creating the role in the other session: %v", err)
	}

	migrated := make(chan error, 1)
	go func() {
		_, err := store.Migrate(t.Context(), db.URL)
		migrated <- err
	}()

	waitForTheBlockedRoleCreation(t, db.Store.Pool(), migrated)

	if err := tx.Commit(t.Context()); err != nil {
		t.Fatalf("committing the other session: %v", err)
	}
	if err := <-migrated; err != nil {
		t.Fatalf("Migrate() error = %v, want the chain to read the role the other session created as its own", err)
	}

	// The grant is the point of the migration, and it runs after the guard, so
	// a swallowed error that left the chain short of it would pass the check
	// above.
	assertConsoleReaderGrants(t, db.Store)
}

// TestMigrateUpWithoutCreateRole is a migrating role hardened down to the
// owner of its database: without CREATEROLE the chain stops at the role
// migration 3 creates, naming the statement to run beforehand, and once someone
// who may has run it the chain applies over the role that is there.
//
// Roles are server-wide, so the drop below reaches every database of the
// server. It runs in a container of its own for that reason.
func TestMigrateUpWithoutCreateRole(t *testing.T) {
	const (
		owner         = "engine_owner"
		ownerPassword = "engine-owner-password"
	)

	db := storetest.NewDB(t)
	for _, stmt := range []string{
		"DROP OWNED BY tally_console_reader",
		"DROP ROLE tally_console_reader",
		"CREATE ROLE " + owner + " LOGIN NOCREATEROLE PASSWORD '" + ownerPassword + "'",
	} {
		if _, err := db.Store.Pool().Exec(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	hardened := db.NewSiblingDB(t, "hardened_engine")
	if _, err := db.Store.Pool().Exec(t.Context(), "ALTER DATABASE hardened_engine OWNER TO "+owner); err != nil {
		t.Fatalf("handing the database to %s: %v", owner, err)
	}
	ownerURL := storetest.URLAs(t, hardened, owner, ownerPassword)

	_, err := store.Migrate(t.Context(), ownerURL)
	if want := "creating the role tally_console_reader: permission denied to create role"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Migrate() error = %v, want it to name %q", err, want)
	}

	// The statement the error names, run by a role that may create roles.
	if _, err := db.Store.Pool().Exec(t.Context(), "CREATE ROLE tally_console_reader NOLOGIN"); err != nil {
		t.Fatalf("creating the role beforehand: %v", err)
	}

	applied, err := store.Migrate(t.Context(), ownerURL)
	if err != nil {
		t.Fatalf("Migrate() error = %v, want the chain to apply over the role made beforehand", err)
	}
	if want := chainVersions[belowConsoleReaderRole:]; !slices.Equal(applied, want) {
		t.Errorf("Migrate() = %v, want %v", applied, want)
	}

	s, err := store.New(t.Context(), ownerURL)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	defer s.Close()
	assertConsoleReaderGrants(t, s)
}

// TestMigrateDownWithoutTheReportingReaderRole is
// TestMigrateDownWithoutTheConsoleReaderRole for the role migration 0004
// creates: a rollback on a server where someone dropped it by hand succeeds.
func TestMigrateDownWithoutTheReportingReaderRole(t *testing.T) {
	db := storetest.NewDB(t)

	for _, stmt := range []string{
		"DROP OWNED BY tally_reporting_reader",
		"DROP ROLE tally_reporting_reader",
	} {
		if _, err := db.Store.Pool().Exec(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	if _, err := store.MigrateDownTo(t.Context(), db.URL, belowReportingReaderRole); err != nil {
		t.Fatalf("MigrateDownTo(%d) error = %v, want the rollback to tolerate the role that is gone",
			belowReportingReaderRole, err)
	}
}

// TestMigrateUpWithoutTheReportingReaderRole covers the guards of the grants of
// 0006 to 0009: on a server where someone dropped tally_reporting_reader
// by hand, the chain still creates the cost snapshot tables, grants them to
// nobody, and applies 0008 without a role to grant the pricing model to.
//
// Roles are server-wide, so the drop reaches every database of the server. It
// runs in a container of its own for that reason.
func TestMigrateUpWithoutTheReportingReaderRole(t *testing.T) {
	db := storetest.NewDB(t)

	if _, err := store.MigrateDownTo(t.Context(), db.URL, belowCostSnapshots); err != nil {
		t.Fatalf("MigrateDownTo(%d): %v", belowCostSnapshots, err)
	}
	for _, stmt := range []string{
		"DROP OWNED BY tally_reporting_reader",
		"DROP ROLE tally_reporting_reader",
	} {
		if _, err := db.Store.Pool().Exec(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	applied, err := store.Migrate(t.Context(), db.URL)
	if err != nil {
		t.Fatalf("Migrate() error = %v, want the grant skipped for the role that is gone", err)
	}
	if want := []int64{6, 7, 8, 9, 10}; !slices.Equal(applied, want) {
		t.Errorf("Migrate() = %v, want %v", applied, want)
	}
	if tables := publicTables(t, db.Store); !slices.Equal(tables, wantTables) {
		t.Errorf("tables = %v, want %v", tables, wantTables)
	}

	// The owner's own privileges are listed as well, so only another grantee
	// is a grant.
	var granted int
	if err := db.Store.Pool().QueryRow(t.Context(),
		`SELECT count(*) FROM information_schema.table_privileges
		 WHERE table_schema = 'public' AND table_name = ANY($1::text[])
		   AND grantee <> current_user`, costSnapshotTables).Scan(&granted); err != nil {
		t.Fatalf("querying information_schema.table_privileges: %v", err)
	}
	if granted != 0 {
		t.Errorf("the cost snapshot tables carry %d grants, want none", granted)
	}
}

// TestMigrateUpAgainstAConcurrentReportingRoleCreation is
// TestMigrateUpAgainstAConcurrentConsoleRoleCreation for the role migration
// 0004 creates: the chain that loses the race reads the role the other one
// created as its own.
func TestMigrateUpAgainstAConcurrentReportingRoleCreation(t *testing.T) {
	db := storetest.NewDB(t)

	if _, err := store.MigrateDownTo(t.Context(), db.URL, belowReportingReaderRole); err != nil {
		t.Fatalf("MigrateDownTo(%d): %v", belowReportingReaderRole, err)
	}
	if _, err := db.Store.Pool().Exec(t.Context(), "DROP ROLE tally_reporting_reader"); err != nil {
		t.Fatalf("dropping the role the run below creates: %v", err)
	}

	other, err := pgx.Connect(t.Context(), db.NewSiblingDB(t, "concurrent_reporting_role"))
	if err != nil {
		t.Fatalf("connecting to the sibling database: %v", err)
	}
	defer func() { _ = other.Close(t.Context()) }()

	tx, err := other.Begin(t.Context())
	if err != nil {
		t.Fatalf("opening the other session's transaction: %v", err)
	}
	if _, err := tx.Exec(t.Context(), "CREATE ROLE tally_reporting_reader NOLOGIN"); err != nil {
		t.Fatalf("creating the role in the other session: %v", err)
	}

	migrated := make(chan error, 1)
	go func() {
		_, err := store.Migrate(t.Context(), db.URL)
		migrated <- err
	}()

	waitForTheBlockedRoleCreation(t, db.Store.Pool(), migrated)

	if err := tx.Commit(t.Context()); err != nil {
		t.Fatalf("committing the other session: %v", err)
	}
	if err := <-migrated; err != nil {
		t.Fatalf("Migrate() error = %v, want the chain to read the role the other session created as its own", err)
	}
	assertReportingReaderGrants(t, db.Store)
}

// TestMigrateUpWithoutCreateRoleForTheReportingReader is
// TestMigrateUpWithoutCreateRole for the role migration 0004 creates: a
// migrating role without CREATEROLE stops there, naming the statement to run
// beforehand, and applies migration 0004 over the role once it is there.
func TestMigrateUpWithoutCreateRoleForTheReportingReader(t *testing.T) {
	const (
		owner         = "engine_owner"
		ownerPassword = "engine-owner-password"
	)

	db := storetest.NewDB(t)
	for _, stmt := range []string{
		"DROP OWNED BY tally_reporting_reader",
		"DROP ROLE tally_reporting_reader",
		"CREATE ROLE " + owner + " LOGIN NOCREATEROLE PASSWORD '" + ownerPassword + "'",
	} {
		if _, err := db.Store.Pool().Exec(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	hardened := db.NewSiblingDB(t, "hardened_reporting_reader")
	if _, err := db.Store.Pool().Exec(t.Context(), "ALTER DATABASE hardened_reporting_reader OWNER TO "+owner); err != nil {
		t.Fatalf("handing the database to %s: %v", owner, err)
	}
	ownerURL := storetest.URLAs(t, hardened, owner, ownerPassword)

	_, err := store.Migrate(t.Context(), ownerURL)
	if want := "creating the role tally_reporting_reader: permission denied to create role"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Migrate() error = %v, want it to name %q", err, want)
	}

	if _, err := db.Store.Pool().Exec(t.Context(), "CREATE ROLE tally_reporting_reader NOLOGIN"); err != nil {
		t.Fatalf("creating the role beforehand: %v", err)
	}

	applied, err := store.Migrate(t.Context(), ownerURL)
	if err != nil {
		t.Fatalf("Migrate() error = %v, want the chain to apply over the role made beforehand", err)
	}
	if want := chainVersions[belowReportingReaderRole:]; !slices.Equal(applied, want) {
		t.Errorf("Migrate() = %v, want %v", applied, want)
	}

	s, err := store.New(t.Context(), ownerURL)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	defer s.Close()
	assertReportingReaderGrants(t, s)
}

// waitForTheBlockedRoleCreation blocks until a backend is waiting for another
// transaction to end, which is where the call under test sits once it reaches
// the unique index the other session already wrote to. done is where that call
// reports its end: a call that ends before it blocks fails the test with its
// error, and so does a wait of 30s.
func waitForTheBlockedRoleCreation(t *testing.T, pool *pgxpool.Pool, done <-chan error) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("the call under test returned %v before it waited on the other session's role", err)
		default:
		}
		var waiting bool
		if err := pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			                WHERE wait_event_type = 'Lock' AND wait_event = 'transactionid')`).Scan(&waiting); err != nil {
			t.Fatalf("reading pg_stat_activity: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no backend waited on the other transaction within 30s, so the call did not reach the role creation")
}

// TestMigrateUpToSnapshotResourcesDuringARun holds migration 0007 to building
// its index before it creates the table that references cost_snapshots: while
// the build waits for a run that writes rated_records, a tick of the release
// still running stores its cost snapshot rather than waiting for the build.
func TestMigrateUpToSnapshotResourcesDuringARun(t *testing.T) {
	db := storetest.NewDB(t)
	if _, err := store.MigrateDownTo(t.Context(), db.URL, belowSnapshotResources); err != nil {
		t.Fatalf("MigrateDownTo(%d): %v", belowSnapshotResources, err)
	}

	// The write transaction of a run, which the index build waits for.
	run, err := db.Store.Pool().Begin(t.Context())
	if err != nil {
		t.Fatalf("opening the run's transaction: %v", err)
	}
	t.Cleanup(func() { _ = run.Rollback(context.WithoutCancel(t.Context())) })
	if _, err := run.Exec(t.Context(), "LOCK TABLE rated_records IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatalf("locking rated_records the way a run's write does: %v", err)
	}

	migrated := make(chan error, 1)
	go func() {
		_, err := store.Migrate(t.Context(), db.URL)
		migrated <- err
	}()
	waitForTheBlockedIndexBuild(t, db.Store, migrated)

	tick, err := db.Store.Pool().Begin(t.Context())
	if err != nil {
		t.Fatalf("opening the tick's transaction: %v", err)
	}
	if _, err := tick.Exec(t.Context(), "SET LOCAL lock_timeout = '2s'"); err != nil {
		t.Fatalf("bounding the tick's wait: %v", err)
	}
	if _, err := tick.Exec(t.Context(),
		`INSERT INTO cost_snapshots (period_from, as_of, pricing_version)
		 VALUES ('2026-06-01T00:00:00Z', '2026-06-15T10:00:00Z', '2026-06')`); err != nil {
		t.Errorf("storing a cost snapshot while migration 7 waits for a run: %v, want it stored", err)
	}
	if err := tick.Rollback(t.Context()); err != nil {
		t.Fatalf("ending the tick's transaction: %v", err)
	}

	if err := run.Rollback(t.Context()); err != nil {
		t.Fatalf("ending the run's transaction: %v", err)
	}
	select {
	case err := <-migrated:
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil once the run ended", err)
		}
	case <-time.After(raceTimeout):
		t.Fatal("Migrate() did not return after the run ended")
	}
}

// waitForTheBlockedIndexBuild returns once the build of idx_rated_usage_record
// waits on a lock. A migration that returned instead fails the test with its
// error, and so does a wait of raceTimeout.
func waitForTheBlockedIndexBuild(t *testing.T, s *store.Store, done <-chan error) {
	t.Helper()

	deadline := time.Now().Add(raceTimeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("the migration returned %v before it waited on the run", err)
		default:
		}
		var blocked int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND query LIKE '%CREATE INDEX idx_rated_usage_record%'`).Scan(&blocked); err != nil {
			t.Fatalf("querying pg_stat_activity: %v", err)
		}
		if blocked > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the build of idx_rated_usage_record never waited on the run")
}

func TestMigrationStatus(t *testing.T) {
	db := storetest.NewDB(t)

	t.Run("reports the chain of an untouched database as pending", func(t *testing.T) {
		status, err := store.MigrationStatus(t.Context(), db.NewSiblingDB(t, "status_pending"))
		if err != nil {
			t.Fatalf("MigrationStatus() error = %v, want nil", err)
		}
		want := chainStatus(false)
		if !slices.Equal(status, want) {
			t.Errorf("MigrationStatus() = %v, want %v", status, want)
		}
	})

	t.Run("reports the chain of a migrated database as applied", func(t *testing.T) {
		status, err := store.MigrationStatus(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("MigrationStatus() error = %v, want nil", err)
		}
		want := chainStatus(true)
		if !slices.Equal(status, want) {
			t.Errorf("MigrationStatus() = %v, want %v", status, want)
		}
	})
}

// TestImmutabilityTriggers is D8 at the level it is decided on: a finalized run
// and its records are held immutable by the database, so a bug in the engine
// cannot rewrite what has already left for an ERP.
func TestImmutabilityTriggers(t *testing.T) {
	db := storetest.NewDB(t)
	runID := seedRun(t, db.Store)
	live := seedRecords(t, db.Store, runID, "live")

	t.Run("the records of a completed run can still be changed", func(t *testing.T) {
		for _, row := range live.guarded() {
			if _, err := db.Store.Pool().Exec(t.Context(), row.update, row.id); err != nil {
				t.Errorf("updating %s while the run is completed: %v, want it to go through", row.table, err)
			}
		}

		// A set of its own, because a deleted row cannot serve the finalized half
		// below and the point here is that the delete reaches the row at all.
		doomed := seedRecords(t, db.Store, runID, "doomed")
		for _, row := range doomed.guarded() {
			if _, err := db.Store.Pool().Exec(t.Context(), row.deleteRow(), row.id); err != nil {
				t.Errorf("deleting from %s while the run is completed: %v, want it to go through", row.table, err)
			}
		}
	})

	t.Run("a completed run can be finalized", func(t *testing.T) {
		// The one update the runs trigger leaves open: it reads a row whose status
		// is still 'completed', which is what the WHEN guard tests.
		if _, err := db.Store.Pool().Exec(t.Context(),
			`UPDATE runs SET status = 'finalized', completed_at = now() WHERE id = $1`,
			runID); err != nil {
			t.Fatalf("finalizing the run: %v, want the transition into 'finalized' to go through", err)
		}
	})

	t.Run("the records of a finalized run are immutable", func(t *testing.T) {
		for _, row := range live.guarded() {
			assertRefused(t, db.Store, "updating "+row.table, row.update, row.id,
				"records of finalized run", "are immutable")
			assertRefused(t, db.Store, "deleting from "+row.table, row.deleteRow(), row.id,
				"records of finalized run", "are immutable")
		}
	})

	t.Run("no record can be added to a finalized run", func(t *testing.T) {
		// What a run bills is the sum over its records, so a row appended after
		// finalization moves that sum exactly as a changed row would.
		for _, row := range live.guarded() {
			assertRefused(t, db.Store, "inserting into "+row.table, row.insert, runID,
				"records of finalized run", "are immutable")
		}
	})

	t.Run("no record can be moved into a finalized run", func(t *testing.T) {
		// A run of the next month, so that the record starts out under a run the
		// trigger lets it be written to. One regular run per period is in flight
		// at a time, which is why this one does not meter March again.
		var nextMonth string
		if err := db.Store.Pool().QueryRow(t.Context(),
			`INSERT INTO runs (period_from, period_to, status)
			 VALUES ($1, $2, 'completed')
			 RETURNING id`, periodTo, periodTo.AddDate(0, 1, 0)).Scan(&nextMonth); err != nil {
			t.Fatalf("seeding the run of the next month: %v", err)
		}
		moved := seedRecords(t, db.Store, nextMonth, "next-month")

		assertRefused(t, db.Store, "moving a usage record into the finalized run",
			`UPDATE usage_records SET run_id = (SELECT id FROM runs WHERE status = 'finalized')
			 WHERE id = $1`, moved.usage,
			"records of finalized run", "are immutable")
	})

	t.Run("a finalized run is immutable itself", func(t *testing.T) {
		assertRefused(t, db.Store, "updating the run",
			`UPDATE runs SET status = 'superseded' WHERE id = $1`, runID,
			"is finalized and immutable")
		assertRefused(t, db.Store, "deleting the run",
			`DELETE FROM runs WHERE id = $1`, runID,
			"is finalized and immutable")
	})
}

// raceTimeout bounds both halves of the race below: how long the concurrent
// write is given to reach the lock, and how long it is given to come back once
// the finalize has committed. It is generous because both are decided by a
// container's scheduler, and neither takes anywhere near it when the trigger
// works.
const raceTimeout = 30 * time.Second

// insertUsageRecord writes one usage record for the run it is passed. It is a
// constant because waitForBlockedWrite finds the statement in pg_stat_activity
// by the words it opens with.
const insertUsageRecord = `INSERT INTO usage_records (run_id, cloud, platform, resource_type,
	                                   resource_id, project_id, state, from_ts, to_ts, seconds, usage)
	 VALUES ($1, 'os-prod-eu1', 'openstack', 'instance', 'instance-racing', 'project-racing',
	         'active', $2, $3, 86400, '{}')`

// TestFinalizeDuringARecordWrite is the race the record trigger's lock exists
// for: a finalize that commits between the trigger's read of the run and the
// write it guards. The trigger locks the run without filtering on its status,
// because a status filter is applied below the lock and would drop the row that
// matters here — one this transaction still sees as 'completed' — before
// anything is locked, leaving the finalize free to commit underneath it.
func TestFinalizeDuringARecordWrite(t *testing.T) {
	db := storetest.NewDB(t)
	runID := seedRun(t, db.Store)
	pool := db.Store.Pool()

	// The finalize, held open. Every other transaction reads the run as
	// 'completed' until this one commits.
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("beginning the finalizing transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(),
		`UPDATE runs SET status = 'finalized', completed_at = now() WHERE id = $1`, runID); err != nil {
		t.Fatalf("finalizing the run: %v", err)
	}

	// The record written into that run meanwhile, on a connection of its own.
	written := make(chan error, 1)
	go func() {
		_, err := pool.Exec(t.Context(), insertUsageRecord, runID, periodFrom, periodFrom.Add(24*time.Hour))
		written <- err
	}()
	waitForBlockedWrite(t, db.Store, written)

	if err := tx.Commit(t.Context()); err != nil {
		t.Fatalf("committing the finalize: %v", err)
	}

	select {
	case err := <-written:
		if err == nil {
			t.Fatal("the record was written into the run the finalize closed, want the trigger to refuse it")
		}
		for _, fragment := range []string{"records of finalized run", "are immutable"} {
			if !strings.Contains(err.Error(), fragment) {
				t.Errorf("the write was refused with %q, want the trigger's %q", err, fragment)
			}
		}
	case <-time.After(raceTimeout):
		t.Fatal("the write never came back after the finalize committed")
	}
}

// waitForBlockedWrite returns once the concurrent write is waiting on a lock,
// which is where the trigger's FOR SHARE puts it while the finalize is still
// open. A write that came back instead was let through against a snapshot the
// finalize had already moved past, which is the bug this guards.
func waitForBlockedWrite(t *testing.T, s *store.Store, written <-chan error) {
	t.Helper()

	deadline := time.Now().Add(raceTimeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-written:
			t.Fatalf("the write returned %v while the finalize was still open, want it held by the trigger's lock", err)
		default:
		}

		var blocked int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND query LIKE 'INSERT INTO usage_records%'`).Scan(&blocked); err != nil {
			t.Fatalf("querying pg_stat_activity: %v", err)
		}
		if blocked > 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the write never reached the lock while the finalize was open")
}

// chainStatus is the status of the whole chain with every migration in the same
// applied state.
func chainStatus(applied bool) []store.MigrationState {
	states := make([]store.MigrationState, 0, len(chainVersions))
	for _, version := range chainVersions {
		states = append(states, store.MigrationState{Version: version, Applied: applied})
	}
	return states
}

// publicTables is every table of the database s is opened on, sorted. Goose's
// bookkeeping table is left out: it belongs to the migrator rather than to the
// schema, and it outlives a rollback to zero.
func publicTables(t *testing.T, s *store.Store) []string {
	t.Helper()

	rows, err := s.Pool().Query(t.Context(),
		`SELECT table_name FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_type = 'BASE TABLE'
		   AND table_name <> 'goose_db_version_engine'
		 ORDER BY table_name`)
	if err != nil {
		t.Fatalf("querying information_schema.tables: %v", err)
	}
	defer rows.Close()

	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			t.Fatalf("scanning a table name: %v", err)
		}
		tables = append(tables, table)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the table names: %v", err)
	}
	return tables
}

// indexExists says whether the database s is opened on carries an index of
// that name in the public schema.
func indexExists(t *testing.T, s *store.Store, name string) bool {
	t.Helper()

	var exists bool
	if err := s.Pool().QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1)`,
		name).Scan(&exists); err != nil {
		t.Fatalf("querying pg_indexes: %v", err)
	}
	return exists
}

// columnExists says whether a table of the public schema carries a column of
// that name.
func columnExists(t *testing.T, s *store.Store, table, column string) bool {
	t.Helper()

	var exists bool
	if err := s.Pool().QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		                WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2)`,
		table, column).Scan(&exists); err != nil {
		t.Fatalf("querying information_schema.columns: %v", err)
	}
	return exists
}

// applicationsOf is the application of every row one run holds in a table. The
// table name is interpolated because it is one of applicationTables, and no
// placeholder stands for an identifier.
func applicationsOf(t *testing.T, s *store.Store, table, runID string) []string {
	t.Helper()

	rows, err := s.Pool().Query(t.Context(), "SELECT application FROM "+table+" WHERE run_id = $1", runID)
	if err != nil {
		t.Fatalf("reading the applications of %s: %v", table, err)
	}
	applications, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("reading the applications of %s: %v", table, err)
	}
	return applications
}

// assertConsoleReaderGrants checks that tally_console_reader may read every
// table migration 0003 grants it.
func assertConsoleReaderGrants(t *testing.T, s *store.Store) {
	t.Helper()

	for _, table := range consoleReaderTables {
		if !consoleReaderMay(t, s, table, "SELECT") {
			t.Errorf("tally_console_reader holds no SELECT on %s, want every table of the chain granted", table)
		}
	}
}

// consoleReaderMay reports whether tally_console_reader holds any of the
// comma-separated privileges on table.
func consoleReaderMay(t *testing.T, s *store.Store, table, privileges string) bool {
	t.Helper()

	return roleMay(t, s, store.ConsoleReaderRole, table, privileges)
}

// assertReportingReaderGrants checks that tally_reporting_reader may read every
// table migrations 0004 and 0006 to 0009 grant it.
func assertReportingReaderGrants(t *testing.T, s *store.Store) {
	t.Helper()

	for _, table := range reportingReaderTables {
		if !roleMay(t, s, store.ReportingReaderRole, table, "SELECT") {
			t.Errorf("tally_reporting_reader holds no SELECT on %s, want it granted", table)
		}
	}
}

// roleMay reports whether role holds any of the comma-separated privileges on
// table.
func roleMay(t *testing.T, s *store.Store, role, table, privileges string) bool {
	t.Helper()

	var held bool
	if err := s.Pool().QueryRow(t.Context(),
		`SELECT has_table_privilege($1::text, $2::text, $3::text)`,
		role, table, privileges).Scan(&held); err != nil {
		t.Fatalf("reading the privileges of %s on %s: %v", role, table, err)
	}
	return held
}

// triggerFunctions counts the two functions the immutability triggers run.
func triggerFunctions(t *testing.T, s *store.Store) int {
	t.Helper()

	var found int
	if err := s.Pool().QueryRow(t.Context(),
		`SELECT count(*) FROM pg_proc
		 WHERE proname IN ('forbid_finalized_mutation', 'forbid_finalized_run_mutation')`).
		Scan(&found); err != nil {
		t.Fatalf("querying pg_proc: %v", err)
	}
	return found
}

// seedRun writes the billing period and the completed run that every record
// below hangs off, and returns the run's id.
func seedRun(t *testing.T, s *store.Store) string {
	t.Helper()

	if _, err := s.Pool().Exec(t.Context(),
		`INSERT INTO billing_periods (period_from, period_to) VALUES ($1, $2)`,
		periodFrom, periodTo); err != nil {
		t.Fatalf("seeding the billing period: %v", err)
	}

	var runID string
	if err := s.Pool().QueryRow(t.Context(),
		`INSERT INTO runs (period_from, period_to, status)
		 VALUES ($1, $2, 'completed')
		 RETURNING id`, periodFrom, periodTo).Scan(&runID); err != nil {
		t.Fatalf("seeding the completed run: %v", err)
	}
	return runID
}

// records holds one seeded row per table the record trigger guards.
type records struct {
	usage      string
	rated      string
	statement  string
	delta      string
	adjustment string
}

// seedRecords writes one row into each of the five tables the record trigger
// guards, all of them belonging to runID. The tag keeps two sets of the same run
// apart: project_statements holds at most one row per (run_id, project_id), so a
// second set needs a project of its own.
func seedRecords(t *testing.T, s *store.Store, runID, tag string) records {
	t.Helper()

	ctx := t.Context()
	pool := s.Pool()
	project := "project-" + tag
	resource := "instance-" + tag

	var seeded records
	if err := pool.QueryRow(ctx,
		`INSERT INTO usage_records (run_id, cloud, platform, resource_type,
		                            resource_id, project_id, state, from_ts,
		                            to_ts, seconds, usage)
		 VALUES ($1, 'os-prod-eu1', 'openstack', 'instance', $2, $3, 'active',
		         $4, $5, 86400, '{"minutes": 1440, "count": 1}')
		 RETURNING id`,
		runID, resource, project, periodFrom, periodFrom.Add(24*time.Hour),
	).Scan(&seeded.usage); err != nil {
		t.Fatalf("seeding the %s usage record: %v", tag, err)
	}

	if err := pool.QueryRow(ctx,
		`INSERT INTO rated_records (run_id, usage_record_id, dimension, amount, currency)
		 VALUES ($1, $2, 'minutes', 12.00, 'EUR')
		 RETURNING id`, runID, seeded.usage).Scan(&seeded.rated); err != nil {
		t.Fatalf("seeding the %s rated record: %v", tag, err)
	}

	if err := pool.QueryRow(ctx,
		`INSERT INTO project_statements (run_id, project_id, document, total, currency)
		 VALUES ($1, $2, '{}', 12.00, 'EUR')
		 RETURNING id`, runID, project).Scan(&seeded.statement); err != nil {
		t.Fatalf("seeding the %s project statement: %v", tag, err)
	}

	// A delta belongs to the correction run that produced it and names the run it
	// corrects. Both are this run here: a run correcting itself is nothing the
	// engine writes, but the column pair the trigger reads is the same either way.
	if err := pool.QueryRow(ctx,
		`INSERT INTO correction_deltas (run_id, corrects_run_id, cloud, platform,
		                                resource_type, resource_id, project_id,
		                                dimension, old_amount, new_amount, delta,
		                                currency)
		 VALUES ($1, $1, 'os-prod-eu1', 'openstack', 'instance', $2, $3,
		         'minutes', 10.00, 12.00, 2.00, 'EUR')
		 RETURNING id`, runID, resource, project).Scan(&seeded.delta); err != nil {
		t.Fatalf("seeding the %s correction delta: %v", tag, err)
	}

	// The relation an adjustment came from lives in the reporting database, so
	// relation_id is provenance rather than a foreign key and any id serves here.
	if err := pool.QueryRow(ctx,
		`INSERT INTO adjustment_records (run_id, project_id, relation_id, relation_type,
		                                 relation_target, type, scope, rate, base,
		                                 amount, currency)
		 VALUES ($1, $2, gen_random_uuid(), 'managed_by', $3, 'discount', 'all',
		         0.150000, 12.00, -1.80, 'EUR')
		 RETURNING id`, runID, project, "partner-"+tag).Scan(&seeded.adjustment); err != nil {
		t.Fatalf("seeding the %s adjustment record: %v", tag, err)
	}
	return seeded
}

// guardedRow is one seeded row of a table the record trigger guards, with the
// statements that change it. update and deleteRow take the row's id, insert
// takes the id of the run the new row would belong to.
type guardedRow struct {
	table  string
	id     string
	update string
	insert string
}

// deleteRow removes the row again, which the trigger guards just like the
// update.
func (g guardedRow) deleteRow() string {
	return "DELETE FROM " + g.table + " WHERE id = $1"
}

// guarded is the seeded set as the five rows the tests work through.
// rated_records comes first because its foreign key points at usage_records:
// deleting the set in this order is the only order that works.
func (r records) guarded() []guardedRow {
	return []guardedRow{
		{
			table: "rated_records", id: r.rated,
			update: `UPDATE rated_records SET amount = amount + 1 WHERE id = $1`,
			insert: `INSERT INTO rated_records (run_id, usage_record_id, dimension, amount, currency)
			         VALUES ($1, (SELECT id FROM usage_records WHERE run_id = $1 LIMIT 1),
			                 'minutes', 4200.00, 'EUR')`,
		},
		{
			table: "usage_records", id: r.usage,
			update: `UPDATE usage_records SET seconds = seconds + 1 WHERE id = $1`,
			insert: `INSERT INTO usage_records (run_id, cloud, platform, resource_type, resource_id,
			                                   project_id, state, from_ts, to_ts, seconds, usage)
			         VALUES ($1, 'os-prod-eu1', 'openstack', 'instance', 'instance-added',
			                 'project-added', 'active', '2026-03-02Z', '2026-03-03Z', 86400, '{}')`,
		},
		{
			table: "project_statements", id: r.statement,
			update: `UPDATE project_statements SET total = total + 1 WHERE id = $1`,
			insert: `INSERT INTO project_statements (run_id, project_id, document, total, currency)
			         VALUES ($1, 'project-added', '{}', 4200.00, 'EUR')`,
		},
		{
			table: "correction_deltas", id: r.delta,
			update: `UPDATE correction_deltas SET delta = delta + 1 WHERE id = $1`,
			insert: `INSERT INTO correction_deltas (run_id, corrects_run_id, cloud, platform,
			                                       resource_type, resource_id, project_id,
			                                       dimension, old_amount, new_amount, delta, currency)
			         VALUES ($1, $1, 'os-prod-eu1', 'openstack', 'instance', 'instance-added',
			                 'project-added', 'minutes', 10.00, 4210.00, 4200.00, 'EUR')`,
		},
		{
			table: "adjustment_records", id: r.adjustment,
			update: `UPDATE adjustment_records SET amount = amount + 1 WHERE id = $1`,
			insert: `INSERT INTO adjustment_records (run_id, project_id, relation_id, relation_type,
			                                        relation_target, type, scope, rate, base,
			                                        amount, currency)
			         VALUES ($1, 'project-added', gen_random_uuid(), 'managed_by', 'partner-added',
			                 'discount', 'all', 0.150000, 4200.00, -630.00, 'EUR')`,
		},
	}
}

// assertRefused runs a statement a trigger has to refuse and checks that the
// refusal is that trigger's own. The fragments matter: a statement that fails
// for some other reason, a foreign key or a typo, would pass a bare "an error
// came back" and prove nothing about immutability.
func assertRefused(t *testing.T, s *store.Store, what, statement, id string, fragments ...string) {
	t.Helper()

	if _, err := s.Pool().Exec(t.Context(), statement, id); err != nil {
		for _, fragment := range fragments {
			if !strings.Contains(err.Error(), fragment) {
				t.Errorf("%s was refused with %q, want the trigger's %q", what, err, fragment)
			}
		}
		return
	}
	t.Errorf("%s went through, want the trigger to refuse it", what)
}
