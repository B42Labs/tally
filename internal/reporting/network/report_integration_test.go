package network_test

// This file pins what the report finds of a floating IP or router, over rows
// written as the recorder and the daily measurement leave them: each finding
// at the threshold, each reason for unmeasured, the window of a cloud whose
// measurement is late or stale, the pages, the sums and the daily traffic.

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// reportNow is the instant every judgement is made at, and reportMinDays the
// threshold. A binding is judged when it began at judged or earlier, and the
// window of a cloud measured up to the day before reportNow is July 1 to 30.
var (
	reportNow = time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	judged    = reportNow.AddDate(0, 0, -reportMinDays)
	young     = judged.Add(time.Second)
	old       = time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
)

const reportMinDays = 30

// seed is one network_resources row. lastActive is a date or empty for NULL.
type seed struct {
	cloud, kind, id, project string
	bound                    bool
	since                    time.Time
	instances                []string
	unmeasuredPorts          int
	lastActive               string
}

// reportFixture is a reporting database and the report over it.
type reportFixture struct {
	db     storetest.DB
	report *network.Report
	// off is the report of a deployment that measures nothing, over the same
	// rows.
	off *network.Report
}

func (f reportFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.db.Store.Pool().Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("seeding: %v\n%s", err, sql)
	}
}

// observe records that the network of cloud was listed at reportNow.
func (f reportFixture) observe(t *testing.T, cloud string) {
	t.Helper()
	f.exec(t, `INSERT INTO network_observed_clouds (cloud, observed_at) VALUES ($1, $2)`, cloud, reportNow)
}

// measure stores every day from first to last as measured for cloud.
func (f reportFixture) measure(t *testing.T, cloud, first, last string) {
	t.Helper()
	f.exec(t, `INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
	           SELECT $1, d::date, 0, 0 FROM generate_series($2::date, $3::date, interval '1 day') d`,
		cloud, first, last)
}

// instanceDay stores one measured day of an instance. A nil peak or sent is
// NULL, which is what the measurement writes without a usable sample.
func (f reportFixture) instanceDay(t *testing.T, cloud, day, id, project string, activeSeconds int,
	peak *float64, sent *int64,
) {
	t.Helper()
	f.exec(t, `INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds,
	                                            shutoff_seconds, measured_seconds, reserved_vcpus,
	                                            reserved_ram_gb, peak_network_bps, sent_bytes)
	           VALUES ($1, $2::date, $3, $4, $5, 86400 - $5, 86400, 1, 1, $6, $7)`,
		cloud, day, id, project, activeSeconds, peak, sent)
}

// resources stores the rows given.
func (f reportFixture) resources(t *testing.T, rows ...seed) {
	t.Helper()
	for _, r := range rows {
		port := ""
		if r.kind == string(network.FloatingIP) && r.bound {
			port = "port-" + r.id
		}
		instances := r.instances
		if instances == nil {
			instances = []string{}
		}
		f.exec(t, `INSERT INTO network_resources (cloud, kind, resource_id, project_id, name, port_id, bound,
		                                          binding_since, instance_ids, unmeasured_ports, last_active_day)
		           VALUES ($1, $2, $3, $4, 'name-' || $3, NULLIF($5, ''), $6, $7, $8, $9, NULLIF($10, '')::date)`,
			r.cloud, r.kind, r.id, r.project, port, r.bound, r.since, instances, r.unmeasuredPorts, r.lastActive)
	}
}

// filter is the filter of one cloud at reportNow and reportMinDays.
func filter(cloud string) network.Filter {
	return network.Filter{Cloud: &cloud, MinDays: reportMinDays, Now: reportNow}
}

// judge reads the finding of every resource the filter admits, one read per
// finding, as id and finding.
func judge(t *testing.T, r *network.Report, f network.Filter) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, finding := range []network.Finding{network.Unbound, network.Silent, network.Unmeasured, network.Used} {
		f.Finding = &finding
		usages, err := r.Resources(t.Context(), f, nil, 1000)
		if err != nil {
			t.Fatalf("Resources(%s) error = %v, want nil", finding, err)
		}
		for _, u := range usages {
			if u.Finding != finding {
				t.Errorf("Resources(%s) served %s as %s", finding, u.ResourceID, u.Finding)
			}
			got[u.ResourceID] = string(u.Finding)
		}
	}
	return got
}

