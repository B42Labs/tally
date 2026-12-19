// Package grafana_test pins the JSON contract of the provisioned dashboards:
// the file set the ConfigMap ships, that every file parses, the fixed uids and
// titles, the datasource each query target names, the template variables the
// expressions read, the quota gauges' reading of an unlimited quota, the
// deleted filter of the two Fleet Overview count panels, the drift note, the
// links of the two Unattached Volumes tables, the project list, the pairs of
// reserved and used capacity and the link of Instance Usage, the idle filter
// and the link of Network Usage, and the limit filters, the project list and
// the three links of Instance Load. Grafana loads
// these files at startup and reports a broken one only in its own log, so without this test a
// truncated file or a renamed datasource reaches a cluster before anyone sees
// it. The test reads the files from disk and needs no Grafana and no cluster.
package grafana_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// dashboardDir holds the files the provisioning ConfigMap generates from.
const dashboardDir = "dashboards"

// datasourceUID is the uid of the provisioned VictoriaMetrics datasource. A
// target naming anything else queries a datasource Grafana does not have and
// renders an error where the panel should be.
const datasourceUID = "victoriametrics"

// sharedVariables are the variables every dashboard filters by. Both are
// multi-select, which is what lets the "All" option expand to the .* the
// expressions match against.
var sharedVariables = []string{"platform", "cloud"}

// dashboards is the full set of provisioned files, each with the uid saved
// links and dashboard links address it by, and the variables it carries beyond
// the shared two.
var dashboards = map[string]struct {
	uid       string
	variables []string
}{
	"fleet-overview.json":       {uid: "tally-fleet-overview"},
	"project-drilldown.json":    {uid: "tally-project-drilldown", variables: []string{"project_id", "api_base"}},
	"ingestion-health.json":     {uid: "tally-ingestion-health"},
	"reconciliation-drift.json": {uid: "tally-reconciliation-drift"},
	"unattached-volumes.json":   {uid: "tally-unattached-volumes", variables: []string{"api_base"}},
	"instance-usage.json":       {uid: "tally-instance-usage", variables: []string{"project_id", "api_base"}},
	"network-usage.json":        {uid: "tally-network-usage", variables: []string{"project_id", "api_base"}},
	"instance-load.json":        {uid: "tally-instance-load", variables: []string{"project_id", "api_base"}},
}

// dashboard is the part of the Grafana model this test asserts over. Every
// other field passes through untouched.
type dashboard struct {
	UID        string  `json:"uid"`
	Title      string  `json:"title"`
	Panels     []panel `json:"panels"`
	Templating struct {
		List []templateVar `json:"list"`
	} `json:"templating"`
}

type templateVar struct {
	Name    string `json:"name"`
	Multi   bool   `json:"multi"`
	Query   string `json:"query"`
	Refresh int    `json:"refresh"`
}

// panel carries a nested panel list of its own: a row panel holds the panels
// below it once the row is collapsed.
type panel struct {
	Title   string   `json:"title"`
	Type    string   `json:"type"`
	Panels  []panel  `json:"panels"`
	Targets []target `json:"targets"`
	// Options.Content is the Markdown a text panel shows. Every other panel
	// leaves it empty.
	Options struct {
		Content string `json:"content"`
	} `json:"options"`
	FieldConfig struct {
		Defaults struct {
			Mappings []valueMapping `json:"mappings"`
			// Links are the data links a table row or a point carries.
			Links []dataLink `json:"links"`
		} `json:"defaults"`
	} `json:"fieldConfig"`
}

type target struct {
	RefID      string `json:"refId"`
	Expr       string `json:"expr"`
	Datasource struct {
		UID string `json:"uid"`
	} `json:"datasource"`
}

// dataLink is one data link of a panel's field config.
type dataLink struct {
	URL string `json:"url"`
}

// valueMapping is one mapping of a panel's field config. Its options stay raw,
// because a value mapping keys them by value and a range mapping carries one
// object of another shape.
type valueMapping struct {
	Type    string                     `json:"type"`
	Options map[string]json.RawMessage `json:"options"`
}

