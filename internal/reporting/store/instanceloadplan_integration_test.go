package store_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// TestInstanceLoadReadsOneProjectThroughAnIndex takes the plans of the instance
// load list and of the I/O ranking of one project of one cloud, over the fleet
// TestListInstanceUsageFindingsReadsOneProjectThroughAnIndex seeds, and fails
// when one reads the day rows sequentially or reads the days of the projects
// nobody asked for.
func TestInstanceLoadReadsOneProjectThroughAnIndex(t *testing.T) {
	db := storetest.NewDB(t)
	newest := time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC)
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
			                                size, last_event_type, last_event_at, first_event_at)
			 SELECT $1, $2, 'instance', 'i-' || lpad(n::text, 6, '0'), 'p-' || n % $3::int, 'active',
			        '{"vcpus": 4, "ram_gb": 8}', 'instance.create', $4, $4
			 FROM generate_series(1, $5::int) n`,
			[]any{planCloud, planPlatform, usagePlanProjects, newest.AddDate(0, 0, -60), usagePlanInstances},
		},
		{
			`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances,
			                                           load_cpu_percent, load_memory_percent)
			 SELECT $1, $2::date - n, $3, $3, 90, 90 FROM generate_series(0, $4::int - 1) n`,
			[]any{planCloud, newest, usagePlanInstances, usagePlanDays},
		},
		{
			`INSERT INTO instance_usage_days (
			     cloud, day, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
			     reserved_vcpus, reserved_ram_gb, used_vcpus, used_ram_gb,
			     peak_vcpus, peak_ram_gb, peak_network_bps, peak_disk_bps,
			     cpu_seconds_above, memory_seconds_above, used_network_bps, used_disk_bps)
			 SELECT m.cloud, m.day, r.resource_id, r.project_id, 86400, 0, 86400, 4, 8, 3.9, 1, 3.9, 1, 100, 100,
			        86400, 0, 50, 50
			 FROM instance_usage_measured_days m JOIN current_resources r ON r.cloud = m.cloud`,
			nil,
		},
		{`ANALYZE current_resources`, nil},
		{`ANALYZE instance_usage_measured_days`, nil},
		{`ANALYZE instance_usage_days`, nil},
	} {
		if _, err := db.Store.Pool().Exec(t.Context(), stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seeding the fleet: %v", err)
		}
	}
	var ninety pgtype.Numeric
	if err := ninety.Scan("90"); err != nil {
		t.Fatalf("reading the threshold: %v", err)
	}

	for _, tc := range []struct {
		name string
		run  func(q *sqlcgen.Queries) (int, error)
	}{
		{"ListInstanceLoad", func(q *sqlcgen.Queries) (int, error) {
			rows, err := q.ListInstanceLoad(t.Context(), sqlcgen.ListInstanceLoadParams{
				Platform:          planPlatform,
				ResourceType:      "instance",
				Cloud:             pgtype.Text{String: planCloud, Valid: true},
				ProjectID:         pgtype.Text{String: "p-7", Valid: true},
				Days:              usagePlanDays,
				MinSeconds:        86400,
				LoadCpuPercent:    ninety,
				LoadMemoryPercent: ninety,
				PageSize:          pgtype.Int4{Int32: 100, Valid: true},
			})
			return len(rows), err
		}},
		{"ListInstanceLoadIO", func(q *sqlcgen.Queries) (int, error) {
			rows, err := q.ListInstanceLoadIO(t.Context(), sqlcgen.ListInstanceLoadIOParams{
				Platform:     planPlatform,
				ResourceType: "instance",
				Cloud:        planCloud,
				ProjectID:    "p-7",
				By:           "disk",
				Days:         usagePlanDays,
				PageSize:     100,
			})
			return len(rows), err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, recorder := tracedPool(t, db)
			n, err := tc.run(sqlcgen.New(pool))
			if err != nil {
				t.Fatalf("%s() error = %v, want nil", tc.name, err)
			}
			// A project without a row would leave the plan nothing to prove.
			if n != usagePlanInstances/usagePlanProjects {
				t.Fatalf("%s() = %d rows, want the %d instances of the project",
					tc.name, n, usagePlanInstances/usagePlanProjects)
			}

			sql, args := recorder.sql, recorder.args
			conn, err := pool.Acquire(t.Context())
			if err != nil {
				t.Fatalf("acquiring a connection: %v", err)
			}
			defer conn.Release()

			plan, explained := explainPlan(t, conn, sql, args)
			if scanned := seqScanned(plan, func(relation string) bool { return relation == "instance_usage_days" }); len(scanned) > 0 {
				t.Errorf("%s of one project read the day rows sequentially\nplan: %s", tc.name, explained)
			}

			if err := conn.QueryRow(t.Context(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+sql, args...).
				Scan(&explained); err != nil {
				t.Fatalf("explaining %s: %v", tc.name, err)
			}
			var plans []struct {
				Plan struct {
					SharedHit  int `json:"Shared Hit Blocks"`
					SharedRead int `json:"Shared Read Blocks"`
				} `json:"Plan"`
			}
			if err := json.Unmarshal(explained, &plans); err != nil || len(plans) != 1 {
				t.Fatalf("decoding the plan: %d plans, %v", len(plans), err)
			}
			if read := plans[0].Plan.SharedHit + plans[0].Plan.SharedRead; read > usagePlanBlocks {
				t.Errorf("blocks %s of one project read = %d, want at most %d\nplan: %s",
					tc.name, read, usagePlanBlocks, explained)
			}
		})
	}
}