// usageOf reads one resource with whatever finding it has.
func usageOf(t *testing.T, r *network.Report, cloud, id string) network.Usage {
	t.Helper()
	for _, finding := range []network.Finding{network.Unbound, network.Silent, network.Unmeasured, network.Used} {
		f := filter(cloud)
		f.Finding = &finding
		usages, err := r.Resources(t.Context(), f, nil, 1000)
		if err != nil {
			t.Fatalf("Resources() error = %v, want nil", err)
		}
		for _, u := range usages {
			if u.ResourceID == id {
				return u
			}
		}
	}
	t.Fatalf("the report lists no %s in %s", id, cloud)
	return network.Usage{}
}

func ptr[T any](v T) *T { return &v }

func newReportFixture(t *testing.T) reportFixture {
	t.Helper()

	db := storetest.NewDB(t)
	q := sqlcgen.New(db.Store.Pool())
	f := reportFixture{db: db, report: network.New(q, nil, true), off: network.New(q, nil, false)}

	const fip, rtr = string(network.FloatingIP), string(network.Router)
	quiet := ptr(100.0)

	// os-age is measured for the whole window. Each finding stands at the
	// threshold beside the same resource one second younger.
	f.observe(t, "os-age")
	f.measure(t, "os-age", "2026-07-01", "2026-07-30")
	f.resources(t,
		seed{cloud: "os-age", kind: fip, id: "fip-unbound", project: "p-1", since: judged},
		seed{cloud: "os-age", kind: fip, id: "fip-unbound-young", project: "p-1", since: young},
		seed{
			cloud: "os-age", kind: rtr, id: "r-quiet", project: "p-1", bound: true, since: judged,
			instances: []string{"vm-quiet"},
		},
		seed{
			cloud: "os-age", kind: rtr, id: "r-quiet-young", project: "p-1", bound: true, since: young,
			instances: []string{"vm-quiet"},
		},
		seed{cloud: "os-age", kind: rtr, id: "r-empty", project: "p-1", bound: true, since: judged},
		seed{
			cloud: "os-age", kind: rtr, id: "r-old-quiet", project: "p-2", bound: true, since: old,
			instances: []string{"vm-quiet", "vm-off"}, lastActive: "2026-06-10",
		},
		seed{
			cloud: "os-age", kind: fip, id: "fip-busy", project: "p-1", bound: true, since: judged,
			instances: []string{"vm-busy"}, lastActive: "2026-07-20",
		},
		// A port nothing measures.
		seed{
			cloud: "os-age", kind: fip, id: "fip-lb", project: "p-1", bound: true, since: judged,
			unmeasuredPorts: 1,
		},
		seed{
			cloud: "os-age", kind: fip, id: "fip-lb-young", project: "p-1", bound: true, since: young,
			unmeasuredPorts: 1,
		},
		seed{
			cloud: "os-age", kind: fip, id: "fip-lb-active", project: "p-1", bound: true, since: judged,
			unmeasuredPorts: 1, lastActive: "2026-07-25",
		},
		// An instance active without a busiest hour of network traffic.
		seed{
			cloud: "os-age", kind: rtr, id: "r-null", project: "p-2", bound: true, since: old,
			instances: []string{"vm-null"},
		},
		seed{
			cloud: "os-age", kind: rtr, id: "r-null-active", project: "p-2", bound: true, since: old,
			instances: []string{"vm-null"}, lastActive: "2026-07-25",
		},
		// The same gap on a day the instance was shut off is no reason.
		seed{
			cloud: "os-age", kind: rtr, id: "r-null-off", project: "p-2", bound: true, since: old,
			instances: []string{"vm-off"},
		},
	)
	f.instanceDay(t, "os-age", "2026-07-10", "vm-quiet", "p-1", 86400, quiet, ptr(int64(1000)))
	f.instanceDay(t, "os-age", "2026-07-20", "vm-quiet", "p-1", 86400, quiet, ptr(int64(1000)))
	f.instanceDay(t, "os-age", "2026-07-12", "vm-null", "p-2", 86400, nil, nil)
	f.instanceDay(t, "os-age", "2026-07-12", "vm-off", "p-2", 0, nil, ptr(int64(0)))

	// os-nodays is observed and never measured.
	f.observe(t, "os-nodays")
	f.resources(t,
		seed{cloud: "os-nodays", kind: fip, id: "fip-nodays", project: "p-1", since: old},
		seed{cloud: "os-nodays", kind: rtr, id: "r-nodays", project: "p-1", bound: true, since: old},
		seed{
			cloud: "os-nodays", kind: rtr, id: "r-nodays-active", project: "p-1", bound: true, since: old,
			lastActive: "2026-07-15",
		},
	)

	// os-half has 14 of its 30 window days measured, os-halfok 15.
	f.observe(t, "os-half")
	f.measure(t, "os-half", "2026-07-17", "2026-07-30")
	f.observe(t, "os-halfok")
	f.measure(t, "os-halfok", "2026-07-16", "2026-07-30")
	f.resources(t,
		seed{cloud: "os-half", kind: rtr, id: "r-half", project: "p-1", bound: true, since: old},
		seed{
			cloud: "os-half", kind: rtr, id: "r-half-active", project: "p-1", bound: true, since: old,
			lastActive: "2026-07-20",
		},
		seed{cloud: "os-halfok", kind: rtr, id: "r-halfok", project: "p-1", bound: true, since: old},
	)

	// os-late was last measured on June 15, before its router was bound,
	// and its instance was active and quiet on every day of that window.
	f.observe(t, "os-late")
	f.measure(t, "os-late", "2026-05-17", "2026-06-15")
	f.resources(t, seed{
		cloud: "os-late", kind: rtr, id: "r-late", project: "p-1", bound: true,
		since: time.Date(2026, 6, 20, 9, 0, 0, 0, time.UTC), instances: []string{"vm-late"},
	})
	f.exec(t, `INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds,
	                                            shutoff_seconds, measured_seconds, reserved_vcpus,
	                                            reserved_ram_gb, peak_network_bps)
	           SELECT 'os-late', day, 'vm-late', 'p-1', 86400, 0, 86400, 1, 1, 100
	           FROM instance_usage_measured_days WHERE cloud = 'os-late'`)

	// The measurement of os-stale-16 stopped 16 days before reportNow, that
	// of os-stale-17 a day earlier.
	f.observe(t, "os-stale-16")
	f.measure(t, "os-stale-16", "2026-06-16", "2026-07-15")
	f.observe(t, "os-stale-17")
	f.measure(t, "os-stale-17", "2026-06-15", "2026-07-14")
	f.resources(t,
		seed{cloud: "os-stale-16", kind: rtr, id: "r-stale-16", project: "p-1", bound: true, since: old},
		seed{cloud: "os-stale-17", kind: rtr, id: "r-stale-17", project: "p-1", bound: true, since: old},
		seed{
			cloud: "os-stale-17", kind: rtr, id: "r-stale-17-active", project: "p-1", bound: true, since: old,
			lastActive: "2026-06-20",
		},
	)

	// os-pages holds three unbound floating IPs and four unbound routers.
	f.observe(t, "os-pages")
	for i := 1; i <= 4; i++ {
		if i <= 3 {
			f.resources(t, seed{cloud: "os-pages", kind: fip, id: fmt.Sprintf("fip-p%d", i), project: "p-3", since: old})
		}
		f.resources(t, seed{cloud: "os-pages", kind: rtr, id: fmt.Sprintf("r-p%d", i), project: "p-3", since: old})
	}

	// os-empty is observed and holds nothing.
	f.observe(t, "os-empty")

	// os-traffic is measured and never observed. July 29 is not measured, and
	// July 30 is its newest day.
	f.measure(t, "os-traffic", "2026-07-27", "2026-07-28")
	f.measure(t, "os-traffic", "2026-07-30", "2026-07-30")
	f.instanceDay(t, "os-traffic", "2026-07-27", "vm-a", "p-1", 86400, quiet, ptr(int64(1000)))
	f.instanceDay(t, "os-traffic", "2026-07-27", "vm-b", "p-2", 86400, quiet, ptr(int64(500)))
	f.instanceDay(t, "os-traffic", "2026-07-28", "vm-a", "p-1", 86400, nil, nil)
	f.instanceDay(t, "os-traffic", "2026-07-28", "vm-b", "p-2", 86400, quiet, ptr(int64(700)))
	f.instanceDay(t, "os-traffic", "2026-07-30", "vm-a", "p-1", 86400, quiet, ptr(int64(2000)))
	f.instanceDay(t, "os-traffic", "2026-07-30", "vm-c", "p-4", 86400, nil, nil)

	return f
}

