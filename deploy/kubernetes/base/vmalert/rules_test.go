// This file pins what turns a metric into a page. Every one of these fails
// quietly: a rule dropped in an edit leaves the condition it watched unwatched
// and nothing reports the gap, a runbook annotation naming a page that was
// renamed hands whoever is woken at 03:00 a dead link, and a discovered scrape
// job added without an absent clause is a job nobody hears about once it
// resolves to no targets. Whether the expressions parse is what
// `make check-alerting` answers, by loading both rules files into the vmalert
// binary the cluster runs; this test reads the YAML from disk and needs no
// cluster.
package vmalert_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	rulesFile  = "rules.yaml"
	scrapeFile = "../victoriametrics/scrape.yaml"
	// The rule over the discovered scrape jobs, in a file of its own because an
	// overlay replaces it together with its scrape config.
	scrapeRulesFile = "scrape-rules.yaml"
	// The page an annotation names is read from runbookDir under the repository
	// root, which is four levels up from this directory.
	repoRoot = "../../../.."

	// A notification carries the annotation as it stands, so the runbook is the
	// published URL of the page rather than a path only a checkout resolves.
	// The address is built from the origin the site is published under, the
	// base the site configuration serves it at and the directory the pages are
	// read from, rather than repeated as a literal beside them: the two halves
	// of the check are then one string, and a page that moves or a site that
	// moves fails here instead of 404ing in a notification.
	siteOrigin = "https://b42labs.github.io"
	// Where a runbook page is read from in this repository, one file per alert.
	runbookDir = "docs/how-to/alerts"
	// The site configuration, under the repository root, which decides both the
	// path the site is served under and whether its pages carry an extension.
	configFile = "docs/.vitepress/config.mts"

	// The two rules over the scrape config, the job TallyExporterServiceSilent
	// selects, the pair the anomaly rule is split into, and the rule that
	// watches that pair.
	targetDownAlert   = "TallyScrapeTargetDown"
	jobMissingAlert   = "TallyScrapeJobMissing"
	exporterJob       = "openstack-db-exporter"
	anomalyAlert      = "TallyResourceCountAnomaly"
	coverageAlert     = "TallyRecordedSeriesMissing"
	recordedSeries    = "tally:current_resources:sum"
	rawResourceSeries = "tally_current_resources"
	// The resources the projection still holds. A deleted one keeps its row
	// under state deleted.
	liveResourceSeries = `tally_current_resources{state!="deleted"}`
	// The drift rule and the corrections it sums: every action but the
	// refreshes, which only a sync delivers and no lost event explains.
	driftAlert    = "TallyReconciliationDriftHigh"
	driftSelector = `tally_sync_resources_reconciled_total{action!="refreshed"}`
)

// alerts is the rule set in the order rules.yaml carries it, without the one
// rule scrape-rules.yaml carries. The order is
// asserted rather than the set alone, so a rule that is moved out of the block
// its comment explains is noticed.
var alerts = []string{
	"TallyCloudEventsSilent",
	"TallyEventsRejected",
	"TallySyncErrors",
	"TallySyncStale",
	"TallyReconciliationDriftHigh",
	"TallyCollectorBufferAging",
	"TallyResourceCountAnomaly",
	"TallyRecordedSeriesMissing",
	"TallyScrapeTargetDown",
	"TallyExporterServiceSilent",
	"TallyBudgetShareCrossed",
	"TallyBudgetExceeded",
	"TallyProjectCostAnomaly",
	"TallyCostToDateStale",
}

// costAlerts are the rules over the cost gauges the Reporting API exports,
// with the severity each one routes by. Both budget rules and the stale
// snapshot rule warn, and the trend rule is info.
var costAlerts = map[string]string{
	"TallyBudgetShareCrossed": "warning",
	"TallyBudgetExceeded":     "warning",
	"TallyProjectCostAnomaly": "info",
	"TallyCostToDateStale":    "warning",
}

