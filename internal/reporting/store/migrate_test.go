package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
	reportingmigrations "github.com/b42labs/tally/migrations/reporting"
)

// chainVersions is every version of the embedded migration chain, oldest first.
// The chain is numbered sequentially from 1, so its highest version names the
// whole of it; a gap in the numbering fails the tests below.
var chainVersions = func() []int64 {
	versions := make([]int64, 0, reportingmigrations.Version)
	for version := int64(1); version <= reportingmigrations.Version; version++ {
		versions = append(versions, version)
	}
	return versions
}()

// afterInit is every version the chain adds on top of the schema 0001 creates,
// oldest first. It is derived rather than spelled out so that adding a migration
// does not need the rollback tests below rewritten.
var afterInit = chainVersions[1:]

// aboveNine is every version the chain carries above 9, oldest first. Four of
// the assertions below roll down to 9 to put migration 0010's constraints back
// in play, and every version above it comes down and goes back up with them, so
// they name the tail this way for the reason afterInit is derived.
var aboveNine = chainVersions[9:]

// newestFirst is versions in the order a rollback reports them, which is the
// reverse of the order they were applied in.
func newestFirst(versions []int64) []int64 {
	reversed := slices.Clone(versions)
	slices.Reverse(reversed)
	return reversed
}

// wantTables is every table migration 0001 creates, sorted.
var wantTables = []string{
	"api_tokens",
	"audit_log",
	"current_resources",
	"events",
	"ingest_credentials",
	"project_relations",
	"projects",
	"rejected_events",
	"resource_types",
	"sync_runs",
}

// wantResourceTypes is the registry the chain seeds: the size schema of every
// OpenStack type, keyed by "platform/resource_type". Migration 0002 carries the
// first four, 0006 the load balancer, 0013 the volume snapshot and the volume
// backup, 0019 the share, 0021 the bare-metal server, and 0022 the bucket.
var wantResourceTypes = map[string]string{
	"openstack/instance": `{
		"type": "object",
		"required": ["vcpus", "ram_gb", "disk_gb", "flavor"],
		"properties": {"vcpus": {"type": "integer", "minimum": 1},
		               "ram_gb": {"type": "number", "exclusiveMinimum": 0},
		               "disk_gb": {"type": "number", "minimum": 0},
		               "flavor": {"type": "string"}},
		"additionalProperties": true
	}`,
	"openstack/volume": `{
		"type": "object",
		"required": ["size_gb", "type"],
		"properties": {"size_gb": {"type": "number", "exclusiveMinimum": 0},
		               "type": {"type": "string"}},
		"additionalProperties": true
	}`,
	"openstack/floating_ip": `{
		"type": "object",
		"required": ["ip_version"],
		"properties": {"ip_version": {"enum": [4, 6]}},
		"additionalProperties": true
	}`,
	"openstack/image": `{
		"type": "object",
		"required": ["size_gb"],
		"properties": {"size_gb": {"type": "number", "minimum": 0}},
		"additionalProperties": true
	}`,
	// The seed marker is what the rollback of 0006 names its own row by, so it is
	// part of the document the migration has to write.
	"openstack/loadbalancer": `{
		"type": "object",
		"required": ["listeners", "pools"],
		"properties": {"listeners": {"type": "integer", "minimum": 0},
		               "pools": {"type": "integer", "minimum": 0}},
		"additionalProperties": true,
		"x-tally-seed": 6
	}`,
	"openstack/volume_snapshot": `{
		"type": "object",
		"required": ["size_gb"],
		"properties": {"size_gb": {"type": "number", "exclusiveMinimum": 0}},
		"additionalProperties": true,
		"x-tally-seed": 13
	}`,
	"openstack/volume_backup": `{
		"type": "object",
		"required": ["size_gb", "type"],
		"properties": {"size_gb": {"type": "number", "exclusiveMinimum": 0},
		               "type": {"enum": ["full", "incremental"]}},
		"additionalProperties": true,
		"x-tally-seed": 13
	}`,
	"openstack/share": `{
		"type": "object",
		"required": ["size_gb"],
		"properties": {"size_gb": {"type": "number", "exclusiveMinimum": 0},
		               "type": {"type": "string"}},
		"additionalProperties": true,
		"x-tally-seed": 19
	}`,
	"openstack/baremetal_server": `{
		"type": "object",
		"required": ["type"],
		"properties": {"type": {"type": "string", "minLength": 1}},
		"additionalProperties": true,
		"x-tally-seed": 21
	}`,
	"openstack/bucket": `{
		"type": "object",
		"required": ["size_gb"],
		"properties": {"size_gb": {"type": "number", "minimum": 0}},
		"additionalProperties": true,
		"x-tally-seed": 22
	}`,
}