func TestReport(t *testing.T) {
	f := newReportFixture(t)

	t.Run("judges each finding at the threshold and a second younger as used", func(t *testing.T) {
		got := judge(t, f.report, filter("os-age"))
		want := map[string]string{
			"fip-unbound": "unbound", "fip-unbound-young": "used",
			"r-quiet": "silent", "r-quiet-young": "used",
			"r-empty": "silent", "r-old-quiet": "silent",
			"fip-busy": "used",
			"fip-lb":   "unmeasured", "fip-lb-young": "used", "fip-lb-active": "used",
			"r-null": "unmeasured", "r-null-active": "used", "r-null-off": "silent",
		}
		if !maps.Equal(got, want) {
			t.Errorf("findings of os-age =\n%v\nwant\n%v", got, want)
		}
	})

	t.Run("names unmeasured for each reason alone and used beside an active day", func(t *testing.T) {
		for cloud, want := range map[string]map[string]string{
			"os-nodays":   {"fip-nodays": "unbound", "r-nodays": "unmeasured", "r-nodays-active": "used"},
			"os-half":     {"r-half": "unmeasured", "r-half-active": "used"},
			"os-halfok":   {"r-halfok": "silent"},
			"os-late":     {"r-late": "unmeasured"},
			"os-stale-16": {"r-stale-16": "silent"},
			"os-stale-17": {"r-stale-17": "unmeasured", "r-stale-17-active": "used"},
		} {
			if got := judge(t, f.report, filter(cloud)); !maps.Equal(got, want) {
				t.Errorf("findings of %s = %v, want %v", cloud, got, want)
			}
		}
	})

	t.Run("serves every member and idle_since per finding", func(t *testing.T) {
		got := usageOf(t, f.report, "os-age", "r-old-quiet")
		want := network.Usage{
			Cloud: "os-age", Kind: network.Router, ResourceID: "r-old-quiet", ProjectID: "p-2",
			Name: "name-r-old-quiet", Finding: network.Silent, Bound: true, BindingSince: old,
			IdleSince:     ptr(time.Date(2026, 6, 11, 0, 0, 0, 0, time.UTC)),
			LastActiveDay: ptr(time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)),
			Instances:     2,
		}
		if fmt.Sprint(describe(got)) != fmt.Sprint(describe(want)) {
			t.Errorf("r-old-quiet =\n%s\nwant\n%s", describe(got), describe(want))
		}

		for id, want := range map[string]string{
			"fip-unbound": judged.Format(time.RFC3339), // binding_since
			"r-quiet":     judged.Format(time.RFC3339), // silent and never active
			"fip-lb":      "",
			"fip-busy":    "",
		} {
			u := usageOf(t, f.report, "os-age", id)
			got := ""
			if u.IdleSince != nil {
				got = u.IdleSince.UTC().Format(time.RFC3339)
			}
			if got != want {
				t.Errorf("idle_since of %s (%s) = %q, want %q", id, u.Finding, got, want)
			}
		}
		if u := usageOf(t, f.report, "os-age", "fip-lb"); u.UnmeasuredPorts != 1 || u.Instances != 0 {
			t.Errorf("fip-lb has %d unmeasured ports and %d instances, want 1 and 0", u.UnmeasuredPorts, u.Instances)
		}
	})

	t.Run("serves the unbound and the silent without a finding", func(t *testing.T) {
		usages, err := f.report.Resources(t.Context(), filter("os-age"), nil, 1000)
		if err != nil {
			t.Fatalf("Resources() error = %v, want nil", err)
		}
		var got []string
		for _, u := range usages {
			got = append(got, string(u.Kind)+"/"+u.ResourceID+" "+string(u.Finding))
		}
		want := []string{
			"floating_ip/fip-unbound unbound",
			"router/r-empty silent", "router/r-null-off silent", "router/r-old-quiet silent", "router/r-quiet silent",
		}
		if !slices.Equal(got, want) {
			t.Errorf("Resources() = %q, want %q", got, want)
		}
	})

	t.Run("filters by project and kind", func(t *testing.T) {
		fl := filter("os-age")
		fl.ProjectID = ptr("p-2")
		fl.Kind = ptr(network.Router)
		got := judge(t, f.report, fl)
		want := map[string]string{"r-old-quiet": "silent", "r-null": "unmeasured", "r-null-active": "used", "r-null-off": "silent"}
		if !maps.Equal(got, want) {
			t.Errorf("findings of p-2's routers = %v, want %v", got, want)
		}
	})

	t.Run("pages across both kinds without a repeat or a gap", func(t *testing.T) {
		all := network.Filter{MinDays: reportMinDays, Now: reportNow}
		whole, err := f.report.Resources(t.Context(), all, nil, 1000)
		if err != nil {
			t.Fatalf("Resources() error = %v, want nil", err)
		}

		var walked []network.Usage
		var after *network.Key
		pages := 0
		for {
			page, err := f.report.Resources(t.Context(), all, after, 2)
			if err != nil {
				t.Fatalf("Resources() error = %v, want nil", err)
			}
			pages++
			walked = append(walked, page...)
			if len(page) < 2 {
				break
			}
			last := page[len(page)-1]
			after = &network.Key{Cloud: last.Cloud, Kind: last.Kind, ResourceID: last.ResourceID}
		}

		if keys(walked) != keys(whole) {
			t.Errorf("the walk over %d pages served\n%s\nwant\n%s", pages, keys(walked), keys(whole))
		}
		if !strings.Contains(keys(whole), "os-pages/floating_ip/fip-p3 os-pages/router/r-p1") {
			t.Errorf("the walk served %s, want both kinds of os-pages", keys(whole))
		}
		if pages < 4 {
			t.Errorf("the walk took %d pages, want more than three", pages)
		}
	})

	t.Run("sums what a walk of every finding counts", func(t *testing.T) {
		all := network.Filter{MinDays: reportMinDays, Now: reportNow}
		sum, err := f.report.Summary(t.Context(), all)
		if err != nil {
			t.Fatalf("Summary() error = %v, want nil", err)
		}

		walked := map[string]*[2]network.Findings{}
		for _, finding := range []network.Finding{network.Unbound, network.Silent, network.Unmeasured, network.Used} {
			fl := all
			fl.Finding = &finding
			usages, err := f.report.Resources(t.Context(), fl, nil, 1000)
			if err != nil {
				t.Fatalf("Resources() error = %v, want nil", err)
			}
			for _, u := range usages {
				key := u.Cloud + "/" + u.ProjectID
				if walked[key] == nil {
					walked[key] = &[2]network.Findings{}
				}
				counts := &walked[key][0]
				if u.Kind == network.Router {
					counts = &walked[key][1]
				}
				switch u.Finding {
				case network.Unbound:
					counts.Unbound++
				case network.Silent:
					counts.Silent++
				case network.Unmeasured:
					counts.Unmeasured++
				case network.Used:
					counts.Used++
				}
			}
		}

		summed := map[string]*[2]network.Findings{}
		for _, p := range sum.Projects {
			if p.FloatingIPs == (network.Findings{}) && p.Routers == (network.Findings{}) {
				continue
			}
			summed[p.Cloud+"/"+p.ProjectID] = &[2]network.Findings{p.FloatingIPs, p.Routers}
		}
		if fmt.Sprint(deref(summed)) != fmt.Sprint(deref(walked)) {
			t.Errorf("Summary() counts\n%v\nwant the walk's\n%v", deref(summed), deref(walked))
		}

		assertCloudsAddUp(t, sum)
		clouds := map[string]network.CloudUsage{}
		for _, c := range sum.Clouds {
			clouds[c.Cloud] = c
		}
		var names []string
		for _, c := range sum.Clouds {
			names = append(names, c.Cloud)
		}
		wantNames := []string{
			"os-age", "os-empty", "os-half", "os-halfok", "os-late", "os-nodays", "os-pages",
			"os-stale-16", "os-stale-17", "os-traffic",
		}
		if !slices.Equal(names, wantNames) {
			t.Errorf("clouds = %q, want %q", names, wantNames)
		}
		if c := clouds["os-empty"]; c.FloatingIPs != (network.Findings{}) || c.Routers != (network.Findings{}) ||
			c.SentBytes != nil || c.ObservedAt == nil || !c.ObservedAt.Equal(reportNow) || c.LastDay != nil {
			t.Errorf("os-empty = %s, want zeros, observed at %s, no sent bytes and no last day", describeCloud(c), reportNow)
		}
		if c := clouds["os-traffic"]; c.SentBytes == nil || *c.SentBytes != 2000 || c.ObservedAt != nil ||
			c.LastDay == nil || c.LastDay.Format(time.DateOnly) != "2026-07-30" {
			t.Errorf("os-traffic = %s, want 2000 sent bytes on 2026-07-30 and no listing", describeCloud(c))
		}

		var traffic []string
		for _, p := range sum.Projects {
			if p.Cloud == "os-traffic" {
				traffic = append(traffic, p.ProjectID+" "+optional(p.SentBytes))
			}
		}
		if want := []string{"p-1 2000", "p-4 null"}; !slices.Equal(traffic, want) {
			t.Errorf("projects of os-traffic = %q, want %q", traffic, want)
		}
	})

	t.Run("lists only the clouds of the project a filter names", func(t *testing.T) {
		summary := func(t *testing.T, project string) network.Summary {
			t.Helper()
			sum, err := f.report.Summary(t.Context(),
				network.Filter{ProjectID: &project, MinDays: reportMinDays, Now: reportNow})
			if err != nil {
				t.Fatalf("Summary() error = %v, want nil", err)
			}
			assertCloudsAddUp(t, sum)
			return sum
		}

		// p-1 holds resources in seven clouds and had an instance on the
		// newest day of os-traffic. os-pages and os-empty are observed and
		// hold nothing of it.
		var names []string
		for _, c := range summary(t, "p-1").Clouds {
			names = append(names, c.Cloud)
		}
		want := []string{
			"os-age", "os-half", "os-halfok", "os-late", "os-nodays", "os-stale-16", "os-stale-17", "os-traffic",
		}
		if !slices.Equal(names, want) {
			t.Errorf("clouds of p-1 = %q, want %q", names, want)
		}

		// p-2 holds routers in os-age alone. It had instances in os-traffic,
		// but none on its newest day.
		sum := summary(t, "p-2")
		var clouds, projects []string
		for _, c := range sum.Clouds {
			clouds = append(clouds, describeCloud(c))
		}
		for _, p := range sum.Projects {
			projects = append(projects, p.Cloud+"/"+p.ProjectID)
		}
		if want := []string{"os-age fip {0 0 0 0} routers {0 2 1 1} sent null"}; !slices.Equal(clouds, want) {
			t.Errorf("clouds of p-2 = %q, want %q", clouds, want)
		}
		if want := []string{"os-age/p-2"}; !slices.Equal(projects, want) {
			t.Errorf("projects of p-2 = %q, want %q", projects, want)
		}
	})

	t.Run("answers an unknown project or cloud with two empty lists", func(t *testing.T) {
		for _, fl := range []network.Filter{
			{ProjectID: ptr("p-unknown"), MinDays: reportMinDays, Now: reportNow},
			{Cloud: ptr("os-unknown"), MinDays: reportMinDays, Now: reportNow},
		} {
			sum, err := f.report.Summary(t.Context(), fl)
			if err != nil {
				t.Fatalf("Summary() error = %v, want nil", err)
			}
			if sum.Projects == nil || sum.Clouds == nil || len(sum.Projects)+len(sum.Clouds) != 0 {
				t.Errorf("Summary() = %+v, want two empty lists", sum)
			}
		}
	})

	t.Run("leaves out an unmeasured day and counts an instance without a value", func(t *testing.T) {
		for _, tc := range []struct {
			project *string
			days    int
			want    []string
		}{
			{
				days: 30,
				want: []string{"2026-07-27 1500 2/0", "2026-07-28 700 2/1", "2026-07-30 2000 2/1"},
			},
			{
				project: ptr("p-1"), days: 30,
				want: []string{"2026-07-27 1000 1/0", "2026-07-28 null 1/1", "2026-07-30 2000 1/0"},
			},
			{
				project: ptr("p-2"), days: 30,
				want: []string{"2026-07-27 500 1/0", "2026-07-28 700 1/0"},
			},
			{days: 2, want: []string{"2026-07-30 2000 2/1"}},
			{project: ptr("p-unknown"), days: 30, want: []string{}},
		} {
			days, billed, err := f.report.Traffic(t.Context(), "os-traffic", tc.project, tc.days, reportNow)
			if err != nil {
				t.Fatalf("Traffic() error = %v, want nil", err)
			}
			if got := trafficLines(days); !slices.Equal(got, tc.want) {
				t.Errorf("Traffic(%s, %d) = %q, want %q", optional(tc.project), tc.days, got, tc.want)
			}
			if billed == nil || len(billed) != 0 {
				t.Errorf("billed months without an engine database = %v, want empty", billed)
			}
		}

		for _, cloud := range []string{"os-unknown", "os-nodays"} {
			days, billed, err := f.report.Traffic(t.Context(), cloud, nil, 30, reportNow)
			if err != nil {
				t.Fatalf("Traffic() error = %v, want nil", err)
			}
			if days == nil || billed == nil || len(days)+len(billed) != 0 {
				t.Errorf("Traffic(%s) = %v, %v, want two empty lists", cloud, days, billed)
			}
		}
	})

	t.Run("calls every judged bound resource unmeasured without the measurement", func(t *testing.T) {
		got := judge(t, f.off, filter("os-age"))
		want := map[string]string{
			"fip-unbound": "unbound", "fip-unbound-young": "used",
			"r-quiet": "unmeasured", "r-quiet-young": "used",
			"r-empty": "unmeasured", "r-old-quiet": "unmeasured",
			"fip-busy": "unmeasured",
			"fip-lb":   "unmeasured", "fip-lb-young": "used", "fip-lb-active": "unmeasured",
			"r-null": "unmeasured", "r-null-active": "unmeasured", "r-null-off": "unmeasured",
		}
		if !maps.Equal(got, want) {
			t.Errorf("findings of os-age without the measurement =\n%v\nwant\n%v", got, want)
		}

		days, _, err := f.off.Traffic(t.Context(), "os-traffic", nil, 30, reportNow)
		if err != nil || days == nil || len(days) != 0 {
			t.Errorf("Traffic() = %v, %v, want no days", days, err)
		}

		sum, err := f.off.Summary(t.Context(), network.Filter{MinDays: reportMinDays, Now: reportNow})
		if err != nil {
			t.Fatalf("Summary() error = %v, want nil", err)
		}
		for _, p := range sum.Projects {
			if p.SentBytes != nil {
				t.Errorf("%s/%s sent %d bytes, want null", p.Cloud, p.ProjectID, *p.SentBytes)
			}
		}
		for _, c := range sum.Clouds {
			if c.SentBytes != nil || c.LastDay != nil || c.Cloud == "os-traffic" {
				t.Errorf("cloud %s, want only observed clouds without sent bytes or a last day", describeCloud(c))
			}
		}
	})

	t.Run("wraps a failed read", func(t *testing.T) {
		pool, err := pgxpool.New(t.Context(), f.db.URL)
		if err != nil {
			t.Fatalf("pgxpool.New() error = %v, want nil", err)
		}
		pool.Close()
		closed := network.New(sqlcgen.New(pool), nil, true)

		_, err = closed.Resources(t.Context(), filter("os-age"), nil, 10)
		assertWrapped(t, err, "listing the network usage: ")
		_, err = closed.Summary(t.Context(), filter("os-age"))
		assertWrapped(t, err, "summing the network usage: ")
		_, _, err = closed.Traffic(t.Context(), "os-age", nil, 30, reportNow)
		assertWrapped(t, err, "reading the newest measured day of os-age: ")
	})
}