func TestDashboardDirectory(t *testing.T) {
	t.Run("holds exactly the provisioned files", func(t *testing.T) {
		// The ConfigMap generator ships the whole directory, so a file that is
		// added without a test is provisioned without one too, and a file that is
		// renamed leaves the dashboard it stood for missing from Grafana.
		entries, err := os.ReadDir(dashboardDir)
		if err != nil {
			t.Fatalf("reading %s: %v", dashboardDir, err)
		}

		present := make(map[string]bool, len(entries))
		for _, entry := range entries {
			present[entry.Name()] = true
		}

		var missing, unexpected []string
		for name := range dashboards {
			if !present[name] {
				missing = append(missing, name)
			}
		}
		for name := range present {
			if _, known := dashboards[name]; !known {
				unexpected = append(unexpected, name)
			}
		}
		slices.Sort(missing)
		slices.Sort(unexpected)

		if len(missing) > 0 {
			t.Errorf("%s is missing %v", dashboardDir, missing)
		}
		if len(unexpected) > 0 {
			t.Errorf("%s holds %v, which no test pins", dashboardDir, unexpected)
		}
	})
}

func TestDashboards(t *testing.T) {
	for name, want := range dashboards {
		t.Run(name, func(t *testing.T) {
			// A file that does not parse fails here, with the position
			// encoding/json reports. Grafana would skip it just as silently.
			d := load(t, name)

			t.Run("carries its fixed uid and a title", func(t *testing.T) {
				if d.UID != want.uid {
					t.Errorf("uid = %q, want %q; a changed uid breaks every saved link", d.UID, want.uid)
				}
				if d.Title == "" {
					t.Error("title is empty, so the dashboard list shows the file under no name")
				}
			})

			t.Run("queries VictoriaMetrics from every target", func(t *testing.T) {
				var targets int
				for _, p := range flatten(d.Panels) {
					targets += len(p.Targets)
					for _, tgt := range p.Targets {
						if tgt.Datasource.UID != datasourceUID {
							t.Errorf("panel %q target %q names datasource uid %q, want %q",
								p.Title, tgt.RefID, tgt.Datasource.UID, datasourceUID)
						}
					}
				}
				if targets == 0 {
					t.Error("no panel carries a query target, so the dashboard renders nothing")
				}
			})

			t.Run("declares the variables its expressions read", func(t *testing.T) {
				declared := make(map[string]templateVar, len(d.Templating.List))
				for _, v := range d.Templating.List {
					declared[v.Name] = v
				}

				for _, variable := range sharedVariables {
					v, ok := declared[variable]
					if !ok {
						t.Errorf("no %q variable, so the panels filter by an unresolved $%s", variable, variable)
						continue
					}
					if !v.Multi {
						t.Errorf("variable %q is not multi-select, so it cannot expand to more than one value", variable)
					}
				}
				for _, variable := range want.variables {
					if _, ok := declared[variable]; !ok {
						t.Errorf("no %q variable, so the panels filter by an unresolved $%s", variable, variable)
					}
				}
			})
		})
	}
}

func TestProjectDrilldown(t *testing.T) {
	t.Run("reads the project list from a per-project series", func(t *testing.T) {
		// label_values scans every series its matcher selects, and refresh 2
		// re-runs it on every time range change. The per-resource series are the
		// wrong thing to scan: openstack_nova_server_status carries one series
		// per instance and openstack_cinder_volume_status one per volume, and
		// four of the nova labels change on reboot, migration and address
		// reassignment, so the set over the dashboard window is a multiple of
		// the fleet rather than equal to it. The limits gauge carries one
		// series per project, which is the list the dropdown wants.
		const want = "label_values(openstack_nova_limits_instances_used, tenant_id)"

		d := load(t, "project-drilldown.json")

		for _, v := range d.Templating.List {
			if v.Name != "project_id" {
				continue
			}
			if v.Query != want {
				t.Errorf("project_id query = %q, want %q", v.Query, want)
			}
			// Refresh 1 re-reads the list on dashboard load alone, so a project
			// that first appears in another time range stays out of the list
			// until the page is reloaded.
			if v.Refresh != 2 {
				t.Errorf("project_id refresh = %d, want 2, which re-reads the list when the time range changes", v.Refresh)
			}
			return
		}
		t.Error("project-drilldown.json declares no project_id variable")
	})
}

func TestFleetOverview(t *testing.T) {
	t.Run("leaves deleted resources out of the counts", func(t *testing.T) {
		// The projection keeps a row per deleted resource, so a count over every
		// state draws a deleted bar and a deleted line that only grow and flatten
		// the live counts against the bottom of the axis.
		const liveFilter = `state!="deleted"`

		panels := flatten(load(t, "fleet-overview.json").Panels)
		for _, title := range []string{"Resources by type and state", "Resource count trend"} {
			t.Run(title, func(t *testing.T) {
				i := slices.IndexFunc(panels, func(p panel) bool { return p.Title == title })
				if i < 0 {
					t.Fatalf("fleet-overview.json carries no %s panel", title)
				}
				if len(panels[i].Targets) == 0 {
					t.Fatalf("%s carries no query target, so nothing pins its %s filter", title, liveFilter)
				}
				for _, tgt := range panels[i].Targets {
					if !strings.Contains(tgt.Expr, liveFilter) {
						t.Errorf("%s target %q carries no %s, so it counts every deleted resource the projection keeps:\n%s",
							title, tgt.RefID, liveFilter, tgt.Expr)
					}
				}
			})
		}
	})
}