// costSeriesRe finds every selector of a cost gauge in an expression, and
// maxCostSeriesRe every one that a max aggregation wraps. A per-project gauge
// counts only under max by, because a max without a by clause folds every
// project into one series; a deployment-wide tally_cost_ gauge counts with or
// without one.
var (
	costSeriesRe    = regexp.MustCompile(`tally_(?:project|cost)_[a-z_]+`)
	maxCostSeriesRe = regexp.MustCompile(`max\s+by\s*\([^)]*\)\s*\(\s*tally_project_[a-z_]+\s*\)` +
		`|max(?:\s+by\s*\([^)]*\))?\s*\(\s*tally_cost_[a-z_]+\s*\)`)
)

// criticalAlerts are the ones of rules.yaml a deployment's Alertmanager repeats
// on the short interval and that carry a runbook. Severity decides what wakes a
// person, so which rules hold it is a decision of this repository rather than a
// detail. The rule of scrape-rules.yaml is critical too, which
// TestScrapeRulesCarryTheAbsenceRuleAlone pins.
var criticalAlerts = []string{
	"TallyCloudEventsSilent",
	"TallyExporterServiceSilent",
	"TallyScrapeTargetDown",
	"TallySyncStale",
}

// baseRe captures the path VitePress serves the site under, and cleanURLsRe
// matches the setting that publishes a page without the .html extension. Both
// are read from the site configuration rather than assumed, because the
// annotation is a URL of that site: a base that is renamed, or cleanUrls
// turned off, moves every published runbook away from the address the five
// critical alerts hand the on-call.
//
// Both are anchored to the start of a line, because they run over the raw bytes
// of a TypeScript file where a comment is bytes like any other. A setting is
// usually turned off by commenting the old line out and writing the new one
// beside it, and unanchored patterns would keep matching the line that no
// longer configures anything.
var (
	baseRe      = regexp.MustCompile(`(?m)^[ \t]*base:\s*'([^']*)',`)
	cleanURLsRe = regexp.MustCompile(`(?m)^[ \t]*cleanUrls:\s*true,`)
)

// The headings a runbook answers with. A page that is linked from a critical
// alert and stops at a description leaves the reader where the alert did.
var runbookHeadings = []string{"## Symptom", "## Impact on billing", "## First checks"}

// absentJobRe finds every job an absent() clause over up names.
var absentJobRe = regexp.MustCompile(`absent\(up\{job="([^"]+)"\}\)`)

type ruleFile struct {
	Groups []group `yaml:"groups"`
}

type group struct {
	Name     string `yaml:"name"`
	Interval string `yaml:"interval"`
	Rules    []rule `yaml:"rules"`
}