// assertCloudsAddUp fails the test unless every entry of Clouds is the sum of
// its entries in Projects.
func assertCloudsAddUp(t *testing.T, sum network.Summary) {
	t.Helper()
	for _, c := range sum.Clouds {
		var fips, routers network.Findings
		var sent *int64
		for _, p := range sum.Projects {
			if p.Cloud != c.Cloud {
				continue
			}
			fips = add(fips, p.FloatingIPs)
			routers = add(routers, p.Routers)
			if p.SentBytes != nil {
				total := *p.SentBytes
				if sent != nil {
					total += *sent
				}
				sent = &total
			}
		}
		if fips != c.FloatingIPs || routers != c.Routers || optional(sent) != optional(c.SentBytes) {
			t.Errorf("cloud %s, want the sum of its projects: fip %v routers %v sent %s",
				describeCloud(c), fips, routers, optional(sent))
		}
	}
}

func assertWrapped(t *testing.T, err error, prefix string) {
	t.Helper()
	if err == nil || !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("error = %v, want one starting with %q", err, prefix)
	}
}

func add(a, b network.Findings) network.Findings {
	return network.Findings{
		Unbound: a.Unbound + b.Unbound, Silent: a.Silent + b.Silent,
		Unmeasured: a.Unmeasured + b.Unmeasured, Used: a.Used + b.Used,
	}
}

