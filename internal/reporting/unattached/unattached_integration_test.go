package unattached_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	enginestore "github.com/b42labs/tally/internal/engine/store"
	enginestoretest "github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
	"github.com/b42labs/tally/internal/reporting/unattached"
)

// now is the instant every case measures ages at.
var now = time.Date(2026, 6, 25, 12, 0, 0, 0, time.UTC)

// daysAgo is the instant d days before now.
func daysAgo(d int) time.Time { return now.AddDate(0, 0, -d) }

// volumeRow is one projection row a case seeds. A nil since is the NULL
// state_since of a row the background pass has not filled.
type volumeRow struct {
	cloud, platform, resourceType, id, project, state, size string
	since                                                   *time.Time
}

func TestVolumes(t *testing.T) {
	db := storetest.NewDB(t)
	q := sqlcgen.New(db.Store.Pool())
	forty, ten := daysAgo(40), daysAgo(10)

	seed(t, db,
		volumeRow{"os-a", "openstack", "volume", "vol-40", "p-1", "available", `{"size_gb": 100, "type": "ssd"}`, &forty},
		volumeRow{"os-a", "openstack", "volume", "vol-decimal", "p-1", "available", `{"size_gb": 12.5}`, &forty},
		volumeRow{"os-a", "openstack", "volume", "vol-in-use", "p-1", "in-use", `{"size_gb": 10}`, &forty},
		volumeRow{"os-a", "openstack", "volume", "vol-deleted", "p-1", "deleted", `{"size_gb": 10}`, &forty},
		volumeRow{"os-a", "openstack", "volume", "vol-10", "p-1", "available", `{"size_gb": 10}`, &ten},
		volumeRow{"os-a", "openstack", "volume", "vol-unfilled", "p-1", "available", `{"size_gb": 10}`, nil},
		volumeRow{"os-a", "openstack", "instance", "inst-40", "p-1", "available", `{}`, &forty},
		volumeRow{"os-a", "gardener", "volume", "vol-gardener", "p-1", "available", `{"size_gb": 10}`, &forty},
		volumeRow{"os-b", "openstack", "volume", "vol-error", "p-2", "error", `{"size_gb": "12"}`, &forty},
		volumeRow{"os-b", "openstack", "volume", "vol-sizeless", "p-3", "available", `{}`, &forty},
	)
	report := unattached.New(q, nil)
	thirty := unattached.Filter{MinDays: 30, Now: now}

	t.Run("lists the volumes past the threshold that are neither attached nor deleted", func(t *testing.T) {
		got := ids(t, report, thirty, nil, 100)
		want := []string{"os-a/vol-40", "os-a/vol-decimal", "os-b/vol-error", "os-b/vol-sizeless"}
		if !slices.Equal(got, want) {
			t.Errorf("Volumes() = %v, want %v", got, want)
		}
	})

	t.Run("lists every volume that is not attached at a threshold of zero", func(t *testing.T) {
		got := ids(t, report, unattached.Filter{MinDays: 0, Now: now}, nil, 100)
		want := []string{"os-a/vol-10", "os-a/vol-40", "os-a/vol-decimal", "os-b/vol-error", "os-b/vol-sizeless"}
		if !slices.Equal(got, want) {
			t.Errorf("Volumes() = %v, want %v", got, want)
		}
	})

	t.Run("narrows to a cloud and to a project", func(t *testing.T) {
		cloud, project, nobody := "os-b", "p-3", "os-nowhere"
		for _, tc := range []struct {
			filter unattached.Filter
			want   []string
		}{
			{unattached.Filter{Cloud: &cloud, MinDays: 30, Now: now}, []string{"os-b/vol-error", "os-b/vol-sizeless"}},
			{unattached.Filter{ProjectID: &project, MinDays: 30, Now: now}, []string{"os-b/vol-sizeless"}},
			{unattached.Filter{Cloud: &nobody, MinDays: 30, Now: now}, []string{}},
		} {
			if got := ids(t, report, tc.filter, nil, 100); !slices.Equal(got, tc.want) {
				t.Errorf("Volumes(%+v) = %v, want %v", tc.filter, got, tc.want)
			}
		}
	})

	t.Run("walks every volume once by the key of the page before", func(t *testing.T) {
		var walked []string
		var after *unattached.Key
		for range 10 {
			page, err := report.Volumes(t.Context(), thirty, after, 2)
			if err != nil {
				t.Fatalf("Volumes() error = %v, want nil", err)
			}
			for _, v := range page {
				walked = append(walked, v.Cloud+"/"+v.ResourceID)
			}
			if len(page) < 2 {
				break
			}
			after = &unattached.Key{Cloud: page[1].Cloud, ResourceID: page[1].ResourceID}
		}
		if want := ids(t, report, thirty, nil, 100); !slices.Equal(walked, want) {
			t.Errorf("the walk = %v, want %v", walked, want)
		}
	})

	t.Run("reads size_gb as an exact decimal and leaves out what is not a number", func(t *testing.T) {
		volumes, err := report.Volumes(t.Context(), thirty, nil, 100)
		if err != nil {
			t.Fatalf("Volumes() error = %v, want nil", err)
		}
		got := map[string]string{}
		for _, v := range volumes {
			size, volumeType := "nil", "nil"
			if v.SizeGB != nil {
				size = v.SizeGB.String()
			}
			if v.VolumeType != nil {
				volumeType = *v.VolumeType
			}
			got[v.ResourceID] = size + " " + volumeType
		}
		want := map[string]string{
			"vol-40": "100 ssd", "vol-decimal": "12.5 nil", "vol-error": "nil nil", "vol-sizeless": "nil nil",
		}
		for id, w := range want {
			if got[id] != w {
				t.Errorf("size of %s = %q, want %q", id, got[id], w)
			}
		}
	})

	t.Run("carries the state and the instant it began, and no cost without an engine database", func(t *testing.T) {
		volumes, err := report.Volumes(t.Context(), thirty, nil, 1)
		if err != nil || len(volumes) != 1 {
			t.Fatalf("Volumes() = %v, %v, want one volume", volumes, err)
		}
		v := volumes[0]
		if v.ProjectID != "p-1" || v.State != "available" || !v.StateSince.Equal(forty) {
			t.Errorf("Volumes()[0] = %+v, want p-1 available since %s", v, forty)
		}
		if v.Cost.Amounts == nil || len(v.Cost.Amounts) != 0 || v.Cost.Through != nil {
			t.Errorf("Volumes()[0].Cost = %+v, want empty amounts and no end", v.Cost)
		}
	})

	t.Run("sums the volumes per cloud and project", func(t *testing.T) {
		sums, err := report.Projects(t.Context(), thirty, 0)
		if err != nil {
			t.Fatalf("Projects() error = %v, want nil", err)
		}
		want := []string{"os-a/p-1 2 112.5 []", "os-b/p-2 1 0 []", "os-b/p-3 1 0 []"}
		if got := renderSums(sums); !slices.Equal(got, want) {
			t.Errorf("Projects() = %v, want %v", got, want)
		}
	})

	t.Run("sums nothing for a filter nothing matches", func(t *testing.T) {
		nobody := "os-nowhere"
		sums, err := report.Projects(t.Context(), unattached.Filter{Cloud: &nobody, MinDays: 30, Now: now}, 0)
		if err != nil || sums == nil || len(sums) != 0 {
			t.Errorf("Projects() = %#v, %v, want an empty slice", sums, err)
		}
	})

	t.Run("refuses a sum over more volumes than its bound", func(t *testing.T) {
		_, err := report.Projects(t.Context(), thirty, 3)
		if !errors.Is(err, unattached.ErrTooManyVolumes) {
			t.Errorf("Projects() error = %v, want ErrTooManyVolumes", err)
		}
		if _, err := report.Projects(t.Context(), thirty, 4); err != nil {
			t.Errorf("Projects() at the bound error = %v, want nil", err)
		}
	})

	t.Run("sums across pages without a bound", func(t *testing.T) {
		const paged = "os-paged"
		if _, err := db.Store.Pool().Exec(t.Context(),
			`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
			                                size, last_event_type, last_event_at, first_event_at, state_since)
			 SELECT $1, 'openstack', 'volume', 'vol-' || n, 'p-paged', 'available', '{"size_gb": 2}',
			        'volume.detach.end', $2, $2, $2
			 FROM generate_series(1, 1001) n`, paged, forty); err != nil {
			t.Fatalf("seeding the paged volumes: %v", err)
		}
		cloud := paged
		filter := unattached.Filter{Cloud: &cloud, MinDays: 30, Now: now}

		sums, err := report.Projects(t.Context(), filter, 0)
		if err != nil {
			t.Fatalf("Projects() error = %v, want nil", err)
		}
		if got, want := renderSums(sums), []string{"os-paged/p-paged 1001 2002 []"}; !slices.Equal(got, want) {
			t.Errorf("Projects() = %v, want %v", got, want)
		}
		if _, err := report.Projects(t.Context(), filter, 1000); !errors.Is(err, unattached.ErrTooManyVolumes) {
			t.Errorf("Projects() over 1001 volumes with a bound of 1000 error = %v, want ErrTooManyVolumes", err)
		}

		// Every read of a closed engine store fails, so a sum that priced the
		// first page before it read the second would answer that failure.
		engine, err := costs.New(t.Context(), db.URL, 1)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		engine.Close()
		if _, err := unattached.New(q, engine).Projects(t.Context(), filter, 1000); !errors.Is(err, unattached.ErrTooManyVolumes) {
			t.Errorf("Projects() over 1001 volumes with a bound of 1000 and a failing engine error = %v, "+
				"want ErrTooManyVolumes before any volume is priced", err)
		}
	})

	t.Run("names the list when the reporting database fails", func(t *testing.T) {
		closed := closedQueries(t, db)

		_, err := unattached.New(closed, nil).Volumes(t.Context(), thirty, nil, 10)
		if err == nil || !strings.HasPrefix(err.Error(), "listing the unattached volumes: ") {
			t.Errorf("Volumes() error = %v, want it to name the list", err)
		}
	})

	t.Run("lists a volume whose state began exactly at the threshold", func(t *testing.T) {
		atThirty, atNow := daysAgo(30), now
		seed(t, db,
			volumeRow{"os-edge", "openstack", "volume", "vol-30", "p-edge", "available", `{}`, &atThirty},
			volumeRow{"os-edge", "openstack", "volume", "vol-now", "p-edge", "available", `{}`, &atNow},
		)
		cloud := "os-edge"
		for _, tc := range []struct {
			minDays int
			want    []string
		}{
			{30, []string{"os-edge/vol-30"}},
			{0, []string{"os-edge/vol-30", "os-edge/vol-now"}},
		} {
			f := unattached.Filter{Cloud: &cloud, MinDays: tc.minDays, Now: now}
			if got := ids(t, report, f, nil, 10); !slices.Equal(got, tc.want) {
				t.Errorf("Volumes(min_days %d) = %v, want %v", tc.minDays, got, tc.want)
			}
		}
	})
}