// The SQLSTATEs and the constraint name the cases around migration 0010 read
// their outcome off: a write the projection's rule refuses, and a lock the
// bounded ALTER gave up on rather than queue for. A foreign key violation is
// what the case around migration 0015 reads.
const (
	checkViolation       = "23514"
	foreignKeyViolation  = "23503"
	lockNotAvailable     = "55P03"
	projectionVirtualKey = "current_resources_virtual_key"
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

		s, err := store.New(t.Context(), fresh, 2)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		rows, err := s.Pool().Query(t.Context(),
			`SELECT table_name FROM information_schema.tables
			 WHERE table_schema = 'public' AND table_name = ANY($1)
			 ORDER BY table_name`, wantTables)
		if err != nil {
			t.Fatalf("querying information_schema.tables: %v", err)
		}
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
		if !slices.Equal(tables, wantTables) {
			t.Errorf("tables = %v, want %v", tables, wantTables)
		}

		var hypertables int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM timescaledb_information.hypertables
			 WHERE hypertable_name = 'events'`).Scan(&hypertables); err != nil {
			t.Fatalf("querying timescaledb_information.hypertables: %v", err)
		}
		if hypertables != 1 {
			t.Errorf("hypertables named events = %d, want 1", hypertables)
		}

		var compressionJobs int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM timescaledb_information.jobs
			 WHERE hypertable_name = 'events' AND proc_name = 'policy_compression'`).Scan(&compressionJobs); err != nil {
			t.Fatalf("querying timescaledb_information.jobs: %v", err)
		}
		if compressionJobs != 1 {
			t.Errorf("compression policy jobs for events = %d, want 1", compressionJobs)
		}

		assertSeededResourceTypes(t, s)

		// The role the metering engine reads through, without a login of its
		// own: deployments grant membership in it to the role that connects.
		var canLogin bool
		err = s.Pool().QueryRow(t.Context(),
			`SELECT rolcanlogin FROM pg_roles WHERE rolname = 'tally_engine_reader'`).Scan(&canLogin)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			t.Error("the chain left no role tally_engine_reader, so the engine has nothing to read the reporting database through")
		case err != nil:
			t.Fatalf("querying pg_roles: %v", err)
		case canLogin:
			t.Error("tally_engine_reader may log in, so the group role the grants hang on is an account of its own, whose password would have to live in the migration rather than in the deployment")
		}
	})

	t.Run("a second run applies nothing", func(t *testing.T) {
		applied, err := store.Migrate(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if len(applied) != 0 {
			t.Errorf("Migrate() = %v, want no applied versions", applied)
		}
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
		if eventsTableExists(t, db) {
			t.Error("the events table survived the down migration")
		}

		if _, err := store.Migrate(t.Context(), db.URL); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if !eventsTableExists(t, db) {
			t.Error("the events table is missing after migrating up again")
		}
		assertSeededResourceTypes(t, db.Store)
	})

	t.Run("the fleet index reaches a row written before the state bound", func(t *testing.T) {
		// The operator ran the chain up to 0004, whose only index over state was
		// idx_current_resources_type, and a collector reported a state long enough
		// to fit next to a short resource_type there. 0005 puts platform and cloud
		// in front of the same value, so the tuple no longer fits and the build
		// aborts on that one row, leaving an INVALID index behind and the upgrade
		// stuck. The lengths below are picked so the row is over the limit of the
		// new index and well under the limit of the old one, and the values are
		// incompressible because a btree compresses an attribute before it
		// measures the tuple: a repeated character fits where a real state of the
		// same length does not.
		legacy := db.NewSiblingDB(t, "migrate_long_state")
		if _, err := store.Migrate(t.Context(), legacy); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if _, err := store.MigrateDownTo(t.Context(), legacy, 4); err != nil {
			t.Fatalf("MigrateDownTo(4) error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), legacy, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()
		if _, err := s.Pool().Exec(t.Context(),
			`INSERT INTO current_resources
			   (cloud, platform, resource_type, resource_id, project_id, state,
			    last_event_type, last_event_at)
			 VALUES ($1, $2, 'instance', 'r-1', 'p-1', $3,
			         'compute.instance.create.end', now())`,
			noise(250), noise(250), noise(2300)); err != nil {
			t.Fatalf("writing the row the old schema accepted: %v", err)
		}

		applied, err := store.Migrate(t.Context(), legacy)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		// Everything the chain carries above the 4 it was rolled down to, derived
		// so that a later migration does not need this scenario rewritten.
		if want := chainVersions[4:]; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}

		var length int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT octet_length(state) FROM current_resources WHERE resource_id = 'r-1'`).Scan(&length); err != nil {
			t.Fatalf("reading the repaired state: %v", err)
		}
		if length > 512 {
			t.Errorf("state = %d bytes, want the 512 the code bounds it to at most", length)
		}
	})

	t.Run("a rollback repeats after one that dropped without recording", func(t *testing.T) {
		// The index migrations run outside a transaction in both directions, so a
		// rollback that dies after dropping the index and before goose deletes the
		// version row leaves the index gone with the migration still recorded as
		// applied: migrating up is then a no-op and the index never comes back.
		// Running the rollback again is the operator's repair, and it only works
		// if the drops tolerate the index they already dropped.
		interrupted := db.NewSiblingDB(t, "migrate_interrupted")
		if _, err := store.Migrate(t.Context(), interrupted); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), interrupted, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()
		for _, index := range []string{
			"idx_events_cloud_project",
			"idx_rejected_events_received",
			"idx_events_received",
		} {
			if _, err := s.Pool().Exec(t.Context(), "DROP INDEX "+index); err != nil {
				t.Fatalf("dropping %s the way an interrupted rollback leaves it: %v", index, err)
			}
		}

		rolledBack, err := store.MigrateDownTo(t.Context(), interrupted, 0)
		if err != nil {
			t.Fatalf("MigrateDownTo(0) error = %v, want nil", err)
		}
		// Newest first, the order a rollback has to run in.
		want := slices.Clone(chainVersions)
		slices.Reverse(want)
		if !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(0) = %v, want %v", rolledBack, want)
		}
	})

	t.Run("the stats index migration repeats after one that built without recording", func(t *testing.T) {
		// 0007 swaps one index for another and runs outside a transaction, so
		// neither direction is atomic: goose records the migration only once both
		// statements have gone through. A concurrent drop waits for every
		// transaction that can still see the index, and current_resources is
		// written from inside the ingest transaction, so a lock_timeout or a lost
		// connection between the build and the drop is ordinary. What that leaves
		// is the index built and the version unrecorded, in either direction. The
		// rerun is the operator's only repair, and it only works if the build
		// tolerates the index a previous run already left behind.
		half := db.NewSiblingDB(t, "migrate_half_built")
		if _, err := store.Migrate(t.Context(), half); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), half, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		// A rollback that built the fleet index back and died before recording it.
		if _, err := s.Pool().Exec(t.Context(),
			`CREATE INDEX idx_current_resources_fleet
			     ON current_resources (platform, cloud, resource_type, state)`); err != nil {
			t.Fatalf("building the index an interrupted rollback leaves: %v", err)
		}
		if _, err := store.MigrateDownTo(t.Context(), half, 6); err != nil {
			t.Fatalf("MigrateDownTo(6) error = %v, want nil", err)
		}
		if !indexExists(t, s, "idx_current_resources_fleet") {
			t.Error("the fleet index is missing after the rollback")
		}
		if indexExists(t, s, "idx_current_resources_stats") {
			t.Error("the stats index survived the rollback")
		}

		// An upgrade that built the stats index and died before dropping the one
		// it makes redundant.
		if _, err := s.Pool().Exec(t.Context(),
			`CREATE INDEX idx_current_resources_stats
			     ON current_resources (platform, cloud, resource_type, state, project_id)`); err != nil {
			t.Fatalf("building the index an interrupted upgrade leaves: %v", err)
		}
		if _, err := store.Migrate(t.Context(), half); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if !indexExists(t, s, "idx_current_resources_stats") {
			t.Error("the stats index is missing after the repeated upgrade")
		}
		if indexExists(t, s, "idx_current_resources_fleet") {
			t.Error("the fleet index survived the repeated upgrade")
		}
	})

	t.Run("the late-event index comes and goes with 0009", func(t *testing.T) {
		// The index 0001 left out until something read received_at, which
		// detect-late is. A sibling of its own is what makes the step visible in
		// both directions: the database the other cases share carries the whole
		// chain, so the index is there before and after whatever they do.
		received := db.NewSiblingDB(t, "migrate_received_index")
		if _, err := store.Migrate(t.Context(), received); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), received, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		if !indexExists(t, s, "idx_events_received") {
			t.Fatal("the late-event index is missing after the chain")
		}

		if _, err := store.MigrateDownTo(t.Context(), received, 8); err != nil {
			t.Fatalf("MigrateDownTo(8) error = %v, want nil", err)
		}
		if indexExists(t, s, "idx_events_received") {
			t.Error("the late-event index survived the rollback to 8")
		}

		if _, err := store.Migrate(t.Context(), received); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if !indexExists(t, s, "idx_events_received") {
			t.Error("the late-event index is missing after the repeated upgrade")
		}
	})

	t.Run("the size names table comes and goes with 0012", func(t *testing.T) {
		named := db.NewSiblingDB(t, "migrate_size_names")
		if _, err := store.Migrate(t.Context(), named); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), named, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		if !tableExists(t, s, "size_names") {
			t.Fatal("the size names table is missing after the chain")
		}
		// The key is what makes one cloud's name for a value unique, and its
		// columns lead with the pair the ingest pipeline reads by.
		want := []string{"cloud", "resource_type", "member", "value"}
		if got := primaryKey(t, s, "size_names"); !slices.Equal(got, want) {
			t.Errorf("primary key of size_names = %v, want %v", got, want)
		}

		rolledBack, err := store.MigrateDownTo(t.Context(), named, 11)
		if err != nil {
			t.Fatalf("MigrateDownTo(11) error = %v, want nil", err)
		}
		if want := []int64{22, 21, 20, 19, 18, 17, 16, 15, 14, 13, 12}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(11) = %v, want %v", rolledBack, want)
		}
		if tableExists(t, s, "size_names") {
			t.Error("the size names table survived the rollback to 11")
		}

		if _, err := store.Migrate(t.Context(), named); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if !tableExists(t, s, "size_names") {
			t.Error("the size names table is missing after the repeated upgrade")
		}
	})

	t.Run("a rollback repeats after one that dropped the size names by hand", func(t *testing.T) {
		// A table an operator already dropped must not leave version 12 recorded
		// as applied, which only an edit of goose_db_version would undo.
		dropped := db.NewSiblingDB(t, "migrate_size_names_dropped")
		if _, err := store.Migrate(t.Context(), dropped); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), dropped, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()
		if _, err := s.Pool().Exec(t.Context(), "DROP TABLE size_names"); err != nil {
			t.Fatalf("dropping size_names the way an operator leaves it: %v", err)
		}

		rolledBack, err := store.MigrateDownTo(t.Context(), dropped, 11)
		if err != nil {
			t.Fatalf("MigrateDownTo(11) error = %v, want the rollback to tolerate the table that is gone", err)
		}
		if want := []int64{22, 21, 20, 19, 18, 17, 16, 15, 14, 13, 12}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(11) = %v, want %v", rolledBack, want)
		}
	})

	t.Run("the type rules table comes and goes with 0020", func(t *testing.T) {
		ruled := db.NewSiblingDB(t, "migrate_type_rules")
		if _, err := store.Migrate(t.Context(), ruled); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), ruled, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		if !tableExists(t, s, "type_rules") {
			t.Fatal("the type rules table is missing after the chain")
		}
		// One value of one member belongs to one type, and the columns lead with
		// the pair the ingest pipeline reads by.
		want := []string{"cloud", "resource_type", "member", "value"}
		if got := primaryKey(t, s, "type_rules"); !slices.Equal(got, want) {
			t.Errorf("primary key of type_rules = %v, want %v", got, want)
		}
		// The engine reads events that already carry the type they were booked
		// under, so its role has no business with the rules.
		var granted bool
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT has_table_privilege('tally_engine_reader', 'type_rules', 'SELECT')`).Scan(&granted); err != nil {
			t.Fatalf("reading the privileges of tally_engine_reader: %v", err)
		}
		if granted {
			t.Error("tally_engine_reader may read type_rules, want no grant")
		}

		// The seeded type goes with the rules that lead to it, and a table an
		// operator already dropped does not stop the rollback.
		if _, err := s.Pool().Exec(t.Context(), "DROP TABLE type_rules"); err != nil {
			t.Fatalf("dropping type_rules the way an operator leaves it: %v", err)
		}
		rolledBack, err := store.MigrateDownTo(t.Context(), ruled, 19)
		if err != nil {
			t.Fatalf("MigrateDownTo(19) error = %v, want nil", err)
		}
		if want := []int64{22, 21, 20}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(19) = %v, want %v", rolledBack, want)
		}
		var seeded int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM resource_types
			 WHERE platform = 'openstack' AND resource_type = 'baremetal_server'`).Scan(&seeded); err != nil {
			t.Fatalf("counting the seeded bare-metal server: %v", err)
		}
		if seeded != 0 {
			t.Errorf("rows for (openstack, baremetal_server) after the rollback to 19 = %d, want the seeded one gone",
				seeded)
		}

		if _, err := store.Migrate(t.Context(), ruled); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if !tableExists(t, s, "type_rules") {
			t.Error("the type rules table is missing after the repeated upgrade")
		}
		if _, err := store.MigrateDownTo(t.Context(), ruled, 19); err != nil {
			t.Fatalf("MigrateDownTo(19) error = %v, want nil", err)
		}
		if tableExists(t, s, "type_rules") {
			t.Error("the type rules table survived the rollback to 19")
		}
	})

	t.Run("state_since and its guard come and go with 0014", func(t *testing.T) {
		since := db.NewSiblingDB(t, "migrate_state_since")
		if _, err := store.Migrate(t.Context(), since); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), since, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		// The column has no backfill, so it has to take NULL.
		if nullable, ok := columnNullable(t, s, "current_resources", "state_since"); !ok || !nullable {
			t.Errorf("current_resources.state_since present = %t, nullable = %t, want a nullable column", ok, nullable)
		}
		if !triggerExists(t, s, "trg_current_resources_state_since") {
			t.Error("the state_since guard is missing after the chain")
		}

		rolledBack, err := store.MigrateDownTo(t.Context(), since, 13)
		if err != nil {
			t.Fatalf("MigrateDownTo(13) error = %v, want nil", err)
		}
		if want := []int64{22, 21, 20, 19, 18, 17, 16, 15, 14}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(13) = %v, want %v", rolledBack, want)
		}
		if _, ok := columnNullable(t, s, "current_resources", "state_since"); ok {
			t.Error("current_resources.state_since survived the rollback to 13")
		}
		if triggerExists(t, s, "trg_current_resources_state_since") {
			t.Error("the state_since guard survived the rollback to 13")
		}
		var functions int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM pg_proc WHERE proname = 'forget_stale_state_since'`).Scan(&functions); err != nil {
			t.Fatalf("querying pg_proc: %v", err)
		}
		if functions != 0 {
			t.Error("forget_stale_state_since survived the rollback to 13")
		}
	})

	t.Run("the instance usage tables come and go with 0015", func(t *testing.T) {
		usage := db.NewSiblingDB(t, "migrate_instance_usage")
		if _, err := store.Migrate(t.Context(), usage); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), usage, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		for table, want := range map[string][]string{
			"instance_usage_measured_days": {"cloud", "day"},
			"instance_usage_days":          {"cloud", "day", "resource_id"},
		} {
			if got := primaryKey(t, s, table); !slices.Equal(got, want) {
				t.Errorf("primary key of %s = %v, want %v", table, got, want)
			}
		}
		if !indexExists(t, s, "idx_instance_usage_project") {
			t.Error("idx_instance_usage_project is missing after the chain")
		}

		// What the metrics store did not answer is NULL, and what the history
		// answers is not.
		for column, want := range map[string]bool{
			"reserved_vcpus": false, "reserved_ram_gb": false, "smallest_vcpus": true, "smallest_ram_gb": true,
			"used_vcpus": true, "used_ram_gb": true, "peak_vcpus": true, "peak_ram_gb": true,
			"peak_network_bps": true, "peak_disk_bps": true,
		} {
			if nullable, ok := columnNullable(t, s, "instance_usage_days", column); !ok || nullable != want {
				t.Errorf("instance_usage_days.%s present = %t, nullable = %t, want nullable %t", column, ok, nullable, want)
			}
		}

		// A row belongs to a measured day and goes with it.
		const insertRow = `INSERT INTO instance_usage_days
			     (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
			      measured_seconds, reserved_vcpus, reserved_ram_gb)
			 VALUES ('os-a', '2026-07-01', 'i-1', 'p-1', 86400, 0, 86400, 2, 4)`
		var pgErr *pgconn.PgError
		if _, err := s.Pool().Exec(t.Context(), insertRow); !errors.As(err, &pgErr) || pgErr.Code != foreignKeyViolation {
			t.Errorf("a row of a day that is not measured: error = %v, want SQLSTATE %s", err, foreignKeyViolation)
		}
		for _, statement := range []string{
			`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances) VALUES ('os-a', '2026-07-01', 1, 1)`,
			insertRow,
			`DELETE FROM instance_usage_measured_days`,
		} {
			if _, err := s.Pool().Exec(t.Context(), statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		var left int
		if err := s.Pool().QueryRow(t.Context(), `SELECT count(*) FROM instance_usage_days`).Scan(&left); err != nil {
			t.Fatalf("counting the rows: %v", err)
		}
		if left != 0 {
			t.Errorf("rows of the deleted day = %d, want none", left)
		}

		rolledBack, err := store.MigrateDownTo(t.Context(), usage, 14)
		if err != nil {
			t.Fatalf("MigrateDownTo(14) error = %v, want nil", err)
		}
		if want := []int64{22, 21, 20, 19, 18, 17, 16, 15}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(14) = %v, want %v", rolledBack, want)
		}
		for _, table := range []string{"instance_usage_measured_days", "instance_usage_days"} {
			if tableExists(t, s, table) {
				t.Errorf("%s survived the rollback to 14", table)
			}
		}
	})

	t.Run("the application comes and goes with 0016", func(t *testing.T) {
		tagged := db.NewSiblingDB(t, "migrate_application")
		if _, err := store.Migrate(t.Context(), tagged); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), tagged, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		down := func(t *testing.T) {
			t.Helper()

			rolledBack, err := store.MigrateDownTo(t.Context(), tagged, 15)
			if err != nil {
				t.Fatalf("MigrateDownTo(15) error = %v, want nil", err)
			}
			if want := []int64{22, 21, 20, 19, 18, 17, 16}; !slices.Equal(rolledBack, want) {
				t.Errorf("MigrateDownTo(15) = %v, want %v", rolledBack, want)
			}
			if _, ok := columnNullable(t, s, "current_resources", "application"); ok {
				t.Error("current_resources.application survived the rollback to 15")
			}
		}
		up := func(t *testing.T) {
			t.Helper()

			applied, err := store.Migrate(t.Context(), tagged)
			if err != nil {
				t.Fatalf("Migrate() error = %v, want nil", err)
			}
			if want := []int64{16, 17, 18, 19, 20, 21, 22}; !slices.Equal(applied, want) {
				t.Errorf("Migrate() = %v, want %v", applied, want)
			}
			// Every row names an application, so the column takes no NULL.
			if nullable, ok := columnNullable(t, s, "current_resources", "application"); !ok || nullable {
				t.Errorf("current_resources.application present = %t, nullable = %t, want a column that takes no NULL",
					ok, nullable)
			}
		}
		// The upsert of the previous release, which does not name the column. A
		// pod of it runs against version 15 before the upgrade and against
		// version 16 during it.
		upsertOfFifteen := func(t *testing.T, resourceID string) {
			t.Helper()

			if _, err := s.Pool().Exec(t.Context(),
				`INSERT INTO current_resources
				     (cloud, platform, resource_type, resource_id, project_id, state,
				      last_event_type, last_event_at, first_event_at, state_since)
				 VALUES ('os-legacy', 'openstack', 'volume', $1, 'p-1', 'available',
				         'volume.create', now(), now(), now())
				 ON CONFLICT (cloud, resource_type, resource_id) DO UPDATE
				 SET last_event_type = EXCLUDED.last_event_type`, resourceID); err != nil {
				t.Fatalf("writing %s the way the previous release does: %v", resourceID, err)
			}
		}
		assertApplications := func(t *testing.T, want map[string]string) {
			t.Helper()

			rows, err := s.Pool().Query(t.Context(), `SELECT resource_id, application FROM current_resources`)
			if err != nil {
				t.Fatalf("reading the applications: %v", err)
			}
			got := map[string]string{}
			var id, name string
			if _, err := pgx.ForEachRow(rows, []any{&id, &name}, func() error {
				got[id] = name
				return nil
			}); err != nil {
				t.Fatalf("reading the applications: %v", err)
			}
			if !maps.Equal(got, want) {
				t.Errorf("applications = %v, want %v", got, want)
			}
		}

		down(t)
		upsertOfFifteen(t, "vol-before")

		up(t)
		upsertOfFifteen(t, "vol-during")
		assertApplications(t, map[string]string{"vol-before": "untagged", "vol-during": "untagged"})

		// An old pod that folds an event of a tagged resource leaves the name as
		// it was.
		if _, err := s.Pool().Exec(t.Context(),
			`UPDATE current_resources SET application = 'billing' WHERE resource_id = 'vol-before'`); err != nil {
			t.Fatalf("naming an application: %v", err)
		}
		upsertOfFifteen(t, "vol-before")
		assertApplications(t, map[string]string{"vol-before": "billing", "vol-during": "untagged"})

		// The rollback keeps the rows and loses the name, so the repeated upgrade
		// finds both rows untagged until the projection is rebuilt.
		down(t)
		up(t)
		assertApplications(t, map[string]string{"vol-before": "untagged", "vol-during": "untagged"})
	})

	t.Run("the network tables and sent_bytes come and go with 0017", func(t *testing.T) {
		network := db.NewSiblingDB(t, "migrate_network")
		if _, err := store.Migrate(t.Context(), network); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), network, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		down := func(t *testing.T) {
			t.Helper()

			rolledBack, err := store.MigrateDownTo(t.Context(), network, 16)
			if err != nil {
				t.Fatalf("MigrateDownTo(16) error = %v, want nil", err)
			}
			if want := []int64{22, 21, 20, 19, 18, 17}; !slices.Equal(rolledBack, want) {
				t.Errorf("MigrateDownTo(16) = %v, want %v", rolledBack, want)
			}
			for _, table := range []string{"network_resources", "network_observed_clouds"} {
				if tableExists(t, s, table) {
					t.Errorf("%s survived the rollback to 16", table)
				}
			}
			if _, ok := columnNullable(t, s, "instance_usage_days", "sent_bytes"); ok {
				t.Error("instance_usage_days.sent_bytes survived the rollback to 16")
			}
		}
		up := func(t *testing.T) {
			t.Helper()

			applied, err := store.Migrate(t.Context(), network)
			if err != nil {
				t.Fatalf("Migrate() error = %v, want nil", err)
			}
			if want := []int64{17, 18, 19, 20, 21, 22}; !slices.Equal(applied, want) {
				t.Errorf("Migrate() = %v, want %v", applied, want)
			}
			for table, want := range map[string][]string{
				"network_resources":       {"cloud", "kind", "resource_id"},
				"network_observed_clouds": {"cloud"},
			} {
				if got := primaryKey(t, s, table); !slices.Equal(got, want) {
					t.Errorf("primary key of %s = %v, want %v", table, got, want)
				}
			}
			if !indexExists(t, s, "idx_network_resources_project") {
				t.Error("idx_network_resources_project is missing after the chain")
			}
			if nullable, ok := columnNullable(t, s, "instance_usage_days", "sent_bytes"); !ok || !nullable {
				t.Errorf("instance_usage_days.sent_bytes present = %t, nullable = %t, want a nullable column", ok, nullable)
			}
		}
		assertDayRows := func(t *testing.T, want int) {
			t.Helper()

			var got int
			if err := s.Pool().QueryRow(t.Context(),
				`SELECT count(*) FROM instance_usage_days WHERE active_seconds = 86400 AND used_vcpus = 1`).Scan(&got); err != nil {
				t.Fatalf("counting the day rows: %v", err)
			}
			if got != want {
				t.Errorf("day rows = %d, want %d", got, want)
			}
		}

		// The rows a deployment holds at 16, as the COPY of that release names
		// their columns. The same write is what a pod of it sends to a database
		// at 17 during the upgrade.
		writeDayOfSixteen := func(t *testing.T, day string) {
			t.Helper()

			for _, statement := range []string{
				`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances) VALUES ('os-a', '` + day + `', 1, 1)`,
				`INSERT INTO instance_usage_days
				     (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
				      measured_seconds, reserved_vcpus, reserved_ram_gb, used_vcpus)
				 VALUES ('os-a', '` + day + `', 'i-1', 'p-1', 86400, 0, 86400, 2, 4, 1)`,
			} {
				if _, err := s.Pool().Exec(t.Context(), statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
		}

		down(t)
		writeDayOfSixteen(t, "2026-07-01")

		up(t)
		writeDayOfSixteen(t, "2026-07-02")
		assertDayRows(t, 2)
		var measured int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM instance_usage_days WHERE sent_bytes IS NOT NULL`).Scan(&measured); err != nil {
			t.Fatalf("counting the rows with sent bytes: %v", err)
		}
		if measured != 0 {
			t.Errorf("rows with sent bytes = %d, want none", measured)
		}

		// The kinds are the two the report knows.
		const insertResource = `INSERT INTO network_resources
			     (cloud, kind, resource_id, project_id, name, bound, binding_since, instance_ids, unmeasured_ports)
			 VALUES ('os-a', $1, 'r-1', 'p-1', '', FALSE, now(), '{}', 0)`
		var pgErr *pgconn.PgError
		if _, err := s.Pool().Exec(t.Context(), insertResource, "port"); !errors.As(err, &pgErr) || pgErr.Code != checkViolation {
			t.Errorf("a resource of an unknown kind: error = %v, want SQLSTATE %s", err, checkViolation)
		}
		for _, kind := range []string{"floating_ip", "router"} {
			if _, err := s.Pool().Exec(t.Context(), insertResource, kind); err != nil {
				t.Errorf("a resource of kind %s: %v", kind, err)
			}
		}

		// The rollback loses the inventory and keeps the day rows, and the upgrade
		// repeats on them.
		down(t)
		assertDayRows(t, 2)
		up(t)
		assertDayRows(t, 2)
	})

	t.Run("the load columns come and go with 0018", func(t *testing.T) {
		load := db.NewSiblingDB(t, "migrate_instance_load")
		if _, err := store.Migrate(t.Context(), load); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), load, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		columns := map[string][]string{
			"instance_usage_days":          {"cpu_seconds_above", "memory_seconds_above", "used_network_bps", "used_disk_bps"},
			"instance_usage_measured_days": {"load_cpu_percent", "load_memory_percent"},
		}
		down := func(t *testing.T) {
			t.Helper()

			rolledBack, err := store.MigrateDownTo(t.Context(), load, 17)
			if err != nil {
				t.Fatalf("MigrateDownTo(17) error = %v, want nil", err)
			}
			if want := []int64{22, 21, 20, 19, 18}; !slices.Equal(rolledBack, want) {
				t.Errorf("MigrateDownTo(17) = %v, want %v", rolledBack, want)
			}
			for table, names := range columns {
				for _, column := range names {
					if _, ok := columnNullable(t, s, table, column); ok {
						t.Errorf("%s.%s survived the rollback to 17", table, column)
					}
				}
			}
		}
		up := func(t *testing.T) {
			t.Helper()

			applied, err := store.Migrate(t.Context(), load)
			if err != nil {
				t.Fatalf("Migrate() error = %v, want nil", err)
			}
			if want := []int64{18, 19, 20, 21, 22}; !slices.Equal(applied, want) {
				t.Errorf("Migrate() = %v, want %v", applied, want)
			}
			for table, names := range columns {
				for _, column := range names {
					if nullable, ok := columnNullable(t, s, table, column); !ok || !nullable {
						t.Errorf("%s.%s present = %t, nullable = %t, want a nullable column", table, column, ok, nullable)
					}
				}
			}
		}
		assertDayRows := func(t *testing.T, want int) {
			t.Helper()

			var got int
			if err := s.Pool().QueryRow(t.Context(),
				`SELECT count(*) FROM instance_usage_days WHERE active_seconds = 86400 AND sent_bytes = 7`).Scan(&got); err != nil {
				t.Fatalf("counting the day rows: %v", err)
			}
			if got != want {
				t.Errorf("day rows = %d, want %d", got, want)
			}
		}

		// The rows a deployment holds at 17, as the COPY of that release names
		// their columns. The same write is what a pod of it sends to a database
		// at 18 during the upgrade.
		writeDayOfSeventeen := func(t *testing.T, day string) {
			t.Helper()

			for _, statement := range []string{
				`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances) VALUES ('os-a', '` + day + `', 1, 1)`,
				`INSERT INTO instance_usage_days
				     (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
				      reserved_vcpus, reserved_ram_gb, smallest_vcpus, smallest_ram_gb, used_vcpus, used_ram_gb,
				      peak_vcpus, peak_ram_gb, peak_network_bps, peak_disk_bps, sent_bytes)
				 VALUES ('os-a', '` + day + `', 'i-1', 'p-1', 86400, 0, 86400, 2, 4, 2, 4, 1, 2, 1, 2, 10, 20, 7)`,
			} {
				if _, err := s.Pool().Exec(t.Context(), statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
		}

		down(t)
		writeDayOfSeventeen(t, "2026-07-01")

		up(t)
		writeDayOfSeventeen(t, "2026-07-02")
		assertDayRows(t, 2)
		var counted int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM instance_usage_days d JOIN instance_usage_measured_days m USING (cloud, day)
			 WHERE d.cpu_seconds_above IS NOT NULL OR d.memory_seconds_above IS NOT NULL
			    OR d.used_network_bps IS NOT NULL OR d.used_disk_bps IS NOT NULL
			    OR m.load_cpu_percent IS NOT NULL OR m.load_memory_percent IS NOT NULL`).Scan(&counted); err != nil {
			t.Fatalf("counting the rows with a load value: %v", err)
		}
		if counted != 0 {
			t.Errorf("rows with a load value = %d, want none", counted)
		}

		// The rollback loses the six columns and keeps the day rows, and the
		// upgrade repeats on them.
		down(t)
		assertDayRows(t, 2)
		up(t)
		assertDayRows(t, 2)
	})

	t.Run("rows written at 13 carry no state_since", func(t *testing.T) {
		legacy := db.NewSiblingDB(t, "migrate_state_since_legacy")
		if _, err := store.Migrate(t.Context(), legacy); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if _, err := store.MigrateDownTo(t.Context(), legacy, 13); err != nil {
			t.Fatalf("MigrateDownTo(13) error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), legacy, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		// The columns version 13 has, as the upsert of that release names them.
		if _, err := s.Pool().Exec(t.Context(),
			`INSERT INTO current_resources
			     (cloud, platform, resource_type, resource_id, project_id, state,
			      last_event_type, last_event_at, first_event_at)
			 VALUES ('os-legacy', 'openstack', 'volume', 'vol-1', 'p-1', 'available',
			         'volume.create', now(), now()),
			        ('os-legacy', 'openstack', 'volume', 'vol-2', 'p-1', 'deleted',
			         'volume.delete', now(), now())`); err != nil {
			t.Fatalf("writing rows at 13: %v", err)
		}

		applied, err := store.Migrate(t.Context(), legacy)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if want := []int64{14, 15, 16, 17, 18, 19, 20, 21, 22}; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}
		var filled int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM current_resources WHERE state_since IS NOT NULL`).Scan(&filled); err != nil {
			t.Fatalf("counting the rows with a state_since: %v", err)
		}
		if filled != 0 {
			t.Errorf("rows with a state_since after the upgrade = %d, want none", filled)
		}
	})

	t.Run("the guard forgets a state_since an update leaves under a new state", func(t *testing.T) {
		guarded := db.NewSiblingDB(t, "migrate_state_since_guard")
		if _, err := store.Migrate(t.Context(), guarded); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), guarded, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		began := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
		if _, err := s.Pool().Exec(t.Context(),
			`INSERT INTO current_resources
			     (cloud, platform, resource_type, resource_id, project_id, state,
			      last_event_type, last_event_at, first_event_at, state_since)
			 VALUES ('os-guard', 'openstack', 'volume', 'vol-1', 'p-1', 'available',
			         'volume.create', $1, $1, $1)`, began); err != nil {
			t.Fatalf("writing the row: %v", err)
		}
		readSince := func(t *testing.T) pgtype.Timestamptz {
			t.Helper()

			var since pgtype.Timestamptz
			if err := s.Pool().QueryRow(t.Context(),
				`SELECT state_since FROM current_resources WHERE resource_id = 'vol-1'`).Scan(&since); err != nil {
				t.Fatalf("reading state_since: %v", err)
			}
			return since
		}
		exec := func(t *testing.T, sql string, args ...any) {
			t.Helper()

			if _, err := s.Pool().Exec(t.Context(), sql, args...); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		}

		// Neither the state nor the column changes, so the instant stays.
		exec(t, `UPDATE current_resources SET last_event_type = 'volume.resize' WHERE resource_id = 'vol-1'`)
		if since := readSince(t); !since.Valid || !since.Time.Equal(began) {
			t.Errorf("state_since after an update of another column = %v, want %s", since, began)
		}

		// The upsert of the previous release: it changes the state and does not
		// name the column.
		exec(t, `INSERT INTO current_resources
		             (cloud, platform, resource_type, resource_id, project_id, state,
		              last_event_type, last_event_at, first_event_at)
		         VALUES ('os-guard', 'openstack', 'volume', 'vol-1', 'p-1', 'in-use',
		                 'volume.attach', $1, $1)
		         ON CONFLICT (cloud, resource_type, resource_id) DO UPDATE
		         SET state = EXCLUDED.state, last_event_type = EXCLUDED.last_event_type`, began)
		if since := readSince(t); since.Valid {
			t.Errorf("state_since after an upsert that changed the state alone = %s, want NULL", since.Time)
		}

		exec(t, `UPDATE current_resources SET state_since = $1 WHERE resource_id = 'vol-1'`, began)
		exec(t, `UPDATE current_resources SET state = 'available' WHERE resource_id = 'vol-1'`)
		if since := readSince(t); since.Valid {
			t.Errorf("state_since after an update that changed the state alone = %s, want NULL", since.Time)
		}

		// A writer that names the column along with the state keeps what it wrote.
		later := began.Add(time.Hour)
		exec(t, `UPDATE current_resources SET state = 'in-use', state_since = $1 WHERE resource_id = 'vol-1'`, later)
		if since := readSince(t); !since.Valid || !since.Time.Equal(later) {
			t.Errorf("state_since after an update naming it = %v, want %s", since, later)
		}
	})

	t.Run("the projection refuses a resource under a virtual literal", func(t *testing.T) {
		// The count 0010 runs over current_resources guarantees nothing on its
		// own: the old binary accepts a virtual cloud and keeps ingesting under it
		// until the new image is rolled, and the rows an operator renames to get
		// past the count come back with the first projection rebuild, which
		// replays the events history rather than reading this table. The
		// constraint is what holds afterwards, and it holds against both columns:
		// the owner of a resource is resolved by (cloud, project_id), so a row
		// under the cloud "meta" bills a meta-project for a resource.
		for _, row := range []struct{ platform, cloud string }{
			{"meta", "os-virtual-projection"},
			{"openstack", "meta"},
			{"partner", "partner"},
		} {
			_, err := db.Store.Pool().Exec(t.Context(),
				`INSERT INTO current_resources
				   (cloud, platform, resource_type, resource_id, project_id, state,
				    last_event_type, last_event_at, first_event_at)
				 VALUES ($1, $2, 'volume', 'vol-virtual-projection', 'p-virtual',
				         'available', 'volume.create.end', now(), now())`,
				row.cloud, row.platform)
			if err == nil {
				t.Errorf("a resource under the platform %q and the cloud %q was stored, so its cost attributes to a project that owns none",
					row.platform, row.cloud)
				continue
			}
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != checkViolation ||
				pgErr.ConstraintName != projectionVirtualKey {
				t.Errorf("writing a resource under (%s, %s) failed with %v, want %s on %s",
					row.platform, row.cloud, err, checkViolation, projectionVirtualKey)
			}
		}
	})

	t.Run("a rollback repeats after one that dropped a constraint by hand", func(t *testing.T) {
		// An operator drops a constraint to get an urgent write through and then
		// rolls the release back. Without IF EXISTS the rollback dies on the
		// constraint that is already gone, leaving version 10 recorded as applied
		// and goose_db_version to be edited by hand — the case 0008 and 0009 guard
		// against in the same place.
		dropped := db.NewSiblingDB(t, "migrate_constraint_dropped")
		if _, err := store.Migrate(t.Context(), dropped); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), dropped, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()
		for table, constraint := range map[string]string{
			"projects":          "projects_virtual_key",
			"current_resources": projectionVirtualKey,
		} {
			if _, err := s.Pool().Exec(t.Context(),
				"ALTER TABLE "+table+" DROP CONSTRAINT "+constraint); err != nil {
				t.Fatalf("dropping %s the way an operator unblocking a write leaves it: %v", constraint, err)
			}
		}

		rolledBack, err := store.MigrateDownTo(t.Context(), dropped, 9)
		if err != nil {
			t.Fatalf("MigrateDownTo(9) error = %v, want the rollback to tolerate the constraints that are gone", err)
		}
		if want := newestFirst(aboveNine); !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(9) = %v, want %v", rolledBack, want)
		}
	})

	t.Run("the constraints give up rather than queue behind a reader", func(t *testing.T) {
		// ALTER TABLE ADD CONSTRAINT needs ACCESS EXCLUSIVE, and a metering run
		// holds ACCESS SHARE on projects for as long as its REPEATABLE READ
		// transaction lasts, which is the whole run. Postgres queues every later
		// lock request behind the waiting ACCESS EXCLUSIVE, so a migration that
		// waits without a bound takes authorization for the whole project-scoped
		// API down with it — ingest included — for as long as the run in front of
		// it takes. The lock_timeout is what turns that into an error the operator
		// reruns.
		behind := db.NewSiblingDB(t, "migrate_behind_reader")
		if _, err := store.Migrate(t.Context(), behind); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if _, err := store.MigrateDownTo(t.Context(), behind, 9); err != nil {
			t.Fatalf("MigrateDownTo(9) error = %v, want nil", err)
		}

		reader, err := pgx.Connect(t.Context(), behind)
		if err != nil {
			t.Fatalf("connecting as the run that reads projects: %v", err)
		}
		defer func() { _ = reader.Close(t.Context()) }()
		tx, err := reader.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatalf("opening the run's snapshot: %v", err)
		}
		if _, err := tx.Exec(t.Context(), "SELECT count(*) FROM projects"); err != nil {
			t.Fatalf("reading projects inside the snapshot: %v", err)
		}

		// Well past the bound the migration carries, so an expiry here is the
		// migration waiting rather than a slow container.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		applied, err := store.Migrate(ctx, behind)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != lockNotAvailable {
			t.Fatalf("Migrate() = %v, error = %v, want %s: the chain waited for the reader instead of giving the table back",
				applied, err, lockNotAvailable)
		}

		// The reader is what it waited for, so the rerun the error asks for
		// succeeds once that transaction is done.
		if err := tx.Rollback(t.Context()); err != nil {
			t.Fatalf("ending the run's snapshot: %v", err)
		}
		applied, err = store.Migrate(t.Context(), behind)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil once the reader is gone", err)
		}
		if want := aboveNine; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}
	})

	t.Run("the rollback gives up rather than queue behind a reader", func(t *testing.T) {
		// SET LOCAL dies with the transaction it ran in, and goose runs each
		// direction in one of its own, so the bound the Up direction carries says
		// nothing about the Down one. DROP CONSTRAINT needs the ACCESS EXCLUSIVE
		// that ADD CONSTRAINT needs, and a rollback runs at the moment an
		// unbounded wait for it can least be afforded: the release it undoes is
		// already failing.
		rolling := db.NewSiblingDB(t, "migrate_rollback_behind_reader")
		if _, err := store.Migrate(t.Context(), rolling); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}

		reader, err := pgx.Connect(t.Context(), rolling)
		if err != nil {
			t.Fatalf("connecting as the run that reads projects: %v", err)
		}
		defer func() { _ = reader.Close(t.Context()) }()
		tx, err := reader.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatalf("opening the run's snapshot: %v", err)
		}
		if _, err := tx.Exec(t.Context(), "SELECT count(*) FROM projects"); err != nil {
			t.Fatalf("reading projects inside the snapshot: %v", err)
		}

		// Well past the bound the rollback carries, so an expiry here is the
		// rollback waiting rather than a slow container.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		rolledBack, err := store.MigrateDownTo(ctx, rolling, 9)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != lockNotAvailable {
			t.Fatalf("MigrateDownTo(9) = %v, error = %v, want %s: the rollback waited for the reader instead of giving the table back",
				rolledBack, err, lockNotAvailable)
		}

		// The reader is what it waited for, so the rerun the error asks for
		// succeeds once that transaction is done.
		if err := tx.Rollback(t.Context()); err != nil {
			t.Fatalf("ending the run's snapshot: %v", err)
		}
		retried, err := store.MigrateDownTo(t.Context(), rolling, 9)
		if err != nil {
			t.Fatalf("MigrateDownTo(9) error = %v, want nil once the reader is gone", err)
		}
		// The attempt that gave up reports nothing, and it had still taken every
		// migration above 0010 down before it reached the constraint: those touch
		// current_resources alone, and the reader holds projects. What the rerun
		// carries is the one migration the lock stopped.
		if want := []int64{10}; !slices.Equal(retried, want) {
			t.Errorf("MigrateDownTo(9) = %v, want %v once the reader is gone", retried, want)
		}
	})

	t.Run("the count is what refuses the rows the projection's constraint never scans for", func(t *testing.T) {
		// A constraint added without NOT VALID holds ACCESS EXCLUSIVE for a full
		// scan of current_resources, which is the outage the lock_timeout in
		// front of it exists to avoid: the bound is on the wait, not on the hold.
		// The count that runs before any lock stronger than ACCESS SHARE is taken
		// is what refuses a database already breaking the rule, so the constraint
		// is added NOT VALID and skips a scan for rows the count has already
		// proved are not there.
		guarded := db.NewSiblingDB(t, "migrate_virtual_guard")
		if _, err := store.Migrate(t.Context(), guarded); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if _, err := store.MigrateDownTo(t.Context(), guarded, 9); err != nil {
			t.Fatalf("MigrateDownTo(9) error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), guarded, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		// The row a deployment may hold from before this chain, when both
		// literals were free-form text.
		if _, err := s.Pool().Exec(t.Context(),
			`INSERT INTO current_resources
			   (cloud, platform, resource_type, resource_id, project_id, state,
			    last_event_type, last_event_at)
			 VALUES ('meta', 'meta', 'volume', 'vol-virtual-guard', 'p-virtual',
			         'available', 'volume.create.end', now())`); err != nil {
			t.Fatalf("writing the row an older deployment was allowed to write: %v", err)
		}

		if applied, err := store.Migrate(t.Context(), guarded); err == nil {
			t.Fatalf("Migrate() = %v, error = nil, want the chain to refuse the row it will not scan for", applied)
		} else if !strings.Contains(err.Error(), "current_resources") {
			t.Errorf("Migrate() error = %v, want it to name the table holding the row", err)
		}

		if _, err := s.Pool().Exec(t.Context(),
			`DELETE FROM current_resources WHERE resource_id = 'vol-virtual-guard'`); err != nil {
			t.Fatalf("correcting the row the way the hint asks for: %v", err)
		}
		applied, err := store.Migrate(t.Context(), guarded)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil once the row is gone", err)
		}
		if want := aboveNine; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}

		var validated bool
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT convalidated FROM pg_constraint
			  WHERE conname = $1 AND conrelid = 'current_resources'::regclass`,
			projectionVirtualKey).Scan(&validated); err != nil {
			t.Fatalf("reading how %s was added: %v", projectionVirtualKey, err)
		}
		if validated {
			t.Errorf("%s was validated on the way in, so the ALTER scanned the whole table under ACCESS EXCLUSIVE",
				projectionVirtualKey)
		}
	})

	t.Run("rolling back the seed empties the registry", func(t *testing.T) {
		rolledBack, err := store.MigrateDownTo(t.Context(), db.URL, 1)
		if err != nil {
			t.Fatalf("MigrateDownTo(1) error = %v, want nil", err)
		}
		// Newest first, which is the order a rollback undoes the chain in.
		want := slices.Clone(afterInit)
		slices.Reverse(want)
		if !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(1) = %v, want %v", rolledBack, want)
		}
		var remaining int
		if err := db.Store.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM resource_types`).Scan(&remaining); err != nil {
			t.Fatalf("counting the resource types: %v", err)
		}
		if remaining != 0 {
			t.Errorf("resource types after the rollback = %d, want 0", remaining)
		}

		if _, err := store.Migrate(t.Context(), db.URL); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		assertSeededResourceTypes(t, db.Store)
	})

	t.Run("the seed reaches a database that already registered one of its types", func(t *testing.T) {
		// The operator ran the previous release, whose chain ended at 1, and
		// registered two types by hand to unblock collection. The seed has to
		// leave their rows alone rather than fail the whole chain on the duplicate
		// key, which would keep every pod of the new release unready.
		//
		// openstack/loadbalancer is the pair a production database actually
		// carries: an operator running Octavia before this chain reached 6 had no
		// other way to register it. Its conflict is 0006's, one migration removed
		// from 0002's, and a wrong conflict target in either fails every such
		// upgrade.
		occupied := db.NewSiblingDB(t, "migrate_occupied")
		if _, err := store.Migrate(t.Context(), occupied); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if _, err := store.MigrateDownTo(t.Context(), occupied, 1); err != nil {
			t.Fatalf("MigrateDownTo(1) error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), occupied, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()
		byHand := map[string]string{
			// A document of their own, which is the case a rollback that deletes by
			// content already protects.
			"instance": `{"type": "object", "required": ["vcpus"]}`,
			// The document 0006 seeds, without the marker that migration added to
			// it. An operator registering the pair before the chain carried it had
			// nothing else to copy, so byte-identical is the likely case rather
			// than the edge one, and content alone cannot tell their row from the
			// chain's.
			"loadbalancer": `{
				"type": "object",
				"required": ["listeners", "pools"],
				"properties": {"listeners": {"type": "integer", "minimum": 0},
				               "pools": {"type": "integer", "minimum": 0}},
				"additionalProperties": true
			}`,
		}
		for resourceType, registered := range byHand {
			if _, err := s.Pool().Exec(t.Context(),
				`INSERT INTO resource_types (platform, resource_type, size_schema)
				 VALUES ('openstack', $1, $2)`, resourceType, registered); err != nil {
				t.Fatalf("registering %s by hand: %v", resourceType, err)
			}
		}

		applied, err := store.Migrate(t.Context(), occupied)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if !slices.Equal(applied, afterInit) {
			t.Errorf("Migrate() = %v, want %v", applied, afterInit)
		}

		assertRegisteredByHand := func(t *testing.T) {
			t.Helper()

			for resourceType, registered := range byHand {
				var stored []byte
				if err := s.Pool().QueryRow(t.Context(),
					`SELECT size_schema FROM resource_types
					 WHERE platform = 'openstack' AND resource_type = $1`,
					resourceType).Scan(&stored); err != nil {
					t.Fatalf("reading the registered %s: %v", resourceType, err)
				}
				if !jsonEqual(t, stored, []byte(registered)) {
					t.Errorf("size schema of %s = %s, want the operator's %s",
						resourceType, stored, registered)
				}
			}
		}
		assertRegisteredByHand(t)

		// Every pair the chain seeds is there, the two the operator owns
		// included, derived so a later migration does not need this scenario
		// rewritten.
		for _, name := range slices.Sorted(maps.Keys(wantResourceTypes)) {
			platform, resourceType, _ := strings.Cut(name, "/")
			var found int
			if err := s.Pool().QueryRow(t.Context(),
				`SELECT count(*) FROM resource_types
				 WHERE platform = $1 AND resource_type = $2`,
				platform, resourceType).Scan(&found); err != nil {
				t.Fatalf("counting the seeded %s: %v", name, err)
			}
			if found != 1 {
				t.Errorf("rows for (%s, %s) = %d, want one", platform, resourceType, found)
			}
		}

		// Rolling the release back is where the seed can still take what it never
		// wrote. The operator's document is not the chain's to delete, so the
		// rollback has to leave both rows exactly where the Up found them.
		if _, err := store.MigrateDownTo(t.Context(), occupied, 5); err != nil {
			t.Fatalf("MigrateDownTo(5) error = %v, want nil", err)
		}
		assertRegisteredByHand(t)
	})

	t.Run("rolling the seed back leaves a customized document alone", func(t *testing.T) {
		// size_schema is public and round-trippable: GET answers the stored
		// document verbatim and PUT stores what arrives verbatim. An operator who
		// fetches the seeded load balancer schema, tightens it, and registers it
		// back therefore keeps the seed marker inside a document that is now
		// theirs. Rolling the release back must leave it where it is — deleting it
		// would take the customization with it and leave the cloud's load-balancer
		// ingest with no registered schema at all.
		customized := db.NewSiblingDB(t, "migrate_customized")
		if _, err := store.Migrate(t.Context(), customized); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), customized, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		const tightened = `{
			"type": "object",
			"required": ["listeners", "pools"],
			"properties": {"listeners": {"type": "integer", "minimum": 0},
			               "pools": {"type": "integer", "minimum": 0}},
			"additionalProperties": false,
			"x-tally-seed": 6
		}`
		if _, err := s.Pool().Exec(t.Context(),
			`UPDATE resource_types SET size_schema = $1
			 WHERE platform = 'openstack' AND resource_type = 'loadbalancer'`,
			tightened); err != nil {
			t.Fatalf("registering the operator's own load balancer schema: %v", err)
		}

		if _, err := store.MigrateDownTo(t.Context(), customized, 5); err != nil {
			t.Fatalf("MigrateDownTo(5) error = %v, want nil", err)
		}

		var stored []byte
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT size_schema FROM resource_types
			 WHERE platform = 'openstack' AND resource_type = 'loadbalancer'`).Scan(&stored); err != nil {
			t.Fatalf("reading the customized load balancer schema after the rollback: %v", err)
		}
		if !jsonEqual(t, stored, []byte(tightened)) {
			t.Errorf("size schema of openstack/loadbalancer = %s, want the operator's %s",
				stored, tightened)
		}
	})

	t.Run("the copy seed leaves an operator's rows of both pairs alone", func(t *testing.T) {
		// The operator registered the volume snapshot and the volume backup by
		// hand before 0013 reached their database: the snapshot with a document
		// of their own, and the backup with the seeded document without its
		// marker, which is the byte-identical case 0006 describes.
		copies := db.NewSiblingDB(t, "migrate_copies_occupied")
		if _, err := store.Migrate(t.Context(), copies); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		rolledBack, err := store.MigrateDownTo(t.Context(), copies, 12)
		if err != nil {
			t.Fatalf("MigrateDownTo(12) error = %v, want nil", err)
		}
		if want := []int64{22, 21, 20, 19, 18, 17, 16, 15, 14, 13}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(12) = %v, want %v", rolledBack, want)
		}
		s, err := store.New(t.Context(), copies, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		for _, resourceType := range []string{"volume_snapshot", "volume_backup"} {
			var found int
			if err := s.Pool().QueryRow(t.Context(),
				`SELECT count(*) FROM resource_types
				 WHERE platform = 'openstack' AND resource_type = $1`,
				resourceType).Scan(&found); err != nil {
				t.Fatalf("counting the seeded %s: %v", resourceType, err)
			}
			if found != 0 {
				t.Errorf("rows for (openstack, %s) after the rollback to 12 = %d, want none", resourceType, found)
			}
		}

		byHand := map[string]string{
			"volume_snapshot": `{"type": "object", "required": ["size_gb"]}`,
			"volume_backup": `{
				"type": "object",
				"required": ["size_gb", "type"],
				"properties": {"size_gb": {"type": "number", "exclusiveMinimum": 0},
				               "type": {"enum": ["full", "incremental"]}},
				"additionalProperties": true
			}`,
		}
		for resourceType, registered := range byHand {
			if _, err := s.Pool().Exec(t.Context(),
				`INSERT INTO resource_types (platform, resource_type, size_schema)
				 VALUES ('openstack', $1, $2)`, resourceType, registered); err != nil {
				t.Fatalf("registering %s by hand: %v", resourceType, err)
			}
		}

		applied, err := store.Migrate(t.Context(), copies)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if want := []int64{13, 14, 15, 16, 17, 18, 19, 20, 21, 22}; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}

		assertRegisteredByHand := func(t *testing.T) {
			t.Helper()

			for resourceType, registered := range byHand {
				var stored []byte
				if err := s.Pool().QueryRow(t.Context(),
					`SELECT size_schema FROM resource_types
					 WHERE platform = 'openstack' AND resource_type = $1`,
					resourceType).Scan(&stored); err != nil {
					t.Fatalf("reading the registered %s: %v", resourceType, err)
				}
				if !jsonEqual(t, stored, []byte(registered)) {
					t.Errorf("size schema of %s = %s, want the operator's %s",
						resourceType, stored, registered)
				}
			}
		}
		assertRegisteredByHand(t)

		if _, err := store.MigrateDownTo(t.Context(), copies, 12); err != nil {
			t.Fatalf("MigrateDownTo(12) error = %v, want nil", err)
		}
		assertRegisteredByHand(t)
	})

	t.Run("rolling the copy seed back leaves an edited document alone", func(t *testing.T) {
		edited := db.NewSiblingDB(t, "migrate_copies_edited")
		if _, err := store.Migrate(t.Context(), edited); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), edited, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		// The seeded snapshot document fetched, tightened, and registered back,
		// which keeps the marker inside a document that is now the operator's.
		const tightened = `{
			"type": "object",
			"required": ["size_gb"],
			"properties": {"size_gb": {"type": "number", "exclusiveMinimum": 0}},
			"additionalProperties": false,
			"x-tally-seed": 13
		}`
		if _, err := s.Pool().Exec(t.Context(),
			`UPDATE resource_types SET size_schema = $1
			 WHERE platform = 'openstack' AND resource_type = 'volume_snapshot'`,
			tightened); err != nil {
			t.Fatalf("registering the operator's own snapshot schema: %v", err)
		}

		if _, err := store.MigrateDownTo(t.Context(), edited, 12); err != nil {
			t.Fatalf("MigrateDownTo(12) error = %v, want nil", err)
		}

		var stored []byte
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT size_schema FROM resource_types
			 WHERE platform = 'openstack' AND resource_type = 'volume_snapshot'`).Scan(&stored); err != nil {
			t.Fatalf("reading the edited snapshot schema after the rollback: %v", err)
		}
		if !jsonEqual(t, stored, []byte(tightened)) {
			t.Errorf("size schema of openstack/volume_snapshot = %s, want the operator's %s",
				stored, tightened)
		}
		var backups int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM resource_types
			 WHERE platform = 'openstack' AND resource_type = 'volume_backup'`).Scan(&backups); err != nil {
			t.Fatalf("counting the seeded volume backup: %v", err)
		}
		if backups != 0 {
			t.Errorf("rows for (openstack, volume_backup) after the rollback to 12 = %d, want the seeded one gone",
				backups)
		}
	})

	t.Run("the share seed leaves an operator's row alone", func(t *testing.T) {
		// The operator registered the share by hand before 0019 reached their
		// database, with a document of their own.
		shares := db.NewSiblingDB(t, "migrate_share_occupied")
		if _, err := store.Migrate(t.Context(), shares); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		rolledBack, err := store.MigrateDownTo(t.Context(), shares, 18)
		if err != nil {
			t.Fatalf("MigrateDownTo(18) error = %v, want nil", err)
		}
		if want := []int64{22, 21, 20, 19}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(18) = %v, want %v", rolledBack, want)
		}
		s, err := store.New(t.Context(), shares, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		countShares := func(t *testing.T) int {
			t.Helper()

			var found int
			if err := s.Pool().QueryRow(t.Context(),
				`SELECT count(*) FROM resource_types
				 WHERE platform = 'openstack' AND resource_type = 'share'`).Scan(&found); err != nil {
				t.Fatalf("counting the share rows: %v", err)
			}
			return found
		}
		if found := countShares(t); found != 0 {
			t.Errorf("rows for (openstack, share) after the rollback to 18 = %d, want the seeded one gone", found)
		}

		const byHand = `{"type": "object", "required": ["size_gb", "type"]}`
		if _, err := s.Pool().Exec(t.Context(),
			`INSERT INTO resource_types (platform, resource_type, size_schema)
			 VALUES ('openstack', 'share', $1)`, byHand); err != nil {
			t.Fatalf("registering the share by hand: %v", err)
		}

		applied, err := store.Migrate(t.Context(), shares)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if want := []int64{19, 20, 21, 22}; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}

		assertRegisteredByHand := func(t *testing.T) {
			t.Helper()

			var stored []byte
			if err := s.Pool().QueryRow(t.Context(),
				`SELECT size_schema FROM resource_types
				 WHERE platform = 'openstack' AND resource_type = 'share'`).Scan(&stored); err != nil {
				t.Fatalf("reading the registered share: %v", err)
			}
			if !jsonEqual(t, stored, []byte(byHand)) {
				t.Errorf("size schema of openstack/share = %s, want the operator's %s", stored, byHand)
			}
		}
		assertRegisteredByHand(t)

		if _, err := store.MigrateDownTo(t.Context(), shares, 18); err != nil {
			t.Fatalf("MigrateDownTo(18) error = %v, want nil", err)
		}
		assertRegisteredByHand(t)
		if found := countShares(t); found != 1 {
			t.Errorf("rows for (openstack, share) after the second rollback to 18 = %d, want the operator's", found)
		}
	})

	t.Run("rolling the share seed back leaves an edited document alone", func(t *testing.T) {
		edited := db.NewSiblingDB(t, "migrate_share_edited")
		if _, err := store.Migrate(t.Context(), edited); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), edited, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		// The seeded document fetched, tightened, and registered back, which
		// keeps the marker inside a document that is now the operator's.
		const tightened = `{
			"type": "object",
			"required": ["size_gb", "type"],
			"properties": {"size_gb": {"type": "number", "exclusiveMinimum": 0},
			               "type": {"type": "string"}},
			"additionalProperties": true,
			"x-tally-seed": 19
		}`
		if _, err := s.Pool().Exec(t.Context(),
			`UPDATE resource_types SET size_schema = $1
			 WHERE platform = 'openstack' AND resource_type = 'share'`,
			tightened); err != nil {
			t.Fatalf("registering the operator's own share schema: %v", err)
		}

		rolledBack, err := store.MigrateDownTo(t.Context(), edited, 18)
		if err != nil {
			t.Fatalf("MigrateDownTo(18) error = %v, want nil", err)
		}
		if want := []int64{22, 21, 20, 19}; !slices.Equal(rolledBack, want) {
			t.Errorf("MigrateDownTo(18) = %v, want %v", rolledBack, want)
		}

		var stored []byte
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT size_schema FROM resource_types
			 WHERE platform = 'openstack' AND resource_type = 'share'`).Scan(&stored); err != nil {
			t.Fatalf("reading the edited share schema after the rollback: %v", err)
		}
		if !jsonEqual(t, stored, []byte(tightened)) {
			t.Errorf("size schema of openstack/share = %s, want the operator's %s", stored, tightened)
		}
	})

	t.Run("the bare-metal server seed leaves an operator's row alone", func(t *testing.T) {
		servers := db.NewSiblingDB(t, "migrate_baremetal_occupied")
		if _, err := store.Migrate(t.Context(), servers); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), servers, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		assertStored := func(t *testing.T, want string) {
			t.Helper()

			var stored []byte
			if err := s.Pool().QueryRow(t.Context(),
				`SELECT size_schema FROM resource_types
				 WHERE platform = 'openstack' AND resource_type = 'baremetal_server'`).Scan(&stored); err != nil {
				t.Fatalf("reading the registered bare-metal server: %v", err)
			}
			if !jsonEqual(t, stored, []byte(want)) {
				t.Errorf("size schema of openstack/baremetal_server = %s, want the operator's %s", stored, want)
			}
		}

		// The seeded document fetched, tightened, and registered back, which
		// keeps the marker inside a document that is now the operator's.
		const tightened = `{
			"type": "object",
			"required": ["type", "flavor"],
			"properties": {"type": {"type": "string", "minLength": 1}},
			"additionalProperties": true,
			"x-tally-seed": 21
		}`
		if _, err := s.Pool().Exec(t.Context(),
			`UPDATE resource_types SET size_schema = $1
			 WHERE platform = 'openstack' AND resource_type = 'baremetal_server'`, tightened); err != nil {
			t.Fatalf("registering the operator's own bare-metal schema: %v", err)
		}
		if _, err := store.MigrateDownTo(t.Context(), servers, 19); err != nil {
			t.Fatalf("MigrateDownTo(19) error = %v, want nil", err)
		}
		assertStored(t, tightened)

		// The operator registered the type by hand at version 19, with a document
		// of their own, before the seed reached their database.
		const byHand = `{"type": "object", "required": ["type", "vcpus"]}`
		if _, err := s.Pool().Exec(t.Context(),
			`UPDATE resource_types SET size_schema = $1
			 WHERE platform = 'openstack' AND resource_type = 'baremetal_server'`, byHand); err != nil {
			t.Fatalf("registering the bare-metal server by hand: %v", err)
		}
		applied, err := store.Migrate(t.Context(), servers)
		if err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		if want := []int64{20, 21, 22}; !slices.Equal(applied, want) {
			t.Errorf("Migrate() = %v, want %v", applied, want)
		}
		assertStored(t, byHand)

		if _, err := store.MigrateDownTo(t.Context(), servers, 19); err != nil {
			t.Fatalf("MigrateDownTo(19) error = %v, want nil", err)
		}
		assertStored(t, byHand)
	})

	t.Run("the bucket seed leaves an operator's row alone", func(t *testing.T) {
		buckets := db.NewSiblingDB(t, "migrate_bucket_occupied")
		if _, err := store.Migrate(t.Context(), buckets); err != nil {
			t.Fatalf("Migrate() error = %v, want nil", err)
		}
		s, err := store.New(t.Context(), buckets, 1)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		defer s.Close()

		rollBack := func(t *testing.T) {
			t.Helper()

			rolledBack, err := store.MigrateDownTo(t.Context(), buckets, 21)
			if err != nil {
				t.Fatalf("MigrateDownTo(21) error = %v, want nil", err)
			}
			if want := []int64{22}; !slices.Equal(rolledBack, want) {
				t.Errorf("MigrateDownTo(21) = %v, want %v", rolledBack, want)
			}
		}
		upgrade := func(t *testing.T) {
			t.Helper()

			applied, err := store.Migrate(t.Context(), buckets)
			if err != nil {
				t.Fatalf("Migrate() error = %v, want nil", err)
			}
			if want := []int64{22}; !slices.Equal(applied, want) {
				t.Errorf("Migrate() = %v, want %v", applied, want)
			}
		}
		assertStored := func(t *testing.T, want string) {
			t.Helper()

			var stored []byte
			if err := s.Pool().QueryRow(t.Context(),
				`SELECT size_schema FROM resource_types
				 WHERE platform = 'openstack' AND resource_type = 'bucket'`).Scan(&stored); err != nil {
				t.Fatalf("reading the registered bucket: %v", err)
			}
			if !jsonEqual(t, stored, []byte(want)) {
				t.Errorf("size schema of openstack/bucket = %s, want %s", stored, want)
			}
		}

		// Nobody touched the seeded row, so the rollback takes it along.
		rollBack(t)
		var seeded int
		if err := s.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM resource_types
			 WHERE platform = 'openstack' AND resource_type = 'bucket'`).Scan(&seeded); err != nil {
			t.Fatalf("counting the seeded bucket: %v", err)
		}
		if seeded != 0 {
			t.Errorf("rows for (openstack, bucket) after the rollback to 21 = %d, want the seeded one gone", seeded)
		}

		// The operator registered the type by hand at version 21, before the seed
		// reached their database. Their document is the seeded one without its
		// marker, so the marker alone tells their row from the chain's.
		const byHand = `{
			"type": "object",
			"required": ["size_gb"],
			"properties": {"size_gb": {"type": "number", "minimum": 0}},
			"additionalProperties": true
		}`
		if _, err := s.Pool().Exec(t.Context(),
			`INSERT INTO resource_types (platform, resource_type, size_schema)
			 VALUES ('openstack', 'bucket', $1)`, byHand); err != nil {
			t.Fatalf("registering the bucket by hand: %v", err)
		}
		upgrade(t)
		assertStored(t, byHand)
		rollBack(t)
		assertStored(t, byHand)

		// The seeded document fetched, tightened, and registered back, which
		// keeps the marker inside a document that is now the operator's. The
		// operator's row goes first, so that the chain seeds the type again.
		if _, err := s.Pool().Exec(t.Context(),
			`DELETE FROM resource_types
			 WHERE platform = 'openstack' AND resource_type = 'bucket'`); err != nil {
			t.Fatalf("removing the bucket registered by hand: %v", err)
		}
		upgrade(t)
		assertStored(t, wantResourceTypes["openstack/bucket"])
		const tightened = `{
			"type": "object",
			"required": ["size_gb", "objects"],
			"properties": {"size_gb": {"type": "number", "minimum": 0}},
			"additionalProperties": true,
			"x-tally-seed": 22
		}`
		if _, err := s.Pool().Exec(t.Context(),
			`UPDATE resource_types SET size_schema = $1
			 WHERE platform = 'openstack' AND resource_type = 'bucket'`, tightened); err != nil {
			t.Fatalf("registering the operator's own bucket schema: %v", err)
		}
		rollBack(t)
		assertStored(t, tightened)
	})

	t.Run("concurrent runs against one database do not race", func(t *testing.T) {
		// Both callers see version 0 and both start applying the chain. Without
		// the session lock the loser fails on a relation the winner just created.
		fresh := db.NewSiblingDB(t, "migrate_concurrent")

		const runs = 6
		var wg sync.WaitGroup
		errs := make([]error, runs)
		applied := make([][]int64, runs)
		for i := range runs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				applied[i], errs[i] = store.Migrate(t.Context(), fresh)
			}()
		}
		wg.Wait()

		total := 0
		for i, err := range errs {
			if err != nil {
				t.Errorf("Migrate() error = %v in run %d, want nil", err, i)
			}
			total += len(applied[i])
		}
		if total != len(chainVersions) {
			t.Errorf("migrations applied across %d concurrent runs = %d, want %d",
				runs, total, len(chainVersions))
		}
	})
}