func TestQuotaUsageReadsUnlimitedQuotas(t *testing.T) {
	// The nova limits collector reports an unlimited quota as -1, and used
	// over -1 is a negative ratio the gauge renders as -7200%. Each target
	// keeps the ratio where the max is positive and returns the max itself
	// where it is -1, and the mapping turns that -1 into text.
	panels := flatten(load(t, "project-drilldown.json").Panels)
	i := slices.IndexFunc(panels, func(p panel) bool { return p.Title == "Quota usage" })
	if i < 0 {
		t.Fatal("project-drilldown.json carries no Quota usage panel")
	}
	quota := panels[i]

	if len(quota.Targets) != 3 {
		t.Errorf("Quota usage carries %d targets, want the three of instances, vcpus and memory", len(quota.Targets))
	}
	for _, tgt := range quota.Targets {
		// Without the guard on a positive max the ratio over -1 is a result of
		// its own, and the or never reaches the clause that returns -1.
		for _, want := range []string{"> 0)", "== -1)"} {
			if !strings.Contains(tgt.Expr, want) {
				t.Errorf("Quota usage target %q carries no %q, so an unlimited quota renders as a negative percentage:\n%s",
					tgt.RefID, want, tgt.Expr)
			}
		}
		// A project unlimited in two regions that share a Keystone, or scraped
		// by two exporter targets, reports -1 twice, and summed that is -2,
		// which neither clause returns. max is -1 only where every series is.
		if !strings.Contains(tgt.Expr, "or (max(") {
			t.Errorf("Quota usage target %q compares no max() to -1, so a project that reports -1 in two series sums to -2 and reads No data:\n%s",
				tgt.RefID, tgt.Expr)
		}
		// The cloud variable defaults to All, so a project unlimited in one cloud
		// and limited in another reaches the ratio on the default view. Summed,
		// a max of -1 and one of 20 are 19, and 45 used over that reads 237 %.
		// The ratio keeps the series whose max is not -1, in the used sum and
		// in the max sum alike. The and pairs each used series with the max of
		// its own target: two exporter targets of one installation carry the
		// same cloud label, so a match on cloud and tenant_id alone keeps the
		// 45 used of an unlimited target next to the 5 of a limited one, and
		// 50 over 20 reads 250 %.
		for _, want := range []string{"} and (openstack_nova_limits_", "} >= 0)) / (sum(", "} >= 0) > 0)"} {
			if !strings.Contains(tgt.Expr, want) {
				t.Errorf("Quota usage target %q carries no %q, so an unlimited quota is summed into the ratio of a limited one:\n%s",
					tgt.RefID, want, tgt.Expr)
			}
		}
	}

	var text string
	for _, m := range quota.FieldConfig.Defaults.Mappings {
		raw, ok := m.Options["-1"]
		if m.Type != "value" || !ok {
			continue
		}
		var option struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &option); err != nil {
			t.Fatalf("parsing the mapping of -1: %v", err)
		}
		text = option.Text
	}
	if text != "unlimited" {
		t.Errorf("Quota usage maps -1 to %q, want \"unlimited\"", text)
	}
}

func TestReconciliationDrift(t *testing.T) {
	t.Run("keeps the note that reads the drift numbers", func(t *testing.T) {
		// The panel is what tells an operator that a created or deleted count is a
		// missed event rather than routine reconciliation work.
		const note = "investigate before period finalization"

		raw := read(t, "reconciliation-drift.json")

		if !bytes.Contains(raw, []byte(note)) {
			t.Errorf("reconciliation-drift.json carries no %q", note)
		}
	})

	t.Run("says what a refreshed count is", func(t *testing.T) {
		// The first panel draws refreshed beside the other actions, and the
		// drift alert leaves it out. Without the note an operator reads a load
		// balancer that gained a listener as a missed event.
		const refreshed = "`refreshed`"

		var text string
		for _, p := range load(t, "reconciliation-drift.json").Panels {
			if p.Type == "text" {
				text += p.Options.Content
			}
		}

		for _, want := range []string{"investigate before period finalization", refreshed} {
			if !strings.Contains(text, want) {
				t.Errorf("the text panel of reconciliation-drift.json carries no %q:\n%s", want, text)
			}
		}
	})
}

