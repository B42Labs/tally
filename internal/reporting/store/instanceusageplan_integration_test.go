package store_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

const (
	// usagePlanInstances is how many instances of one cloud the findings plan
	// is taken over, each with a row on every one of usagePlanDays days. One in
	// usagePlanProjects of them belongs to the project the query asks for.
	usagePlanInstances = 3000
	usagePlanDays      = 30
	usagePlanProjects  = 600
	// usagePlanBlocks bounds the blocks the findings of that project read. Its
	// five instances have 150 day rows, each found by its primary key. The day
	// rows of the whole cloud fill about 1500 blocks.
	usagePlanBlocks = 900
)

// TestListInstanceUsageFindingsReadsOneProjectThroughAnIndex takes the plan of
// the findings of one project of one cloud and fails when it reads the day rows
// sequentially, or reads the days of the projects nobody asked for.
//
// The table holds a row per instance and day, so it is the largest one the
// report reads. The planner keeps its sequential scans here: with statistics of
// a fleet in place, the index has to be what it picks on its own.
func TestListInstanceUsageFindingsReadsOneProjectThroughAnIndex(t *testing.T) {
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
			`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
			 SELECT $1, $2::date - n, $3, $3 FROM generate_series(0, $4::int - 1) n`,
			[]any{planCloud, newest, usagePlanInstances, usagePlanDays},
		},
		{
			`INSERT INTO instance_usage_days (
			     cloud, day, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
			     reserved_vcpus, reserved_ram_gb, used_vcpus, used_ram_gb,
			     peak_vcpus, peak_ram_gb, peak_network_bps, peak_disk_bps)
			 SELECT m.cloud, m.day, r.resource_id, r.project_id, 86400, 0, 86400, 4, 8, 0.1, 1, 0.1, 1, 100, 100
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
	number := func(text string) pgtype.Numeric {
		var n pgtype.Numeric
		if err := n.Scan(text); err != nil {
			t.Fatalf("reading the threshold %s: %v", text, err)
		}
		return n
	}

	pool, recorder := tracedPool(t, db)
	rows, err := sqlcgen.New(pool).ListInstanceUsageFindings(t.Context(), sqlcgen.ListInstanceUsageFindingsParams{
		Platform:               planPlatform,
		ResourceType:           "instance",
		ActiveState:            "active",
		ShutoffState:           "shutoff",
		Cloud:                  pgtype.Text{String: planCloud, Valid: true},
		ProjectID:              pgtype.Text{String: "p-7", Valid: true},
		Days:                   usagePlanDays,
		Findings:               []string{"idle", "oversized"},
		IdleCpuPercent:         number("5"),
		IdleNetworkBps:         number("10240"),
		IdleDiskBps:            number("10240"),
		OversizedCpuPercent:    number("30"),
		OversizedMemoryPercent: number("50"),
		PageSize:               pgtype.Int4{Int32: 100, Valid: true},
	})
	if err != nil {
		t.Fatalf("ListInstanceUsageFindings() error = %v, want nil", err)
	}
	// A project without a finding would leave the plan nothing to prove.
	if len(rows) != usagePlanInstances/usagePlanProjects {
		t.Fatalf("ListInstanceUsageFindings() = %d rows, want the %d instances of the project",
			len(rows), usagePlanInstances/usagePlanProjects)
	}

	sql, args := recorder.sql, recorder.args
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatalf("acquiring a connection: %v", err)
	}
	defer conn.Release()

	plan, explained := explainPlan(t, conn, sql, args)
	if scanned := seqScanned(plan, func(relation string) bool { return relation == "instance_usage_days" }); len(scanned) > 0 {
		t.Errorf("the findings of one project read the day rows sequentially\nplan: %s", explained)
	}

	if err := conn.QueryRow(t.Context(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+sql, args...).
		Scan(&explained); err != nil {
		t.Fatalf("explaining the findings: %v", err)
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
		t.Errorf("blocks the findings of one project read = %d, want at most %d\nplan: %s",
			read, usagePlanBlocks, explained)
	}
}