// TestMigrateDownWithoutTheReaderRole covers the branch of 0008's rollback
// guard the chain-wide rollbacks above cannot reach: they roll down with
// tally_engine_reader in place, while the guard is there for the server where
// someone dropped the role by hand.
//
// Roles are cluster-wide, so the drop reaches every database of the server. It
// runs in a container of its own for that reason: the database this migrated is
// the only one holding grants that DROP ROLE would otherwise refuse to leave
// behind.
func TestMigrateDownWithoutTheReaderRole(t *testing.T) {
	db := storetest.NewDB(t)

	// The operator's own DROP, which takes the grants of this database with it.
	for _, stmt := range []string{
		"DROP OWNED BY tally_engine_reader",
		"DROP ROLE tally_engine_reader",
	} {
		if _, err := db.Store.Pool().Exec(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	// One version below 0008, so the rollback runs that migration's Down.
	const belowReaderRole = 7

	if _, err := store.MigrateDownTo(t.Context(), db.URL, belowReaderRole); err != nil {
		t.Fatalf("MigrateDownTo(%d) error = %v, want the rollback to tolerate the role that is gone",
			belowReaderRole, err)
	}
}

// TestMigrateUpAgainstAConcurrentRoleCreation covers the race 0008's guard
// names: two chains on the same server reaching that migration together.
// Roles are cluster-wide while goose's advisory lock is not, so nothing
// serializes them, and the loser has to read the role the winner created as its
// own rather than failing the deployment it is halfway through.
//
// The other session is held uncommitted rather than raced, so the outcome is
// the same on every run. It is what makes the loser's error unique_violation
// and not duplicate_object: CREATE ROLE reports duplicate_object from a catalog
// lookup, which cannot see a role no session has committed yet, so this chain
// walks past it into the unique index over pg_authid.rolname, waits there for
// the other transaction, and fails on the index when it commits.
func TestMigrateUpAgainstAConcurrentRoleCreation(t *testing.T) {
	db := storetest.NewDB(t)

	// One version below 0008, so the run below is the one creating the role.
	const belowReaderRole = 7

	if _, err := store.MigrateDownTo(t.Context(), db.URL, belowReaderRole); err != nil {
		t.Fatalf("MigrateDownTo(%d): %v", belowReaderRole, err)
	}
	if _, err := db.Store.Pool().Exec(t.Context(), "DROP ROLE tally_engine_reader"); err != nil {
		t.Fatalf("dropping the role the run below creates: %v", err)
	}

	// The other chain, on another database of the same server.
	other, err := pgx.Connect(t.Context(), db.NewSiblingDB(t, "concurrent_reader_role"))
	if err != nil {
		t.Fatalf("connecting to the sibling database: %v", err)
	}
	defer func() { _ = other.Close(t.Context()) }()

	tx, err := other.Begin(t.Context())
	if err != nil {
		t.Fatalf("opening the other session's transaction: %v", err)
	}
	if _, err := tx.Exec(t.Context(), "CREATE ROLE tally_engine_reader NOLOGIN"); err != nil {
		t.Fatalf("creating the role in the other session: %v", err)
	}

	migrated := make(chan error, 1)
	go func() {
		_, err := store.Migrate(t.Context(), db.URL)
		migrated <- err
	}()

	waitForTheBlockedRoleCreation(t, db.Store.Pool())

	if err := tx.Commit(t.Context()); err != nil {
		t.Fatalf("committing the other session: %v", err)
	}
	if err := <-migrated; err != nil {
		t.Fatalf("Migrate() error = %v, want the chain to read the role the other session created as its own", err)
	}

	// The grant is the point of the migration, and it runs after the guard, so
	// a swallowed error that left the chain short of it would pass the check
	// above.
	var granted bool
	if err := db.Store.Pool().QueryRow(t.Context(),
		"SELECT has_table_privilege('tally_engine_reader', 'events', 'SELECT')").Scan(&granted); err != nil {
		t.Fatalf("reading the grant: %v", err)
	}
	if !granted {
		t.Error("tally_engine_reader holds no SELECT on events, so the chain ran past its own guard without granting")
	}
}

// waitForTheBlockedRoleCreation blocks until a backend is waiting for another
// transaction to end, which is where the chain under test sits once it reaches
// the unique index the other session already wrote to. Polling the server
// beats sleeping for a guess: the chain has seven migrations to apply first.
func waitForTheBlockedRoleCreation(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	for t.Context().Err() == nil {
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
	t.Fatal("no backend ever waited on the other transaction, so the chain did not reach the role creation")
}

func TestMigrationStatus(t *testing.T) {
	db := storetest.NewDB(t)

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
}

func TestMigrateUnreachableDatabase(t *testing.T) {
	applied, err := store.Migrate(t.Context(), "postgres://nobody@127.0.0.1:1/none")
	if err == nil {
		t.Fatalf("Migrate() = %v, want an error", applied)
	}
	if prefix := "applying the migrations:"; !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("Migrate() error = %q, want it to start with %q", err, prefix)
	}
}

// noise is n characters of text pglz gives up on, which is what a column value
// has to be for its stored length to be the length it was written with. The
// generator is seeded so that a failure repeats.
func noise(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

	r := rand.New(rand.NewPCG(1, 2))
	out := make([]byte, n)
	for i := range out {
		out[i] = alphabet[r.IntN(len(alphabet))]
	}
	return string(out)
}

// chainStatus is the status of the whole chain with every migration in the
// same applied state.
func chainStatus(applied bool) []store.MigrationState {
	states := make([]store.MigrationState, 0, len(chainVersions))
	for _, version := range chainVersions {
		states = append(states, store.MigrationState{Version: version, Applied: applied})
	}
	return states
}

// assertSeededResourceTypes checks that the registry holds the seeds of the
// chain and nothing else.
func assertSeededResourceTypes(t *testing.T, s *store.Store) {
	t.Helper()

	rows, err := s.Pool().Query(t.Context(),
		`SELECT platform || '/' || resource_type, size_schema
		 FROM resource_types ORDER BY 1`)
	if err != nil {
		t.Fatalf("querying resource_types: %v", err)
	}
	var names []string
	schemas := make(map[string][]byte)
	for rows.Next() {
		var name string
		var schema []byte
		if err := rows.Scan(&name, &schema); err != nil {
			t.Fatalf("scanning a resource type: %v", err)
		}
		names = append(names, name)
		schemas[name] = schema
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the resource types: %v", err)
	}

	wantNames := slices.Sorted(maps.Keys(wantResourceTypes))
	if !slices.Equal(names, wantNames) {
		t.Fatalf("resource types = %v, want %v", names, wantNames)
	}
	for _, name := range wantNames {
		want := wantResourceTypes[name]
		if !jsonEqual(t, schemas[name], []byte(want)) {
			t.Errorf("size schema of %s = %s, want %s", name, schemas[name], want)
		}
	}
}

// jsonEqual reports whether two documents describe the same JSON value. The
// database returns jsonb, which keeps neither the key order nor the whitespace
// the migration wrote.
func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()

	var parsedA, parsedB any
	if err := json.Unmarshal(a, &parsedA); err != nil {
		t.Fatalf("parsing %s: %v", a, err)
	}
	if err := json.Unmarshal(b, &parsedB); err != nil {
		t.Fatalf("parsing %s: %v", b, err)
	}
	return reflect.DeepEqual(parsedA, parsedB)
}

// indexExists says whether the database s is opened on carries an index of that
// name, which is what the migration tests read the index swap of 0007 off.
func indexExists(t *testing.T, s *store.Store, name string) bool {
	t.Helper()

	var exists bool
	if err := s.Pool().QueryRow(t.Context(),
		`SELECT EXISTS (
		     SELECT 1 FROM pg_indexes
		     WHERE schemaname = 'public' AND indexname = $1
		 )`, name).Scan(&exists); err != nil {
		t.Fatalf("querying pg_indexes: %v", err)
	}
	return exists
}

// columnNullable reports whether a column of a public table takes NULL, and
// whether the column exists at all.
func columnNullable(t *testing.T, s *store.Store, table, column string) (nullable, ok bool) {
	t.Helper()

	var isNullable string
	err := s.Pool().QueryRow(t.Context(),
		`SELECT is_nullable FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2`,
		table, column).Scan(&isNullable)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false
	}
	if err != nil {
		t.Fatalf("querying information_schema.columns: %v", err)
	}
	return isNullable == "YES", true
}

