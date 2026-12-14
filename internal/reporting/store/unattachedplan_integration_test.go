package store_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// unattachedPlanRows is how many projection rows of one cloud the cursor plan
// is taken over, half of them volumes. A page that starts at the cloud's first
// row reads past every one of them before the cursor, about a hundred blocks.
const unattachedPlanRows = 20000

// unattachedPlanBlocks bounds the blocks one page after a late cursor reads.
// A scan that starts at the cursor reads a handful.
const unattachedPlanBlocks = 30

// TestListUnattachedVolumesStartsAtTheCursor takes the page of the unattached
// volumes after a cursor near the end of a cloud and fails when it reads more
// blocks than one page holds.
//
// The page is ordered by the primary key, and only a row comparison over
// consecutive columns of an index bounds its scan. A cursor that compares the
// cloud and the resource id alone skips the resource type in the middle of
// the key, so the scan starts at the cloud's first row and every page of a walk
// reads what the pages before it read. EXPLAIN prints both forms as the same
// Index Cond, so the blocks the page reads are what tells them apart.
func TestListUnattachedVolumesStartsAtTheCursor(t *testing.T) {
	db := storetest.NewDB(t)
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                size, last_event_type, last_event_at, first_event_at, state_since)
		 SELECT $1, $2, (ARRAY['volume', 'instance'])[1 + n % 2], 'r-' || lpad(n::text, 6, '0'), $3,
		        'available', '{"size_gb": 2}', 'volume.update', $4, $4, $4
		 FROM generate_series(1, $5::int) AS n`,
		planCloud, planPlatform, planProject, since, unattachedPlanRows); err != nil {
		t.Fatalf("seeding the projection: %v", err)
	}
	if _, err := db.Store.Pool().Exec(t.Context(), `ANALYZE current_resources`); err != nil {
		t.Fatalf("analyzing the projection: %v", err)
	}

	pool, recorder := tracedPool(t, db)
	rows, err := sqlcgen.New(pool).ListUnattachedVolumes(t.Context(), sqlcgen.ListUnattachedVolumesParams{
		Platform:         planPlatform,
		ResourceType:     planResourceType,
		AttachedState:    "in-use",
		UnattachedBefore: pgtype.Timestamptz{Time: since, Valid: true},
		CursorCloud:      pgtype.Text{String: planCloud, Valid: true},
		CursorResourceID: pgtype.Text{String: "r-019000", Valid: true},
		PageSize:         10,
	})
	if err != nil {
		t.Fatalf("ListUnattachedVolumes() error = %v, want nil", err)
	}
	// A page the fixture leaves empty would prove nothing about where it
	// started.
	if len(rows) != 10 || rows[0].ResourceID != "r-019002" {
		t.Fatalf("ListUnattachedVolumes() = %d rows, want the 10 after the cursor from r-019002", len(rows))
	}

	sql, args := recorder.sql, recorder.args
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatalf("acquiring a connection: %v", err)
	}
	defer conn.Release()

	var explained []byte
	if err := conn.QueryRow(t.Context(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+sql, args...).
		Scan(&explained); err != nil {
		t.Fatalf("explaining the page: %v", err)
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
	if read := plans[0].Plan.SharedHit + plans[0].Plan.SharedRead; read > unattachedPlanBlocks {
		t.Errorf("blocks the page after the cursor read = %d, want at most %d\nplan: %s",
			read, unattachedPlanBlocks, explained)
	}
}