func TestVolumesPricedByTheEngine(t *testing.T) {
	db := storetest.NewDB(t)
	engine := enginestoretest.NewDB(t)
	const password = "unattached-test-password"
	if _, err := engine.Store.EnsureReportingRole(t.Context(), password); err != nil {
		t.Fatalf("creating the Reporting API's login role: %v", err)
	}
	rated, err := costs.New(t.Context(), enginestoretest.URLAs(t, engine.URL, enginestore.ReportingRole, password), 2)
	if err != nil {
		t.Fatalf("costs.New() error = %v, want nil", err)
	}
	t.Cleanup(rated.Close)

	// Available since the 16th of May: May's closing snapshot and June's
	// newest one each hold a row of the state run.
	since := daysAgo(40)
	june := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	may := june.AddDate(0, -1, 0)
	asOf := time.Date(2026, 6, 25, 10, 0, 0, 0, time.UTC)
	seed(t, db,
		volumeRow{"os-a", "openstack", "volume", "vol-priced", "p-1", "available", `{"size_gb": 100}`, &since},
		volumeRow{"os-a", "openstack", "volume", "vol-unpriced", "p-1", "available", `{"size_gb": 10}`, &since},
	)
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, 'v1'), ($2, $3, 'v1')`,
			[]any{may, june, asOf},
		},
		{
			`INSERT INTO cost_snapshot_resources (period_from, as_of, resource_type, cloud, resource_id,
		                                      state, state_from, amount, currency)
		  VALUES ($1, $2, 'volume', 'os-a', 'vol-priced', 'available', $4, 1.50, 'EUR'),
		         ($2, $3, 'volume', 'os-a', 'vol-priced', 'available', $2, 2.00, 'EUR')`,
			[]any{may, june, asOf, since},
		},
	} {
		if _, err := engine.Store.Pool().Exec(t.Context(), stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seeding the engine database: %v", err)
		}
	}
	report := unattached.New(sqlcgen.New(db.Store.Pool()), rated)
	filter := unattached.Filter{MinDays: 30, Now: now}

	t.Run("prices each volume from the snapshots of its state run", func(t *testing.T) {
		volumes, err := report.Volumes(t.Context(), filter, nil, 10)
		if err != nil {
			t.Fatalf("Volumes() error = %v, want nil", err)
		}
		got := map[string]string{}
		for _, v := range volumes {
			got[v.ResourceID] = renderCost(v.Cost)
		}
		want := map[string]string{
			"vol-priced":   "EUR 3.5 through 2026-06-25T10:00:00Z",
			"vol-unpriced": "nothing through 2026-06-25T10:00:00Z",
		}
		for id, w := range want {
			if got[id] != w {
				t.Errorf("cost of %s = %s, want %s", id, got[id], w)
			}
		}
	})

	t.Run("sums the costs of a project per currency", func(t *testing.T) {
		sums, err := report.Projects(t.Context(), filter, 0)
		if err != nil {
			t.Fatalf("Projects() error = %v, want nil", err)
		}
		if got, want := renderSums(sums), []string{"os-a/p-1 2 110 [EUR 3.5]"}; !slices.Equal(got, want) {
			t.Errorf("Projects() = %v, want %v", got, want)
		}
	})

	t.Run("names the pricing when the engine database fails", func(t *testing.T) {
		closed, err := costs.New(t.Context(), engine.URL, 1)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		closed.Close()

		_, err = unattached.New(sqlcgen.New(db.Store.Pool()), closed).Volumes(t.Context(), filter, nil, 10)
		const prefix = "pricing the unattached volumes: reading the cost of the state runs: "
		if err == nil || !strings.HasPrefix(err.Error(), prefix) {
			t.Errorf("Volumes() error = %v, want one starting with %q", err, prefix)
		}
	})
}

// seed writes projection rows the way the fold leaves them.
func seed(t *testing.T, db storetest.DB, rows ...volumeRow) {
	t.Helper()

	for _, r := range rows {
		if _, err := db.Store.Pool().Exec(t.Context(),
			`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
			                                size, last_event_type, last_event_at, first_event_at, state_since)
			 VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, 'volume.update', $8, $8, $9)`,
			r.cloud, r.platform, r.resourceType, r.id, r.project, r.state, r.size, daysAgo(50), r.since); err != nil {
			t.Fatalf("seeding %s: %v", r.id, err)
		}
	}
}

// ids is every volume one page of the report lists, as cloud/resource id.
func ids(t *testing.T, report *unattached.Report, f unattached.Filter, after *unattached.Key, limit int32) []string {
	t.Helper()

	volumes, err := report.Volumes(t.Context(), f, after, limit)
	if err != nil {
		t.Fatalf("Volumes() error = %v, want nil", err)
	}
	found := make([]string, 0, len(volumes))
	for _, v := range volumes {
		found = append(found, v.Cloud+"/"+v.ResourceID)
	}
	return found
}

// closedQueries are queries over a pool that is closed already.
func closedQueries(t *testing.T, db storetest.DB) *sqlcgen.Queries {
	t.Helper()

	s, err := store.New(t.Context(), db.URL, 1)
	if err != nil {
		t.Fatalf("opening a second pool: %v", err)
	}
	s.Close()
	return sqlcgen.New(s.Pool())
}

// renderSums spells each project sum as cloud/project, count, size and costs.
func renderSums(sums []unattached.ProjectSum) []string {
	found := make([]string, 0, len(sums))
	for _, s := range sums {
		amounts := make([]string, 0, len(s.Costs))
		for _, a := range s.Costs {
			amounts = append(amounts, a.Currency+" "+a.Amount.String())
		}
		found = append(found, fmt.Sprintf("%s/%s %d %s [%s]",
			s.Cloud, s.ProjectID, s.Volumes, s.SizeGB.String(), strings.Join(amounts, ", ")))
	}
	return found
}

// renderCost spells a cost as its amounts and the instant they run through.
func renderCost(c costs.StateRunCost) string {
	amounts := make([]string, 0, len(c.Amounts))
	for _, a := range c.Amounts {
		amounts = append(amounts, a.Currency+" "+a.Amount.String())
	}
	if len(amounts) == 0 {
		amounts = append(amounts, "nothing")
	}
	through := "nil"
	if c.Through != nil {
		through = c.Through.UTC().Format(time.RFC3339)
	}
	return strings.Join(amounts, ", ") + " through " + through
}