// keys renders the resources as cloud/kind/id, in the order served.
func keys(usages []network.Usage) string {
	parts := make([]string, len(usages))
	for i, u := range usages {
		parts[i] = u.Cloud + "/" + string(u.Kind) + "/" + u.ResourceID
	}
	return strings.Join(parts, " ")
}

func trafficLines(days []network.TrafficDay) []string {
	lines := make([]string, len(days))
	for i, d := range days {
		lines[i] = fmt.Sprintf("%s %s %d/%d", d.Day.Format(time.DateOnly), optional(d.SentBytes),
			d.Instances, d.UnmeasuredInstances)
	}
	return lines
}

func describe(u network.Usage) string {
	return fmt.Sprintf("%s %s %s %s %q %s bound=%t since=%s idle=%s last=%s instances=%d unmeasured=%d",
		u.Cloud, u.Kind, u.ResourceID, u.ProjectID, u.Name, u.Finding, u.Bound,
		u.BindingSince.UTC().Format(time.RFC3339), optionalTime(u.IdleSince, time.RFC3339),
		optionalTime(u.LastActiveDay, time.DateOnly), u.Instances, u.UnmeasuredPorts)
}

func describeCloud(c network.CloudUsage) string {
	return fmt.Sprintf("%s fip %v routers %v sent %s", c.Cloud, c.FloatingIPs, c.Routers, optional(c.SentBytes))
}

func deref(m map[string]*[2]network.Findings) map[string][2]network.Findings {
	out := make(map[string][2]network.Findings, len(m))
	for k, v := range m {
		out[k] = *v
	}
	return out
}

func optional[T any](v *T) string {
	if v == nil {
		return "null"
	}
	return fmt.Sprint(*v)
}

func optionalTime(v *time.Time, layout string) string {
	if v == nil {
		return "null"
	}
	return v.UTC().Format(layout)
}