func TestUnattachedVolumes(t *testing.T) {
	t.Run("links both project tables to the volumes of the row's project", func(t *testing.T) {
		// The dashboard carries sums per project alone, so the link is the way
		// from a row to the volumes behind it. A link that drops the cloud or
		// the project lists the volumes of every project instead.
		const link = "${api_base}/api/v1/reports/unattached-volumes" +
			"?cloud=${__data.fields.cloud}&project_id=${__data.fields.project_id}"

		panels := flatten(load(t, "unattached-volumes.json").Panels)
		for _, title := range []string{"Projects by unattached capacity", "Projects by rated cost"} {
			i := slices.IndexFunc(panels, func(p panel) bool { return p.Title == title })
			if i < 0 {
				t.Errorf("unattached-volumes.json carries no %s panel", title)
				continue
			}
			links := panels[i].FieldConfig.Defaults.Links
			if !slices.ContainsFunc(links, func(l dataLink) bool { return l.URL == link }) {
				t.Errorf("%s links to %v, want %s", title, links, link)
			}
		}
	})
}

func TestInstanceUsage(t *testing.T) {
	d := load(t, "instance-usage.json")
	panels := flatten(d.Panels)
	find := func(t *testing.T, title string) panel {
		t.Helper()

		i := slices.IndexFunc(panels, func(p panel) bool { return p.Title == title })
		if i < 0 {
			t.Fatalf("instance-usage.json carries no %s panel", title)
		}
		return panels[i]
	}

	t.Run("links the project table to the instances of the row's project", func(t *testing.T) {
		// The gauges carry sums per project alone, as those of the unattached
		// volumes do.
		const link = "${api_base}/api/v1/reports/instance-usage" +
			"?cloud=${__data.fields.cloud}&project_id=${__data.fields.project_id}"

		links := find(t, "Projects by cost of idle and oversized instances").FieldConfig.Defaults.Links
		if !slices.ContainsFunc(links, func(l dataLink) bool { return l.URL == link }) {
			t.Errorf("the project table links to %v, want %s", links, link)
		}
	})

	t.Run("offers several projects, read off the gauges themselves", func(t *testing.T) {
		// Read off the exporter's nova series, the list would be empty on a
		// deployment that measures instances and runs no database exporter.
		i := slices.IndexFunc(d.Templating.List, func(v templateVar) bool { return v.Name == "project_id" })
		if i < 0 {
			t.Fatal("instance-usage.json carries no project_id variable")
		}
		const query = "label_values(tally_instance_usage_candidates, project_id)"
		if v := d.Templating.List[i]; !v.Multi || v.Query != query {
			t.Errorf("project_id has multi %t and the query %q, want true and %q", v.Multi, v.Query, query)
		}
	})

	t.Run("draws the reserved beside the used capacity", func(t *testing.T) {
		for title, series := range map[string][]string{
			"Reserved and used vCPUs":  {"tally_instance_usage_reserved_vcpus{", "tally_instance_usage_used_vcpus{"},
			"Reserved and used memory": {"tally_instance_usage_reserved_ram_gb{", "tally_instance_usage_used_ram_gb{"},
		} {
			targets := find(t, title).Targets
			if len(targets) != len(series) {
				t.Errorf("%s draws %d queries, want %d", title, len(targets), len(series))
				continue
			}
			for i, want := range series {
				if !strings.Contains(targets[i].Expr, want) {
					t.Errorf("query %d of %s is %q, want it to read %s}", i, title, targets[i].Expr, want)
				}
			}
		}
	})
}