// rule is either an alerting rule, which names an Alert, or a recording rule,
// which names a Record. Only one of the two is ever set.
type rule struct {
	Alert       string            `yaml:"alert"`
	Record      string            `yaml:"record"`
	Expr        string            `yaml:"expr"`
	For         string            `yaml:"for"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
}

func TestRuleGroup(t *testing.T) {
	groups := groupsIn(t, rulesFile)

	// vmalert evaluates every group on its own timer, and a second group would
	// evaluate on a timer this test says nothing about.
	if len(groups) != 1 {
		t.Fatalf("%s declares %d groups, want 1", rulesFile, len(groups))
	}
	if got := groups[0].Name; got != "tally" {
		t.Errorf("group name = %q, want %q", got, "tally")
	}
	if got := groups[0].Interval; got != "1m" {
		t.Errorf("group interval = %q, want %q; the interval is how long a condition may hold before the first evaluation sees it", got, "1m")
	}
}

func TestRulesAreTheOnesThisRepositoryDecidedOn(t *testing.T) {
	got := alertNames(t)

	if !slices.Equal(got, alerts) {
		t.Fatalf("%s carries\n  %v\nwant\n  %v\na rule removed here stops watching what it watched, and nothing else reports that it is gone",
			rulesFile, got, alerts)
	}
}

func TestEveryRuleTellsAReaderWhatHappened(t *testing.T) {
	severities := []string{"critical", "warning", "info"}

	for _, r := range alertRules(t) {
		// An unknown severity routes as if it had none: Alertmanager's tree
		// matches severity="critical" and falls through to the root for the
		// rest, so a typo turns a page into a four-hour repeat interval.
		if !slices.Contains(severities, r.Labels["severity"]) {
			t.Errorf("%s has severity %q, want one of %v; an unmatched severity takes the root route's repeat interval", r.Alert, r.Labels["severity"], severities)
		}
		// The summary is what a receiver renders. Without one, a notification
		// carries the alert name and the labels alone.
		if strings.TrimSpace(r.Annotations["summary"]) == "" {
			t.Errorf("%s carries no summary, so a notification of it says no more than its name", r.Alert)
		}
	}
}

func TestCriticalRules(t *testing.T) {
	all := alertRules(t)

	t.Run("are the ones that wake someone", func(t *testing.T) {
		var got []string
		for _, r := range all {
			if r.Labels["severity"] == "critical" {
				got = append(got, r.Alert)
			}
		}
		slices.Sort(got)

		if !slices.Equal(got, criticalAlerts) {
			t.Fatalf("critical rules are\n  %v\nwant\n  %v\nseverity is what Alertmanager's short repeat interval matches on",
				got, criticalAlerts)
		}
	})

	t.Run("link a runbook that answers", func(t *testing.T) {
		base := siteBase(t)

		for _, r := range slices.Concat(all, scrapeRules(t)) {
			if r.Labels["severity"] != "critical" {
				continue
			}

			want := siteOrigin + base + strings.TrimPrefix(runbookDir, "docs/") + "/" + r.Alert
			got := r.Annotations["runbook"]
			if got != want {
				t.Errorf("%s links runbook %q, want %q", r.Alert, got, want)
				continue
			}

			path := filepath.Join(repoRoot, filepath.FromSlash(runbookDir), r.Alert+".md")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Errorf("%s links %s, which does not read, so the alert hands its reader a dead link: %v", r.Alert, path, err)
				continue
			}
			for _, heading := range runbookHeadings {
				if !strings.Contains(string(raw), heading) {
					t.Errorf("%s has no %q section, so the alert it answers for leaves the reader where it found them", got, heading)
				}
			}
		}
	})
}

func TestScrapeRulesCarryTheAbsenceRuleAlone(t *testing.T) {
	// An overlay replaces this file together with its scrape config, so a
	// second rule here would be replaced with it, and an overlay that writes
	// its own absent list would drop that rule without a word.
	groups := groupsIn(t, scrapeRulesFile)
	if len(groups) != 1 {
		t.Fatalf("%s declares %d groups, want 1", scrapeRulesFile, len(groups))
	}
	g := groups[0]
	if g.Name != "tally-scrape" {
		t.Errorf("group name = %q, want %q", g.Name, "tally-scrape")
	}
	if g.Interval != "1m" {
		t.Errorf("group interval = %q, want %q, the interval of the group in %s", g.Interval, "1m", rulesFile)
	}
	if len(g.Rules) != 1 || g.Rules[0].Alert != jobMissingAlert {
		t.Fatalf("%s carries %+v, want the one alerting rule %s", scrapeRulesFile, g.Rules, jobMissingAlert)
	}

	r := g.Rules[0]
	if r.Labels["severity"] != "critical" {
		t.Errorf("%s has severity %q, want \"critical\": a discovered job gone entirely takes its series with it", r.Alert, r.Labels["severity"])
	}
	if strings.TrimSpace(r.Annotations["summary"]) == "" {
		t.Errorf("%s carries no summary, so a notification of it says no more than its name", r.Alert)
	}
	want := siteOrigin + siteBase(t) + strings.TrimPrefix(runbookDir, "docs/") + "/" + r.Alert
	if got := r.Annotations["runbook"]; got != want {
		t.Errorf("%s links runbook %q, want %q", r.Alert, got, want)
	}
}

func TestScrapeJobsAreCovered(t *testing.T) {
	// The rules that read the scrape config rather than a metric. A target that
	// stops answering is TallyScrapeTargetDown's whatever its job, a discovered
	// job that resolves to nothing is reported by a clause of
	// TallyScrapeJobMissing naming it, a clause naming a job the scrape config
	// does not declare fires for as long as the cluster runs, and one naming a
	// static job can never fire. Neither the scrape nor the rules fail on their
	// own.
	var cfg struct {
		ScrapeConfigs []struct {
			JobName      string           `yaml:"job_name"`
			KubernetesSD []map[string]any `yaml:"kubernetes_sd_configs"`
		} `yaml:"scrape_configs"`
	}
	raw, err := os.ReadFile(scrapeFile)
	if err != nil {
		t.Fatalf("reading %s: %v", scrapeFile, err)
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parsing %s: %v", scrapeFile, err)
	}
	if len(cfg.ScrapeConfigs) == 0 {
		t.Fatalf("%s declares no scrape jobs, so this test would assert over nothing", scrapeFile)
	}

	byName := map[string]rule{}
	for _, r := range slices.Concat(alertRules(t), scrapeRules(t)) {
		byName[r.Alert] = r
	}
	targetDown := byName[targetDownAlert].Expr
	jobMissing := byName[jobMissingAlert].Expr
	exporterSilent := byName["TallyExporterServiceSilent"].Expr

	// Every target of the scrape config is one the deployment chose to scrape.
	// A job list here only repeated scrape.yaml, and a job added there without
	// being named here was a target nobody heard about once it stopped
	// answering.
	if got := strings.TrimSpace(targetDown); got != "up == 0" {
		t.Errorf("%s in %s is %q, want \"up == 0\", which reads every target of %s whatever its job is called",
			targetDownAlert, rulesFile, got, scrapeFile)
	}

	declared := map[string]bool{}
	var discovered []string
	for _, job := range cfg.ScrapeConfigs {
		declared[job.JobName] = true
		if len(job.KubernetesSD) > 0 {
			discovered = append(discovered, job.JobName)
		}
	}
	var named []string
	for _, match := range absentJobRe.FindAllStringSubmatch(jobMissing, -1) {
		named = append(named, match[1])
	}
	// A discovered job that resolves to no targets emits no up series at all
	// rather than up == 0, so TallyScrapeTargetDown stays silent and absent()
	// is what sees it. A static target emits up whether it answers or not, so
	// a clause naming a static job can never fire.
	for _, job := range named {
		switch {
		case !declared[job]:
			t.Errorf("%s in %s carries absent(up{job=%q}), a job %s does not declare, so the clause fires for as long as the cluster runs",
				jobMissingAlert, scrapeRulesFile, job, scrapeFile)
		case !slices.Contains(discovered, job):
			t.Errorf("%s in %s carries absent(up{job=%q}), a static job of %s, whose target emits up whether it answers or not, so the clause can never fire",
				jobMissingAlert, scrapeRulesFile, job, scrapeFile)
		}
	}
	for _, job := range discovered {
		if !slices.Contains(named, job) {
			t.Errorf("%s in %s has no absent(up{job=%q}), so the discovered job resolving to no targets is reported by nothing",
				jobMissingAlert, scrapeRulesFile, job)
		}
	}
	if !slices.Equal(named, discovered) {
		t.Errorf("%s in %s names the jobs %v, want %v, the discovered jobs of %s in its order",
			jobMissingAlert, scrapeRulesFile, named, discovered, scrapeFile)
	}

	// TallyExporterServiceSilent pins one job on both sides of every `unless`,
	// and it is the only rule watching for an exporter that answers a scrape
	// with a whole service missing. Renamed in the scrape config alone, that
	// selector matches no series: every branch has an empty left side, the `or`
	// chain returns nothing, and the rule can never fire again. It stays a legal
	// expression, so `make check-alerting` reports nothing either.
	selector := fmt.Sprintf("job=%q", exporterJob)
	if !strings.Contains(exporterSilent, selector) {
		t.Errorf("TallyExporterServiceSilent no longer selects %s, so this test asserts nothing about the job %s declares",
			selector, scrapeFile)
	}
	if !declared[exporterJob] {
		t.Errorf("%s declares no job %q while TallyExporterServiceSilent selects it, so the rule matches no series and the short invoice it exists to prevent goes unreported",
			scrapeFile, exporterJob)
	}
}

// TestTheAnomalyRuleReadsARecordedSeries pins the pair that keeps the baseline
// off the raw series, and the third rule that watches the pair. Aggregated
// inline, the baseline made the store repeat that aggregation once per step of
// the seven-day window on every minute evaluation, against the single replica
// that also serves Grafana and the Reporting API. Reading the record instead put
// both sides of the comparison behind vmalert's -remoteWrite.url: a queue that
// overflows leaves a hole in the recorded series, the anomaly rule returns
// nothing on every evaluation, and legal, silent and never firing is what that
// looks like from outside. The record and the watching rule's second clause
// both count live resources, because the projection keeps a row per deleted
// resource and a sum over every state only grows.
func TestTheAnomalyRuleReadsARecordedSeries(t *testing.T) {
	var recorded, anomaly, coverage *rule
	all := allRules(t)
	for i := range all {
		switch {
		case all[i].Record == recordedSeries:
			recorded = &all[i]
		case all[i].Alert == anomalyAlert:
			anomaly = &all[i]
		case all[i].Alert == coverageAlert:
			coverage = &all[i]
		}
	}

	if recorded == nil {
		t.Fatalf("%s records no %s, so %s reads a series nothing writes and can never fire", rulesFile, recordedSeries, anomalyAlert)
	}
	if anomaly == nil {
		t.Fatalf("%s carries no %s", rulesFile, anomalyAlert)
	}
	if !strings.Contains(anomaly.Expr, recordedSeries) {
		t.Errorf("%s does not read %s:\n%s", anomalyAlert, recordedSeries, anomaly.Expr)
	}
	if strings.Contains(anomaly.Expr, rawResourceSeries) {
		t.Errorf("%s selects %s directly, so its baseline re-aggregates the raw series on every evaluation instead of reading the recorded one:\n%s",
			anomalyAlert, rawResourceSeries, anomaly.Expr)
	}
	// The projection keeps a row per deleted resource, so a sum over every
	// state counts each deletion since the cloud was first reported, and the
	// anomaly rule fires on a cloud with churn and cannot resolve.
	if !strings.Contains(recorded.Expr, liveResourceSeries) {
		t.Errorf("%s does not sum %s, so it counts every deleted resource the projection keeps and never settles:\n%s",
			recordedSeries, liveResourceSeries, recorded.Expr)
	}

	// Nothing else in this group reads the write path vmalert records through,
	// so without this rule a stalled remote-write queue takes the anomaly rule
	// off the air and no alert, no `for` timer and no log line says so.
	if coverage == nil {
		t.Fatalf("%s carries no %s, so a hole in %s silently stops %s from evaluating", rulesFile, coverageAlert, recordedSeries, anomalyAlert)
	}
	if want := "absent(" + recordedSeries + ")"; !strings.Contains(coverage.Expr, want) {
		t.Errorf("%s does not carry %s, so it no longer reports the recorded series going missing:\n%s", coverageAlert, want, coverage.Expr)
	}
	// The second clause. absent() alone fires wherever nothing writes the raw
	// series either, which is every dev cluster and every production one before
	// its first reconciliation run, and the record writes nothing for a store
	// that holds only deleted resources, so the clause counts the set the
	// record sums.
	if want := "count(" + liveResourceSeries + ")"; !strings.Contains(coverage.Expr, want) {
		t.Errorf("%s does not pair its absent() with %s, so it fires on a cluster that has not reconciled yet or holds only deleted resources rather than on a stalled write path:\n%s",
			coverageAlert, want, coverage.Expr)
	}
}

// TestTheDriftRuleLeavesRefreshesOut pins what the drift rule sums. A refreshed
// correction is the listener and pool counts of a load balancer or a changed
// application tag, which no notification announces and only a sync delivers, so
// every load balancer that gains a listener adds one. Summed with the rest, the
// rule fires on routine work, and an operator who learns to ignore it misses the
// drift it is for.
func TestTheDriftRuleLeavesRefreshesOut(t *testing.T) {
	var drift *rule
	all := alertRules(t)
	for i := range all {
		if all[i].Alert == driftAlert {
			drift = &all[i]
		}
	}

	if drift == nil {
		t.Fatalf("%s carries no %s", rulesFile, driftAlert)
	}
	if !strings.Contains(drift.Expr, driftSelector) {
		t.Errorf("%s does not sum %s, so it counts the refreshes a sync delivers as drift:\n%s",
			driftAlert, driftSelector, drift.Expr)
	}
}

// TestTheCostRulesCarryNoRunbook pins that a budget or a cost anomaly is no
// page: each of the four carries the severity costAlerts names, none of them
// critical, so none links a runbook, and none waits on a for, because the
// gauges move once per cost snapshot.
func TestTheCostRulesCarryNoRunbook(t *testing.T) {
	found := map[string]bool{}
	for _, r := range alertRules(t) {
		want, ok := costAlerts[r.Alert]
		if !ok {
			continue
		}
		found[r.Alert] = true
		if got := r.Labels["severity"]; got != want {
			t.Errorf("%s has severity %q, want %q", r.Alert, got, want)
		}
		if runbook, ok := r.Annotations["runbook"]; ok {
			t.Errorf("%s links runbook %q, want none for a rule that is not critical", r.Alert, runbook)
		}
		if r.For != "" {
			t.Errorf("%s waits %s, want no for over series that move once per snapshot", r.Alert, r.For)
		}
	}
	for name := range costAlerts {
		if !found[name] {
			t.Errorf("%s carries no %s", rulesFile, name)
		}
	}
}

// TestTheCostRulesAggregateOverReplicas pins that every cost gauge a cost rule
// selects is wrapped in max, and every tally_project_ gauge in max by. Two
// Reporting API replicas export the same series under two instances, and a
// one-to-one match over the raw selectors is then many-to-many, which
// evaluates nothing and fires nothing.
func TestTheCostRulesAggregateOverReplicas(t *testing.T) {
	for _, r := range alertRules(t) {
		if _, ok := costAlerts[r.Alert]; !ok {
			continue
		}
		selectors := len(costSeriesRe.FindAllString(r.Expr, -1))
		aggregated := len(maxCostSeriesRe.FindAllString(r.Expr, -1))
		if selectors == 0 || aggregated != selectors {
			t.Errorf("%s selects %d cost gauges and aggregates %d of them with max, and a tally_project_ one with max by, want every one:\n%s",
				r.Alert, selectors, aggregated, r.Expr)
		}
	}

	t.Run("the pattern refuses a raw selector", func(t *testing.T) {
		raw := "max by (cloud, project_id) (tally_project_cost_to_date) > tally_project_budget"
		if got := len(maxCostSeriesRe.FindAllString(raw, -1)); got != 1 {
			t.Errorf("maxCostSeriesRe finds %d aggregated selectors in %q, want 1", got, raw)
		}
	})

	t.Run("the pattern refuses a project gauge under max without by", func(t *testing.T) {
		folded := "max(tally_project_cost_to_date) > max(tally_project_budget)"
		if got := len(maxCostSeriesRe.FindAllString(folded, -1)); got != 0 {
			t.Errorf("maxCostSeriesRe finds %d aggregated selectors in %q, want 0", got, folded)
		}
	})
}

// TestTheSiteConfigGuardReadsLiveSettingsOnly pins what the two patterns match,
// against the shape a setting is usually turned off in: the old line commented
// out and the new one written beside it. Unanchored, both patterns matched the
// commented line, so the site could go to .html pages or move its base while
// this file stayed green and all five critical alerts handed the on-call a 404.
func TestTheSiteConfigGuardReadsLiveSettingsOnly(t *testing.T) {
	turnedOff := []byte("export default defineConfig({\n" +
		"  // base: '/tally/',\n" +
		"  base: '/docs/',\n" +
		"  // cleanUrls: true,\n" +
		"  cleanUrls: false,\n" +
		"})\n")

	if cleanURLsRe.Match(turnedOff) {
		t.Error("cleanURLsRe matches a commented-out cleanUrls: true, so a site that publishes .html pages passes the guard")
	}

	var bases []string
	for _, match := range baseRe.FindAllSubmatch(turnedOff, -1) {
		bases = append(bases, string(match[1]))
	}
	if !slices.Equal(bases, []string{"/docs/"}) {
		t.Errorf("baseRe reads %q, want only the live base [/docs/]; a commented-out base that wins the match builds the annotation from a path the site no longer serves", bases)
	}
}

// siteBase returns the path the documentation site is served under, read from
// the site configuration so that the published address in the annotations and
// the address this test builds cannot drift apart. A configuration that no
// longer serves extensionless paths fails the run for the same reason: the
// annotations carry no extension, so every one of them would name a page the
// site does not publish.
func siteBase(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(configFile)))
	if err != nil {
		t.Fatalf("reading %s: %v", configFile, err)
	}
	if !cleanURLsRe.Match(raw) {
		t.Fatalf("%s no longer sets cleanUrls: true, so the site publishes each page with an .html extension and no runbook annotation resolves", configFile)
	}
	matches := baseRe.FindAllSubmatch(raw, -1)
	if len(matches) != 1 {
		t.Fatalf("%s names %d bases, want 1, so the path the site is served under cannot be read unambiguously and the annotations cannot be checked against it", configFile, len(matches))
	}
	return string(matches[0][1])
}

// groupsIn parses the groups vmalert evaluates out of one rules file.
func groupsIn(t *testing.T, path string) []group {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}

	var file ruleFile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatalf("parsing %s, which vmalert refuses to start on: %v", path, err)
	}
	return file.Groups
}

// allRules returns the rules of the one group of rules.yaml, in file order.
func allRules(t *testing.T) []rule {
	t.Helper()

	return rulesOfOneGroup(t, rulesFile)
}

// scrapeRules returns the rules of the one group of scrape-rules.yaml.
func scrapeRules(t *testing.T) []rule {
	t.Helper()

	return rulesOfOneGroup(t, scrapeRulesFile)
}

// rulesOfOneGroup returns the rules of a file that declares one group.
func rulesOfOneGroup(t *testing.T, path string) []rule {
	t.Helper()

	groups := groupsIn(t, path)
	if len(groups) != 1 {
		t.Fatalf("%s declares %d groups, want 1", path, len(groups))
	}
	return groups[0].Rules
}

// alertRules returns the alerting rules of rules.yaml, in file order. A
// recording rule carries no severity, no summary and no runbook, so the
// assertions over those read this rather than allRules.
func alertRules(t *testing.T) []rule {
	t.Helper()

	var alerting []rule
	for _, r := range allRules(t) {
		if r.Alert != "" {
			alerting = append(alerting, r)
		}
	}
	return alerting
}

// alertNames returns the alert of every alerting rule, in file order.
func alertNames(t *testing.T) []string {
	t.Helper()

	var names []string
	for _, r := range alertRules(t) {
		names = append(names, r.Alert)
	}
	return names
}