// triggerExists says whether the database s is opened on carries a trigger of
// that name.
func triggerExists(t *testing.T, s *store.Store, name string) bool {
	t.Helper()

	var exists bool
	if err := s.Pool().QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = $1)`, name).Scan(&exists); err != nil {
		t.Fatalf("querying pg_trigger: %v", err)
	}
	return exists
}

// tableExists says whether the database s is opened on carries a table of that
// name in the public schema.
func tableExists(t *testing.T, s *store.Store, name string) bool {
	t.Helper()

	var exists bool
	if err := s.Pool().QueryRow(t.Context(),
		`SELECT EXISTS (
		     SELECT 1 FROM information_schema.tables
		     WHERE table_schema = 'public' AND table_name = $1
		 )`, name).Scan(&exists); err != nil {
		t.Fatalf("querying information_schema.tables: %v", err)
	}
	return exists
}

// primaryKey is the columns of a table's primary key, in key order.
func primaryKey(t *testing.T, s *store.Store, table string) []string {
	t.Helper()

	rows, err := s.Pool().Query(t.Context(),
		`SELECT kcu.column_name
		 FROM information_schema.table_constraints tc
		 JOIN information_schema.key_column_usage kcu
		   ON kcu.constraint_schema = tc.constraint_schema
		  AND kcu.constraint_name = tc.constraint_name
		 WHERE tc.table_schema = 'public' AND tc.table_name = $1
		   AND tc.constraint_type = 'PRIMARY KEY'
		 ORDER BY kcu.ordinal_position`, table)
	if err != nil {
		t.Fatalf("querying the primary key of %s: %v", table, err)
	}
	columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("reading the primary key of %s: %v", table, err)
	}
	return columns
}

// eventsTableExists reports whether the hypertable the chain creates first and
// drops last is present, which stands in for the whole schema.
func eventsTableExists(t *testing.T, db storetest.DB) bool {
	t.Helper()

	var exists bool
	if err := db.Store.Pool().QueryRow(t.Context(),
		`SELECT EXISTS (
		     SELECT 1 FROM information_schema.tables
		     WHERE table_schema = 'public' AND table_name = 'events'
		 )`).Scan(&exists); err != nil {
		t.Fatalf("querying information_schema.tables: %v", err)
	}
	return exists
}