func TestNetworkUsage(t *testing.T) {
	panels := flatten(load(t, "network-usage.json").Panels)
	find := func(t *testing.T, title string) panel {
		t.Helper()

		i := slices.IndexFunc(panels, func(p panel) bool { return p.Title == title })
		if i < 0 {
			t.Fatalf("network-usage.json carries no %s panel", title)
		}
		return panels[i]
	}

	t.Run("links the project table to the resources of the row's project", func(t *testing.T) {
		// The gauges carry sums per project alone, so the link is the way from
		// a row to the addresses and routers behind it. A link that drops the
		// cloud or the project lists those of every project instead.
		const link = "${api_base}/api/v1/reports/network-usage" +
			"?cloud=${__data.fields.cloud}&project_id=${__data.fields.project_id}"

		links := find(t, "Projects by idle floating IPs").FieldConfig.Defaults.Links
		if !slices.ContainsFunc(links, func(l dataLink) bool { return l.URL == link }) {
			t.Errorf("the project table links to %v, want %s", links, link)
		}
	})

	t.Run("counts the unbound and the silent resources as idle", func(t *testing.T) {
		// The list the table links to serves these two findings when it names
		// none, so a panel that counted another one would disagree with it.
		// Unmeasured is a resource the report could not judge, and used one
		// that is not idle.
		const idle = `finding=~"unbound|silent"`

		for _, title := range []string{"Idle floating IPs", "Idle routers", "Projects by idle floating IPs"} {
			targets := find(t, title).Targets
			if len(targets) == 0 {
				t.Errorf("%s carries no query target, so nothing pins its %s filter", title, idle)
			}
			for _, tgt := range targets {
				if !strings.Contains(tgt.Expr, idle) {
					t.Errorf("%s target %q carries no %s:\n%s", title, tgt.RefID, idle, tgt.Expr)
				}
			}
		}
	})
}

func TestInstanceLoad(t *testing.T) {
	d := load(t, "instance-load.json")
	panels := flatten(d.Panels)
	find := func(t *testing.T, title string) panel {
		t.Helper()

		i := slices.IndexFunc(panels, func(p panel) bool { return p.Title == title })
		if i < 0 {
			t.Fatalf("instance-load.json carries no %s panel", title)
		}
		return panels[i]
	}

	t.Run("links each project table to the instances behind the row", func(t *testing.T) {
		// The gauges carry sums per project alone, so the link is the way from
		// a row to the instances behind it. The two I/O tables link to the
		// ranking by the rate they sum.
		const project = "?cloud=${__data.fields.cloud}&project_id=${__data.fields.project_id}"
		for title, link := range map[string]string{
			"Projects by instances at the limit": "${api_base}/api/v1/reports/instance-load" + project,
			"Projects by disk I/O":               "${api_base}/api/v1/reports/instance-load/io" + project + "&by=disk",
			"Projects by network I/O":            "${api_base}/api/v1/reports/instance-load/io" + project + "&by=network",
		} {
			links := find(t, title).FieldConfig.Defaults.Links
			if !slices.ContainsFunc(links, func(l dataLink) bool { return l.URL == link }) {
				t.Errorf("%s links to %v, want %s", title, links, link)
			}
		}
	})

	t.Run("offers several projects, read off the gauges themselves", func(t *testing.T) {
		i := slices.IndexFunc(d.Templating.List, func(v templateVar) bool { return v.Name == "project_id" })
		if i < 0 {
			t.Fatal("instance-load.json carries no project_id variable")
		}
		const query = "label_values(tally_instance_load_instances, project_id)"
		if v := d.Templating.List[i]; !v.Multi || v.Query != query {
			t.Errorf("project_id has multi %t and the query %q, want true and %q", v.Multi, v.Query, query)
		}
	})

	t.Run("counts an instance at the limit of both under each limit", func(t *testing.T) {
		// The gauge counts such an instance under both alone, so a panel that
		// read cpu or memory by itself would miss it.
		for title, filter := range map[string]string{
			"At the CPU limit":    `reason=~"cpu|both"`,
			"At the memory limit": `reason=~"memory|both"`,
		} {
			targets := find(t, title).Targets
			if len(targets) == 0 {
				t.Errorf("%s carries no query target, so nothing pins its %s filter", title, filter)
			}
			for _, tgt := range targets {
				if !strings.Contains(tgt.Expr, filter) {
					t.Errorf("%s target %q carries no %s:\n%s", title, tgt.RefID, filter, tgt.Expr)
				}
			}
		}
	})
}

// load reads and decodes one dashboard file.
func load(t *testing.T, name string) dashboard {
	t.Helper()

	var d dashboard
	if err := json.Unmarshal(read(t, name), &d); err != nil {
		t.Fatalf("parsing %s: %v", filepath.Join(dashboardDir, name), err)
	}
	return d
}

// read returns the raw bytes of one dashboard file.
func read(t *testing.T, name string) []byte {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(dashboardDir, name))
	if err != nil {
		t.Fatalf("reading the dashboard: %v", err)
	}
	return raw
}

// flatten returns every panel of the dashboard, including the ones a row panel
// nests under itself.
func flatten(panels []panel) []panel {
	all := make([]panel, 0, len(panels))
	for _, p := range panels {
		all = append(all, p)
		all = append(all, flatten(p.Panels)...)
	}
	return all
}
