// This file pins the three files this overlay adds to the metrics pipeline,
// and the wiring that carries them into the cluster. Every mismatch it looks
// for fails quietly. A scrape config that dropped or renamed a job of the base
// leaves TallyExporterServiceSilent selecting a job this cluster no longer
// scrapes, and a rules file whose absent list is not the scrape config's
// discovered jobs leaves TallyScrapeJobMissing firing for a job nobody
// configured or silent on one that resolves to nothing; neither the scrape nor
// the rules fail on their own. An exporter job on
// another address or under another cloud label scrapes nothing while the
// inventory of the simulated month sits unread, and an address that is not the
// simulator's alias in the compose stack is one no pod resolves. A counter
// sources file the engine refuses to load fails every hourly tick before it
// opens a database, and a patch whose variable and mount path disagree does the
// same on a file the pod never carried. A Reporting API without the settle
// window set to 0 keeps the default of 60 seconds, measured against the instant
// a sync of the simulated month is told, and defers the month's last minute on
// every run. One without the metrics store measures no instance, and one that
// judges the simulated month by the default network threshold finds no idle
// instance in it.
//
// It also pins what the overlay hands the console. A component lost from the
// list renders an overlay without the GatewayClass or without the console, a
// development credential under bcrypt cost 10 is one the console refuses at
// its start, and a connection string whose password is not the one `make
// migrate` sets leaves every page that reads the engine database on a 503. The
// Reporting API's connection to the engine database is held to the same
// password, and the base Deployment's variable, mount and volume to its
// Secret. The tests read the YAML from disk and need neither a cluster nor
// kustomize.
package dev_test

import (
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/b42labs/tally/internal/console/signin"
	"github.com/b42labs/tally/internal/engine/counters"
	"github.com/b42labs/tally/internal/providers/openstack"
	"github.com/b42labs/tally/internal/providers/openstack/simulator"
	"github.com/b42labs/tally/internal/reporting/config"
)

const (
	scrapeFile        = "victoriametrics/scrape.yaml"
	scrapeRulesFile   = "victoriametrics/scrape-rules.yaml"
	baseScrapeFile    = "../../base/victoriametrics/scrape.yaml"
	sourcesFile       = "counter-sources.yaml"
	kustomizationFile = "kustomization.yaml"

	// The base's rule over its discovered jobs, which this overlay's differs
	// from in the absent list alone.
	baseScrapeRulesFile = "../../base/vmalert/scrape-rules.yaml"

	// The two OpenStack jobs: the one this overlay repoints and the one it
	// copies over untouched.
	exporterJob   = "openstack-db-exporter"
	ceilometerJob = "ceilometer"

	// The collector job, which this overlay points at the compose collector by
	// its alias on the kind network and its container port, and the compose
	// service that runs it.
	collectorJob     = "openstack-collector"
	collectorTarget  = "tally-openstack-collector:8080"
	collectorService = "collector"

	// The simulator as a pod in the kind node reaches it, by its alias on the
	// kind network and its container port, and the cloud the simulated month is
	// booked under.
	simulatorTarget = "tally-openstack-simulator:8080"
	simulatedCloud  = "os-sim"

	// The compose stack that gives the simulator its alias, the network and the
	// service that carry it, the clouds.yaml the Reporting API authenticates
	// against the simulated cloud with, and the file that says what a sync of
	// that cloud lists.
	composeFile      = "../../../compose/compose.yaml"
	kindNetwork      = "kind"
	simulatorService = "simulator"
	cloudsFile       = "reconciliation/clouds.yaml"
	cloudsConfigFile = "reconciliation/clouds-config.yaml"

	// The generated ConfigMaps, by their unsuffixed names, and the CronJob the
	// last one is mounted into, which carries a container of the same name.
	scrapeConfigMap      = "victoriametrics-scrape"
	scrapeRulesConfigMap = "vmalert-scrape-rules"
	sourcesConfigMap     = "tally-counter-sources"
	cronJob              = "tally-engine"

	// The one rule the overlay's rules file carries.
	jobMissingAlert = "TallyScrapeJobMissing"

	// What points the engine at the mounted sources file.
	sourcesVariable = "TALLY_ENGINE_COUNTER_SOURCES"

	// The Reporting API Deployment, which carries a container of the same name,
	// and the variable that sets its settle window.
	reportingDeployment = "reporting-api"
	settleVariable      = "TALLY_REPORTING_SYNC_SETTLE_S"

	// Where the Reporting API measures the instances from, and the two settings
	// that fit its instance usage report to the simulated month.
	metricsStoreVariable = "TALLY_REPORTING_VM_URL"
	idleNetworkVariable  = "TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS"
	usageDaysVariable    = "TALLY_REPORTING_INSTANCE_USAGE_DAYS"
	// busiestServerBPS is what a simulated classic server moves at most in an
	// office hour, in and out together: 2 GiB and 512 MiB an hour, times the
	// highest jitter of 150 percent.
	busiestServerBPS = (2147483648 + 536870912) * 1.5 / 3600

	// The kustomize component that declares what the stack needs Envoy Gateway
	// for, and the one that declares the console, as the overlay lists them.
	envoyGatewayComponent = "../../components/envoy-gateway"
	consoleComponent      = "../../components/console"

	// The Secrets the overlay generates for the console, and the development
	// credential `make up` and `make demo` print.
	consoleAuthSecret = "tally-console-auth"
	consoleDBSecret   = "tally-console-db"
	consoleUser       = "tally"
	consolePassword   = "tally-dev-console-password"

	// The Secret the overlay generates for the Reporting API's read of the
	// engine database, the key it carries, the base manifest whose Deployment
	// mounts it, and the variable that names the mounted file, beside the
	// plain variable the binary refuses next to it.
	reportingEngineDBSecret  = "tally-reporting-engine-db"
	reportingEngineDBKey     = "db-url"
	baseReportingAPIFile     = "../../base/reporting-api/reporting-api.yaml"
	reportingEngineDBFileVar = "TALLY_REPORTING_ENGINE_DB_URL_FILE"
	reportingEngineDBVar     = "TALLY_REPORTING_ENGINE_DB_URL"

	// The address `make up` and `make demo` print: the hostname this overlay
	// patches into HTTPRoute console, on the port 8443 kind publishes.
	consoleURL = "https://console.tally.127-0-0-1.nip.io:8443"
)

// consolePasswordRe is the Makefile line that names the password `make
// migrate` sets on tally_console.
var consolePasswordRe = regexp.MustCompile(`(?m)^TALLY_DEV_CONSOLE_DB_PASSWORD \?= (\S+)$`)

// reportingPasswordRe is the Makefile line that names the password `make
// migrate` sets on tally_reporting.
var reportingPasswordRe = regexp.MustCompile(`(?m)^TALLY_DEV_REPORTING_ROLE_PASSWORD \?= (\S+)$`)

// ensureReportingRoleLine is the line of the migrate recipe that sets the
// password of tally_reporting to the one reportingPasswordRe names.
const ensureReportingRoleLine = "\tTALLY_ENGINE_DB_URL='$(TALLY_DEV_ENGINE_DB_URL)' " +
	"TALLY_ENGINE_REPORTING_ROLE_PASSWORD='$(TALLY_DEV_REPORTING_ROLE_PASSWORD)' " +
	"go run ./cmd/tally-engine ensure-reporting-role"

// scrapeConfig is the part of a scrape file these tests assert over. yaml.v3
// ignores every field not named here, so the discovered jobs decode to their
// names alone.
type scrapeConfig struct {
	ScrapeConfigs []scrapeJob `yaml:"scrape_configs"`
}

type scrapeJob struct {
	JobName        string           `yaml:"job_name"`
	ScrapeInterval string           `yaml:"scrape_interval"`
	ScrapeTimeout  string           `yaml:"scrape_timeout"`
	StaticConfigs  []staticConfig   `yaml:"static_configs"`
	KubernetesSD   []map[string]any `yaml:"kubernetes_sd_configs"`
}

type staticConfig struct {
	Targets []string          `yaml:"targets"`
	Labels  map[string]string `yaml:"labels"`
}

// ruleFile is the part of a vmalert rules file these tests assert over.
type ruleFile struct {
	Groups []struct {
		Rules []struct {
			Alert string `yaml:"alert"`
			Expr  string `yaml:"expr"`
		} `yaml:"rules"`
	} `yaml:"groups"`
}

// absentJobRe finds every job an absent() clause over up names.
var absentJobRe = regexp.MustCompile(`absent\(up\{job="([^"]+)"\}\)`)

// kustomization is the part of the overlay these tests assert over: the
// components it lists, what it generates and what it patches.
type kustomization struct {
	Components         []string    `yaml:"components"`
	SecretGenerator    []generator `yaml:"secretGenerator"`
	ConfigMapGenerator []generator `yaml:"configMapGenerator"`
	Patches            []struct {
		Patch string `yaml:"patch"`
	} `yaml:"patches"`
}

type generator struct {
	Name     string   `yaml:"name"`
	Behavior string   `yaml:"behavior"`
	Files    []string `yaml:"files"`
	Literals []string `yaml:"literals"`
}

// cronJobPatch is one strategic merge patch against the scheduler CronJob.
type cronJobPatch struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		JobTemplate struct {
			Spec struct {
				Template struct {
					Spec struct {
						Containers []container `yaml:"containers"`
						Volumes    []volume    `yaml:"volumes"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		} `yaml:"jobTemplate"`
	} `yaml:"spec"`
}

// deploymentPatch is one strategic merge patch against a Deployment.
type deploymentPatch struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				Containers []container `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

type container struct {
	Name         string        `yaml:"name"`
	Env          []envVar      `yaml:"env"`
	VolumeMounts []volumeMount `yaml:"volumeMounts"`
}

type envVar struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

type volumeMount struct {
	Name      string `yaml:"name"`
	MountPath string `yaml:"mountPath"`
	ReadOnly  bool   `yaml:"readOnly"`
}

type volume struct {
	Name      string `yaml:"name"`
	ConfigMap struct {
		Name string `yaml:"name"`
	} `yaml:"configMap"`
}

func TestScrapeConfigKeepsTheBaseJobs(t *testing.T) {
	// TallyExporterServiceSilent names a scrape job rather than a metric, and
	// deploy/kubernetes/base/vmalert/rules_test.go holds it to the base file.
	// This overlay replaces that file wholesale, so a job it drops or renames
	// takes itself out of the selector while both files stay legal YAML and the
	// cluster keeps scraping the rest. The absent list of TallyScrapeJobMissing
	// is the overlay's own, which the test below holds to this file.
	overlay := jobNames(scrapeConfigOf(t, scrapeFile))
	base := jobNames(scrapeConfigOf(t, baseScrapeFile))

	if !slices.Equal(overlay, base) {
		t.Fatalf("%s declares jobs %v, want %v, the jobs of %s the base's rules are written against",
			scrapeFile, overlay, base, baseScrapeFile)
	}
}

func TestScrapeRulesNameTheDiscoveredJobsOfThisOverlay(t *testing.T) {
	// The absent list of TallyScrapeJobMissing is this cluster's list of
	// discovered jobs, and the overlay replaces the base's with it. A clause
	// for a job the scrape config does not discover fires for as long as the
	// cluster runs, and a discovered job without one resolves to no targets
	// unheard.
	var rules ruleFile
	decodeFile(t, scrapeRulesFile, &rules)
	if len(rules.Groups) != 1 || len(rules.Groups[0].Rules) != 1 || rules.Groups[0].Rules[0].Alert != jobMissingAlert {
		t.Fatalf("%s carries %+v, want one group with the one alerting rule %s", scrapeRulesFile, rules.Groups, jobMissingAlert)
	}

	var named []string
	for _, match := range absentJobRe.FindAllStringSubmatch(rules.Groups[0].Rules[0].Expr, -1) {
		named = append(named, match[1])
	}
	var discovered []string
	for _, job := range scrapeConfigOf(t, scrapeFile).ScrapeConfigs {
		if len(job.KubernetesSD) > 0 {
			discovered = append(discovered, job.JobName)
		}
	}
	for _, job := range named {
		if !slices.Contains(discovered, job) {
			t.Errorf("%s carries absent(up{job=%q}), a job %s does not discover, so %s fires for as long as the cluster runs",
				scrapeRulesFile, job, scrapeFile, jobMissingAlert)
		}
	}
	for _, job := range discovered {
		if !slices.Contains(named, job) {
			t.Errorf("%s carries no absent(up{job=%q}), so the discovered job resolving to no targets is reported by nothing",
				scrapeRulesFile, job)
		}
	}
	if !slices.Equal(named, discovered) {
		t.Errorf("%s names the jobs %v, want %v, the discovered jobs of %s in its order", scrapeRulesFile, named, discovered, scrapeFile)
	}

	// Without the replacing generator vmalert keeps the base's file, whose
	// absent list is the base's scrape config's.
	g := generatorNamed(t, kustomizationOf(t), scrapeRulesConfigMap)
	if g.Behavior != "replace" {
		t.Errorf("the %s generator has behavior %q, want \"replace\": that is what overrides the base's generated ConfigMap",
			scrapeRulesConfigMap, g.Behavior)
	}
	if !slices.Equal(g.Files, []string{scrapeRulesFile}) {
		t.Errorf("the %s generator carries %v, want exactly [%s]", scrapeRulesConfigMap, g.Files, scrapeRulesFile)
	}
}

func TestScrapeRulesKeepTheBaseRuleBesideTheAbsentList(t *testing.T) {
	// The absent list is the one part of the rule that is this cluster's. The
	// group, the for, the severity and the annotations are the base's, which
	// deploy/kubernetes/base/vmalert/rules_test.go pins, and a copy that drifts
	// from them pages on the dev cluster in a way the base does not: a dropped
	// for fires on the first evaluation, a warning severity takes the root
	// route's repeat interval, and a renamed runbook is a dead link. The test
	// above reads the absent clauses alone, and `make check-alerting` loads
	// this file into vmalert, which is what says the expression parses.
	overlay := linesBesideTheAbsentList(t, scrapeRulesFile)
	base := linesBesideTheAbsentList(t, baseScrapeRulesFile)

	if !slices.Equal(overlay, base) {
		t.Errorf("%s differs from %s beside its expr line:\n%s\nwant\n%s",
			scrapeRulesFile, baseScrapeRulesFile, strings.Join(overlay, "\n"), strings.Join(base, "\n"))
	}
}

func TestExporterJobScrapesTheSimulator(t *testing.T) {
	// The one change this file makes against the base. The target is where a
	// pod in the kind node reaches the simulator of the compose stack, and the
	// cloud label is what the simulated month's events are booked under:
	// another value leaves the inventory series under a cloud no metering row
	// meets. A scrape of an address nothing answers on is a job that
	// TallyScrapeTargetDown reports, which is also what it does between two
	// drill runs, so neither mistake shows up as anything else.
	overlay := scrapeConfigOf(t, scrapeFile)
	base := scrapeConfigOf(t, baseScrapeFile)

	exporter := jobNamed(t, overlay, scrapeFile, exporterJob)
	want := []staticConfig{{
		Targets: []string{simulatorTarget},
		Labels:  map[string]string{"platform": "openstack", "cloud": simulatedCloud},
	}}
	if !sameStaticConfigs(exporter.StaticConfigs, want) {
		t.Errorf("job %s scrapes %+v, want %+v, which is the simulator by its alias on the kind network",
			exporterJob, exporter.StaticConfigs, want)
	}

	// One scrape of this exporter runs a whole query set against the service
	// databases of a real cloud, which is what the base's interval and timeout
	// are cut for. Shortening them here would leave the dev cluster testing a
	// pacing no deployment runs.
	baseExporter := jobNamed(t, base, baseScrapeFile, exporterJob)
	if exporter.ScrapeInterval != baseExporter.ScrapeInterval || exporter.ScrapeTimeout != baseExporter.ScrapeTimeout {
		t.Errorf("job %s is scraped every %q with a %q timeout, want the base's %q and %q",
			exporterJob, exporter.ScrapeInterval, exporter.ScrapeTimeout,
			baseExporter.ScrapeInterval, baseExporter.ScrapeTimeout)
	}

	// The traffic of a simulated month reaches the store over OTLP, so this job
	// has nothing to point at here and keeps the base's placeholder. Pointed at
	// the simulator too, it would scrape the inventory a second time under a
	// second job name.
	ceilometer := jobNamed(t, overlay, scrapeFile, ceilometerJob)
	baseCeilometer := jobNamed(t, base, baseScrapeFile, ceilometerJob)
	if !sameStaticConfigs(ceilometer.StaticConfigs, baseCeilometer.StaticConfigs) {
		t.Errorf("job %s scrapes %+v, want the base's %+v: the simulator's traffic counters are pushed over OTLP, not scraped",
			ceilometerJob, ceilometer.StaticConfigs, baseCeilometer.StaticConfigs)
	}
}

func TestSimulatorAddressIsTheComposeAlias(t *testing.T) {
	// The scrape job and the clouds.yaml address the simulator by the alias the
	// compose stack gives it on the kind network, on the port it listens on in
	// its container. Any other name is one no pod resolves, and any other port
	// is one nothing listens on: the job stays down and every sync fails to
	// authenticate, which is what a dev cluster shows between two drills too.
	// The object gateway is the simulator as well, and no catalog corrects its
	// endpoint: a wrong one fails the buckets of every sync.
	var stack struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
			Networks    map[string]struct {
				Aliases []string `yaml:"aliases"`
			} `yaml:"networks"`
		} `yaml:"services"`
	}
	decodeFile(t, composeFile, &stack)

	sim, ok := stack.Services[simulatorService]
	if !ok {
		t.Fatalf("%s declares no service %q", composeFile, simulatorService)
	}
	aliases := sim.Networks[kindNetwork].Aliases
	if len(aliases) != 1 {
		t.Fatalf("%s gives %s the aliases %v on %s, want exactly one", composeFile, simulatorService, aliases, kindNetwork)
	}
	if got := aliases[0] + ":" + strconv.Itoa(simulatorListener(t, sim.Environment).HTTPPort); got != simulatorTarget {
		t.Errorf("%s gives %s the address %s on %s, want %s, which the %s job scrapes",
			composeFile, simulatorService, got, kindNetwork, simulatorTarget, exporterJob)
	}

	var clouds struct {
		Clouds map[string]struct {
			Auth struct {
				AuthURL string `yaml:"auth_url"`
			} `yaml:"auth"`
			RGWAdmin struct {
				Endpoint string `yaml:"endpoint"`
			} `yaml:"rgw_admin"`
		} `yaml:"clouds"`
	}
	decodeFile(t, cloudsFile, &clouds)
	if got, want := clouds.Clouds[simulatedCloud].Auth.AuthURL, "http://"+simulatorTarget+"/v3"; got != want {
		t.Errorf("%s authenticates %s at %q, want %q, the simulator's identity endpoint at the address the job scrapes",
			cloudsFile, simulatedCloud, got, want)
	}
	if got, want := clouds.Clouds[simulatedCloud].RGWAdmin.Endpoint, "http://"+simulatorTarget+"/rgw/admin"; got != want {
		t.Errorf("%s reads the buckets of %s at %q, want %q, the simulator's object gateway at the address the job scrapes",
			cloudsFile, simulatedCloud, got, want)
	}
}

func TestTheSimulatedCloudReconcilesItsBuckets(t *testing.T) {
	// No notification announces a bucket, so the setting is all that brings the
	// buckets of the simulated month into the dev cluster.
	var config struct {
		Clouds []struct {
			Cloud         string         `yaml:"cloud"`
			AdapterConfig map[string]any `yaml:"adapter_config"`
		} `yaml:"clouds"`
	}
	decodeFile(t, cloudsConfigFile, &config)

	if len(config.Clouds) != 1 || config.Clouds[0].Cloud != simulatedCloud {
		t.Fatalf("%s names the clouds %+v, want %s alone", cloudsConfigFile, config.Clouds, simulatedCloud)
	}
	if got := config.Clouds[0].AdapterConfig["include_rgw"]; got != true {
		t.Errorf("%s sets include_rgw of %s to %v, want true", cloudsConfigFile, simulatedCloud, got)
	}
}

func TestCollectorJobScrapesTheComposeCollector(t *testing.T) {
	// The dev collector is a compose container rather than a pod, so this
	// overlay scrapes it as a static target where the base discovers it. The
	// target is its alias on the kind network and the port it listens on in
	// its container: any other name is one no pod resolves, and any other port
	// is one nothing listens on, and the job stays down, which is what it shows
	// between two drills too. A label on the target would land beside the
	// platform and cloud the collector stamps on its own series and rename
	// those exported_platform and exported_cloud.
	overlay := jobNamed(t, scrapeConfigOf(t, scrapeFile), scrapeFile, collectorJob)
	base := jobNamed(t, scrapeConfigOf(t, baseScrapeFile), baseScrapeFile, collectorJob)

	want := []staticConfig{{Targets: []string{collectorTarget}}}
	if !sameStaticConfigs(overlay.StaticConfigs, want) || len(overlay.KubernetesSD) != 0 {
		t.Errorf("job %s scrapes %+v and discovers %v, want the one static target %s without labels",
			collectorJob, overlay.StaticConfigs, overlay.KubernetesSD, collectorTarget)
	}
	if len(base.KubernetesSD) == 0 {
		t.Errorf("%s declares job %s without discovery, want the discovered job this overlay replaces with a static target",
			baseScrapeFile, collectorJob)
	}
	if overlay.ScrapeInterval != base.ScrapeInterval {
		t.Errorf("job %s is scraped every %q, want the base's %q", collectorJob, overlay.ScrapeInterval, base.ScrapeInterval)
	}

	var stack struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
			Networks    map[string]struct {
				Aliases []string `yaml:"aliases"`
			} `yaml:"networks"`
			Ports []string `yaml:"ports"`
		} `yaml:"services"`
	}
	decodeFile(t, composeFile, &stack)

	svc, ok := stack.Services[collectorService]
	if !ok {
		t.Fatalf("%s declares no service %q", composeFile, collectorService)
	}
	if value, set := svc.Environment["TALLY_OSC_HTTP_PORT"]; set {
		t.Errorf("%s sets TALLY_OSC_HTTP_PORT=%s on %s, want it unset, so the collector listens on the default port the target names",
			composeFile, value, collectorService)
	}
	port := strconv.Itoa(collectorListener(t).HTTPPort)

	aliases := svc.Networks[kindNetwork].Aliases
	if len(aliases) != 1 {
		t.Fatalf("%s gives %s the aliases %v on %s, want exactly one", composeFile, collectorService, aliases, kindNetwork)
	}
	if got := aliases[0] + ":" + port; got != collectorTarget {
		t.Errorf("%s gives %s the address %s on %s, want %s, which the %s job scrapes",
			composeFile, collectorService, got, kindNetwork, collectorTarget, collectorJob)
	}

	// The host reaches the same listener through the published port, which is
	// what the lessons read the counters from.
	if len(svc.Ports) != 1 {
		t.Fatalf("%s publishes %v for %s, want one mapping", composeFile, svc.Ports, collectorService)
	}
	mapping := svc.Ports[0]
	if container := mapping[strings.LastIndex(mapping, ":")+1:]; container != port {
		t.Errorf("%s publishes %s for %s, want the container side %s, the port the collector listens on",
			composeFile, mapping, collectorService, port)
	}
}

func TestCounterSourcesMeasureTheSimulatedEgress(t *testing.T) {
	// The engine reads this file the way Load reads a deployment's, so a source
	// it refuses is an hourly tick that fails before it opens a database. What
	// the query has to carry beyond that is the series the simulator pushes,
	// the three placeholders that narrow it to one resource and one interval,
	// and the divisor that leaves the billed quantity in the unit the oracle
	// states its bytes in.
	cfg, err := counters.Load(sourcesFile)
	if err != nil {
		t.Fatalf("loading %s, which every tick of this cluster does: %v", sourcesFile, err)
	}
	if len(cfg.Sources) != 1 {
		t.Fatalf("%s holds %d sources, want the one that measures the simulated egress", sourcesFile, len(cfg.Sources))
	}

	s := cfg.Sources[0]
	if s.Platform != "openstack" || s.ResourceType != "instance" || s.Metric != "egress_gb" {
		t.Errorf("the source measures %s of %s/%s, want egress_gb of openstack/instance, which is the usage key the export prices",
			s.Metric, s.Platform, s.ResourceType)
	}
	if s.Kind != counters.KindMetricsQL {
		t.Errorf("the source is a %q source, want %q: the egress is a series in the store, not an event in the reporting database",
			s.Kind, counters.KindMetricsQL)
	}
	// A dev cluster where no month was ever simulated holds none of this
	// series. Required, the source would fail every scheduled tick with it;
	// optional, it yields a counter_source_failed warning on a run that
	// finished.
	if s.Required {
		t.Error("the source is required, so a cluster that has never run a drill fails every hourly tick on a series nothing wrote")
	}

	for _, want := range []string{
		"ceilometer_network_outgoing_bytes_total",
		"{cloud}", "{resource_id}", "{window}",
		"1024 * 1024 * 1024",
	} {
		if !strings.Contains(s.Query, want) {
			t.Errorf("the query does not carry %q:\n%s", want, s.Query)
		}
	}
	// An identity read as a pattern selects the series of the resources beside
	// the one it names, and an aggregate over them bills this resource for
	// theirs. Load refuses it, which the case below pins; the query itself may
	// not get there in the first place.
	if strings.Contains(s.Query, "=~") {
		t.Errorf("the query matches with =~, which reads a substituted identity as a pattern:\n%s", s.Query)
	}
}

func TestARegexMatchedIdentityIsRefused(t *testing.T) {
	// What keeps the assertion above worth making: the loader, not this file,
	// is what stops a query from reading a resource id as a pattern. A copy of
	// the file with the one matcher loosened has to fail to load, or an edit
	// that loosens the real one would reach a tick.
	raw, err := os.ReadFile(sourcesFile)
	if err != nil {
		t.Fatalf("reading %s: %v", sourcesFile, err)
	}
	const matcher = `resource_id="{resource_id}"`
	if n := strings.Count(string(raw), matcher); n != 1 {
		t.Fatalf("%s carries %d occurrences of %s, so this case would loosen something else", sourcesFile, n, matcher)
	}
	loosened := strings.Replace(string(raw), matcher, `resource_id=~"{resource_id}"`, 1)

	path := filepath.Join(t.TempDir(), sourcesFile)
	if err := os.WriteFile(path, []byte(loosened), 0o600); err != nil {
		t.Fatalf("writing the loosened copy: %v", err)
	}
	if _, err := counters.Load(path); err == nil {
		t.Fatal("counters.Load accepted a query matching {resource_id} with =~, so nothing but review stops an aggregate over the series of the resources beside the one it names")
	}
}

func TestKustomizationWiresTheTwoConfigMaps(t *testing.T) {
	// Neither file reaches the cluster on its own. Without the replacing
	// generator VictoriaMetrics keeps serving the base's placeholders, and
	// without the patch the engine keeps the empty path the base sets, which is
	// a tick that measures no counter and reports nothing about it.
	k := kustomizationOf(t)

	scrape := generatorNamed(t, k, scrapeConfigMap)
	if scrape.Behavior != "replace" {
		t.Errorf("the %s generator has behavior %q, want \"replace\": that is what overrides the base's generated ConfigMap rather than adding a second one under the same name",
			scrapeConfigMap, scrape.Behavior)
	}
	if !slices.Contains(scrape.Files, scrapeFile) {
		t.Errorf("the %s generator carries %v rather than %s, so the base's placeholder targets stay in the store's scrape config",
			scrapeConfigMap, scrape.Files, scrapeFile)
	}
	if sources := generatorNamed(t, k, sourcesConfigMap); !slices.Contains(sources.Files, sourcesFile) {
		t.Errorf("the %s generator carries %v rather than %s, so the mount below projects a ConfigMap without the sources file",
			sourcesConfigMap, sources.Files, sourcesFile)
	}

	// Three things have to agree: the volume names the generated ConfigMap, the
	// mount puts it at a path, and the variable names the file inside that
	// path. A mismatch in any of them leaves the tick failing on a file it
	// cannot read, once an hour, in a Job history nobody reads.
	patch := cronJobPatchOf(t, k)
	c := containerNamed(t, patch, cronJob)

	var name string
	for _, v := range patch.Spec.JobTemplate.Spec.Template.Spec.Volumes {
		if v.ConfigMap.Name == sourcesConfigMap {
			name = v.Name
			break
		}
	}
	if name == "" {
		t.Fatalf("the patch declares no volume backed by ConfigMap %s, so the sources file reaches no container", sourcesConfigMap)
	}

	i := slices.IndexFunc(c.VolumeMounts, func(m volumeMount) bool { return m.Name == name })
	if i < 0 {
		t.Fatalf("container %s carries %v rather than a mount of volume %q, so %s points at nothing",
			cronJob, c.VolumeMounts, name, sourcesVariable)
	}
	mount := c.VolumeMounts[i]
	if !mount.ReadOnly {
		t.Errorf("the %s mount is writable, although the tick only reads it", name)
	}

	value, set := envValue(c, sourcesVariable)
	if !set {
		t.Fatalf("the patch sets no %s, so the engine keeps the empty path the base carries and measures no counter", sourcesVariable)
	}
	if want := mount.MountPath + "/" + sourcesFile; value != want {
		t.Errorf("%s = %q, want %q, which is where volume %q mounts the generated ConfigMap", sourcesVariable, value, want, name)
	}
}

func TestTheSettleWindowIsOffOnTheReportingAPI(t *testing.T) {
	patch := deploymentPatchOf(t, kustomizationOf(t), reportingDeployment)
	containers := patch.Spec.Template.Spec.Containers
	i := slices.IndexFunc(containers, func(c container) bool { return c.Name == reportingDeployment })
	if i < 0 {
		t.Fatalf("the patch against Deployment %s carries no container %q", reportingDeployment, reportingDeployment)
	}

	value, set := envValue(containers[i], settleVariable)
	if !set || value != "0" {
		t.Errorf("%s = %q (set: %t), want \"0\": the default of 60 seconds is measured against the instant a sync of the simulated month is told, and a loop holding that instant at period_to defers the month's last minute on every run",
			settleVariable, value, set)
	}
}

func TestTheReportingAPIMeasuresFromTheMetricsStore(t *testing.T) {
	// Without the variable the service starts, measures nothing and answers the
	// three instance usage operations 404.
	const store = "http://victoriametrics:8428"

	containers := baseDeploymentNamed(t, baseReportingAPIFile, reportingDeployment).Spec.Template.Spec.Containers
	i := slices.IndexFunc(containers, func(c container) bool { return c.Name == reportingDeployment })
	if i < 0 {
		t.Fatalf("%s: Deployment %s carries no container %q", baseReportingAPIFile, reportingDeployment, reportingDeployment)
	}
	value, _ := envValue(containers[i], metricsStoreVariable)
	if value != store {
		t.Errorf("%s: %s = %q, want %q", baseReportingAPIFile, metricsStoreVariable, value, store)
	}
	if _, err := counters.NewVMClient(value, nil); err != nil {
		t.Errorf("%s: the service refuses to start on %s: %v", baseReportingAPIFile, metricsStoreVariable, err)
	}

	patched := deploymentPatchOf(t, kustomizationOf(t), reportingDeployment).Spec.Template.Spec.Containers
	for _, c := range patched {
		if value, set := envValue(c, metricsStoreVariable); set {
			t.Errorf("the overlay sets %s to %q over the base, want the one value", metricsStoreVariable, value)
		}
	}
}

// TestTheInstanceUsageSettingsFitTheSimulatedMonth loads what the overlay sets
// the way the service does. The simulated servers carry one network level
// whatever their CPU does, so a threshold below that level finds no idle
// instance, and some of them are shelved until the 13th of July 2026, so the
// default window of 30 days judges none of those.
func TestTheInstanceUsageSettingsFitTheSimulatedMonth(t *testing.T) {
	containers := deploymentPatchOf(t, kustomizationOf(t), reportingDeployment).Spec.Template.Spec.Containers
	i := slices.IndexFunc(containers, func(c container) bool { return c.Name == reportingDeployment })
	if i < 0 {
		t.Fatalf("the patch against Deployment %s carries no container %q", reportingDeployment, reportingDeployment)
	}
	for _, name := range []string{idleNetworkVariable, usageDaysVariable} {
		value, set := envValue(containers[i], name)
		if !set {
			t.Fatalf("the patch sets no %s", name)
		}
		t.Setenv(name, value)
	}
	t.Setenv("TALLY_REPORTING_DB_URL", "postgres://tally@localhost:5432/tally_reporting")
	t.Setenv("TALLY_REPORTING_INTERNAL_TOKEN", "unused")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load() over the settings of the overlay error = %v, want nil", err)
	}
	if cfg.InstanceIdleNetworkBPS <= busiestServerBPS {
		t.Errorf("%s = %g, want more than the %g a simulated server moves in its busiest hour",
			idleNetworkVariable, cfg.InstanceIdleNetworkBPS, float64(busiestServerBPS))
	}
	if cfg.InstanceUsageDays != 14 {
		t.Errorf("%s = %d, want the 14 days the how-to guide reads", usageDaysVariable, cfg.InstanceUsageDays)
	}
}

func TestTheComponentsAreListed(t *testing.T) {
	// The base is plain Gateway API and names no implementation. The
	// GatewayClass bound to Envoy Gateway's controller, the rate limits on the
	// OTLP and the console routes and the two 403 answers are the first
	// component's, and the dev stack runs Envoy Gateway. The second runs the
	// console, the Deployment a release deploys. An entry lost in an edit is not
	// an error to kustomize: the overlay renders, and the Gateway names a class
	// nobody declares or the cluster runs no console.
	k := kustomizationOf(t)

	if want := []string{envoyGatewayComponent, consoleComponent}; !slices.Equal(k.Components, want) {
		t.Errorf("%s lists the components %v, want %v; without an entry the overlay still renders",
			kustomizationFile, k.Components, want)
	}
}

func TestTheDevCredentialSignsIn(t *testing.T) {
	// The console refuses a line that is not bcrypt or is under cost 10 at its
	// start, and a hash of another password leaves the credential `make up`
	// and `make demo` print answering 401. Neither stops kustomize or the
	// apply.
	htpasswd := secretLiteral(t, kustomizationOf(t), consoleAuthSecret, "htpasswd")

	basic, err := signin.NewBasic(htpasswd, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatalf("the console refuses the htpasswd literal of %s, so it exits at its start: %v", consoleAuthSecret, err)
	}
	handler := basic.Require(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		password string
		want     int
	}{
		{consolePassword, http.StatusNoContent},
		{consolePassword + "-wrong", http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.SetBasicAuth(consoleUser, tc.password)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("signing in as %s with %q answers %d, want %d", consoleUser, tc.password, rec.Code, tc.want)
		}
	}

	// make up and make demo both print the credential and the address, so a
	// password changed in the literal and not in a recipe is one the
	// developer is told and refused.
	raw, err := os.ReadFile(makefileFile)
	if err != nil {
		t.Fatalf("reading %s: %v", makefileFile, err)
	}
	for _, target := range []string{"up", "demo"} {
		recipe := recipeOf(t, raw, target)
		if !strings.Contains(recipe, consolePassword) {
			t.Errorf("the %s recipe of %s does not print %s, the password the literal of %s is the hash of", target, makefileFile, consolePassword, consoleAuthSecret)
		}
		if !strings.Contains(recipe, consoleURL) {
			t.Errorf("the %s recipe of %s does not print %s, the address HTTPRoute console answers on in this overlay", target, makefileFile, consoleURL)
		}
	}
}

// recipeOf returns the recipe of target in makefile: the lines after its rule
// line up to the first blank line, which ends every recipe the tests read. A
// help comment is no end: the demo-* targets after demo carry none.
func recipeOf(t *testing.T, makefile []byte, target string) string {
	t.Helper()
	_, recipe, found := strings.Cut(string(makefile), "\n"+target+":\n")
	if !found {
		t.Fatalf("%s declares no target %s", makefileFile, target)
	}
	recipe, _, _ = strings.Cut(recipe, "\n\n")
	return recipe
}

func TestTheConsoleConnectsAsTheRoleMakeMigrateSets(t *testing.T) {
	// make migrate sets the password of tally_console to
	// TALLY_DEV_CONSOLE_DB_PASSWORD. A literal with another password, another
	// role or another database leaves every page that reads the engine database
	// on a 503 while the pod reports ready.
	assertConnectsAsTheRoleMakeMigrateSets(t, consoleDBSecret, "tally_console", consolePasswordRe)
}

func TestTheReportingAPIConnectsAsTheRoleMakeMigrateSets(t *testing.T) {
	// make migrate sets the password of tally_reporting to
	// TALLY_DEV_REPORTING_ROLE_PASSWORD. A literal with another password,
	// another role or another database answers every rated cost operation 500
	// while the pod reports ready, because readiness does not read the engine
	// database.
	assertConnectsAsTheRoleMakeMigrateSets(t, reportingEngineDBSecret, "tally_reporting", reportingPasswordRe)

	// That password is the one the literal names only if the migrate recipe
	// hands this variable, and no other, to ensure-reporting-role.
	makefile, err := os.ReadFile(makefileFile)
	if err != nil {
		t.Fatalf("reading %s: %v", makefileFile, err)
	}
	if recipe := recipeOf(t, makefile, "migrate"); !strings.Contains(recipe, ensureReportingRoleLine) {
		t.Errorf("the migrate recipe of %s does not run %s", makefileFile, ensureReportingRoleLine)
	}

	// The literal reaches the binary only if three things agree: the variable
	// names a path, a read-only mount puts the Secret's directory at that path,
	// and the volume carries the key under the file name the path ends in. A
	// mismatch leaves the Reporting API serving no rated cost at all, or
	// refusing to start on a file it cannot read.
	deployment := baseDeploymentNamed(t, baseReportingAPIFile, reportingDeployment)
	containers := deployment.Spec.Template.Spec.Containers
	i := slices.IndexFunc(containers, func(c container) bool { return c.Name == reportingDeployment })
	if i < 0 {
		t.Fatalf("%s: Deployment %s carries no container %q", baseReportingAPIFile, reportingDeployment, reportingDeployment)
	}
	c := containers[i]

	if _, set := envValue(c, reportingEngineDBVar); set {
		t.Errorf("%s: %s is set, which tally-reporting refuses beside %s", baseReportingAPIFile, reportingEngineDBVar, reportingEngineDBFileVar)
	}

	volumes := deployment.Spec.Template.Spec.Volumes
	j := slices.IndexFunc(volumes, func(v baseVolume) bool { return v.Secret.SecretName == reportingEngineDBSecret })
	if j < 0 {
		t.Fatalf("%s: the pod declares no volume backed by secret %s", baseReportingAPIFile, reportingEngineDBSecret)
	}
	v := volumes[j]
	if len(v.Secret.Items) != 1 || v.Secret.Items[0].Key != reportingEngineDBKey {
		t.Fatalf("%s: the %s volume carries the items %v, want the one key %s", baseReportingAPIFile, reportingEngineDBSecret, v.Secret.Items, reportingEngineDBKey)
	}

	k := slices.IndexFunc(c.VolumeMounts, func(m volumeMount) bool { return m.Name == v.Name })
	if k < 0 {
		t.Fatalf("%s: the container mounts %v and not volume %q, so secret %s reaches no path", baseReportingAPIFile, c.VolumeMounts, v.Name, reportingEngineDBSecret)
	}
	mount := c.VolumeMounts[k]
	if !mount.ReadOnly {
		t.Errorf("%s: the mount of secret %s at %s is not read-only", baseReportingAPIFile, reportingEngineDBSecret, mount.MountPath)
	}

	value, set := envValue(c, reportingEngineDBFileVar)
	if want := path.Join(mount.MountPath, v.Secret.Items[0].Path); !set || value != want {
		t.Errorf("%s: %s = %q (set: %t), want %q, which is where the %s volume mounts key %s",
			baseReportingAPIFile, reportingEngineDBFileVar, value, set, want, reportingEngineDBSecret, reportingEngineDBKey)
	}
}

// baseDeployment is the part of a Deployment in a base manifest that the
// Secret wiring is read from: its containers and its volumes.
type baseDeployment struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				Containers []container  `yaml:"containers"`
				Volumes    []baseVolume `yaml:"volumes"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

type baseVolume struct {
	Name   string `yaml:"name"`
	Secret struct {
		SecretName string `yaml:"secretName"`
		Items      []struct {
			Key  string `yaml:"key"`
			Path string `yaml:"path"`
		} `yaml:"items"`
	} `yaml:"secret"`
}

// baseDeploymentNamed reads the one Deployment of that name out of a
// multi-document manifest, failing rather than asserting over a zero value.
func baseDeploymentNamed(t *testing.T, file, name string) baseDeployment {
	t.Helper()

	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("reading %s: %v", file, err)
	}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	for {
		var doc baseDeployment
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("parsing %s: %v", file, err)
		}
		if doc.Kind == "Deployment" && doc.Metadata.Name == name {
			return doc
		}
	}
	t.Fatalf("%s holds no Deployment %s", file, name)
	return baseDeployment{}
}

// assertConnectsAsTheRoleMakeMigrateSets checks that the db-url literal of a
// generated Secret connects to the engine database as role, with the password
// the Makefile line passwordRe matches.
func assertConnectsAsTheRoleMakeMigrateSets(t *testing.T, secret, role string, passwordRe *regexp.Regexp) {
	t.Helper()

	raw := secretLiteral(t, kustomizationOf(t), secret, "db-url")
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("the db-url literal of %s is no URL: %v", secret, err)
	}

	makefile, err := os.ReadFile(makefileFile)
	if err != nil {
		t.Fatalf("reading %s: %v", makefileFile, err)
	}
	match := passwordRe.FindSubmatch(makefile)
	if match == nil {
		t.Fatalf("%s has no line matching %s, which names the password make migrate sets", makefileFile, passwordRe)
	}

	password, _ := u.User.Password()
	for _, c := range []struct{ what, got, want string }{
		{"role", u.User.Username(), role},
		{"password", password, string(match[1])},
		{"host", u.Hostname(), "timescaledb"},
		{"database", strings.TrimPrefix(u.Path, "/"), "tally_engine"},
	} {
		if c.got != c.want {
			t.Errorf("the db-url literal of %s names the %s %q, want %q", secret, c.what, c.got, c.want)
		}
	}
}

// kustomizationOf decodes the overlay's kustomization.yaml.
func kustomizationOf(t *testing.T) kustomization {
	t.Helper()

	raw, err := os.ReadFile(kustomizationFile)
	if err != nil {
		t.Fatalf("reading %s: %v", kustomizationFile, err)
	}
	var k kustomization
	if err := yaml.Unmarshal(raw, &k); err != nil {
		t.Fatalf("parsing %s, which kustomize refuses to build: %v", kustomizationFile, err)
	}
	return k
}

// secretLiteral returns the value of one key among the literals of one
// generated Secret, failing when the overlay generates no such Secret or key.
func secretLiteral(t *testing.T, k kustomization, name, key string) string {
	t.Helper()

	for _, g := range k.SecretGenerator {
		if g.Name != name {
			continue
		}
		for _, literal := range g.Literals {
			if value, found := strings.CutPrefix(literal, key+"="); found {
				return value
			}
		}
	}
	t.Fatalf("%s generates no secret %s with a literal for the key %s", kustomizationFile, name, key)
	return ""
}

// decodeFile decodes one YAML file into v.
func decodeFile(t *testing.T, path string, v any) {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if err := yaml.Unmarshal(raw, v); err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
}

// linesBesideTheAbsentList returns the lines of a rules file that are neither
// blank, a comment nor the expr line, in file order. The expr of both copies is
// one line, so what is left is everything of the rule but its absent list.
func linesBesideTheAbsentList(t *testing.T, path string) []string {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var kept []string
	for line := range strings.Lines(string(raw)) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "expr:") {
			continue
		}
		kept = append(kept, strings.TrimRight(line, "\n"))
	}
	return kept
}

// simulatorListener loads the simulator's configuration from the two variables
// of env that place its listener, with every other variable it reads blanked to
// its default, so a value in the developer's shell never reaches it.
func simulatorListener(t *testing.T, env map[string]string) simulator.Config {
	t.Helper()

	for _, name := range simulator.EnvNames {
		t.Setenv(name, "")
	}
	for _, name := range []string{"TALLY_SIM_HTTP_ADDR", "TALLY_SIM_HTTP_PORT"} {
		if value, ok := env[name]; ok {
			t.Setenv(name, value)
		}
	}
	cfg, err := simulator.Load()
	if err != nil {
		t.Fatalf("loading the simulator's configuration from the %s environment: %v", composeFile, err)
	}
	return cfg
}

// collectorListener loads the collector's configuration with every variable it
// reads blanked to its default, so a value in the developer's shell never
// reaches it. The compose collector sets nothing that moves its listener,
// which the caller asserts.
func collectorListener(t *testing.T) openstack.Config {
	t.Helper()

	for _, name := range openstack.EnvNames {
		t.Setenv(name, "")
	}
	cfg, err := openstack.Load()
	if err != nil {
		t.Fatalf("loading the collector's configuration from its defaults: %v", err)
	}
	return cfg
}

// scrapeConfigOf decodes one scrape file.
func scrapeConfigOf(t *testing.T, path string) scrapeConfig {
	t.Helper()

	var cfg scrapeConfig
	decodeFile(t, path, &cfg)
	if len(cfg.ScrapeConfigs) == 0 {
		t.Fatalf("%s declares no scrape jobs, so this test would assert over nothing", path)
	}
	return cfg
}

// jobNames is the jobs of a scrape file in the order it declares them. The
// order is asserted rather than the set alone, so a job moved out of the block
// its comment explains is noticed.
func jobNames(cfg scrapeConfig) []string {
	names := make([]string, 0, len(cfg.ScrapeConfigs))
	for _, job := range cfg.ScrapeConfigs {
		names = append(names, job.JobName)
	}
	return names
}

// jobNamed returns one job, failing if it is missing rather than asserting over
// a zero value.
func jobNamed(t *testing.T, cfg scrapeConfig, path, name string) scrapeJob {
	t.Helper()

	for _, job := range cfg.ScrapeConfigs {
		if job.JobName == name {
			return job
		}
	}
	t.Fatalf("%s declares no job %q", path, name)
	return scrapeJob{}
}

// sameStaticConfigs reports whether two job's static targets and labels match.
func sameStaticConfigs(a, b []staticConfig) bool {
	return slices.EqualFunc(a, b, func(x, y staticConfig) bool {
		return slices.Equal(x.Targets, y.Targets) && maps.Equal(x.Labels, y.Labels)
	})
}

// generatorNamed returns one ConfigMap generator of the overlay.
func generatorNamed(t *testing.T, k kustomization, name string) generator {
	t.Helper()

	for _, g := range k.ConfigMapGenerator {
		if g.Name == name {
			return g
		}
	}
	t.Fatalf("%s generates no ConfigMap %q", kustomizationFile, name)
	return generator{}
}

// cronJobPatchOf returns the one strategic merge patch against the scheduler.
// The other entries of patches are JSON patches, which are sequences rather
// than documents and are skipped by their shape.
func cronJobPatchOf(t *testing.T, k kustomization) cronJobPatch {
	t.Helper()

	var found []cronJobPatch
	for i, p := range k.Patches {
		var shape any
		if err := yaml.Unmarshal([]byte(p.Patch), &shape); err != nil {
			t.Fatalf("parsing patches[%d]: %v", i, err)
		}
		if _, isDocument := shape.(map[string]any); !isDocument {
			continue
		}
		var doc cronJobPatch
		if err := yaml.Unmarshal([]byte(p.Patch), &doc); err != nil {
			t.Fatalf("parsing patches[%d]: %v", i, err)
		}
		if doc.Kind == "CronJob" && doc.Metadata.Name == cronJob {
			found = append(found, doc)
		}
	}

	if len(found) != 1 {
		t.Fatalf("%s holds %d strategic merge patches against CronJob %s, want one: two of them would leave which env list is merged to the order of the file",
			kustomizationFile, len(found), cronJob)
	}
	return found[0]
}

// deploymentPatchOf returns the one strategic merge patch against the named
// Deployment, skipping the JSON patches by their shape the way cronJobPatchOf
// does.
func deploymentPatchOf(t *testing.T, k kustomization, name string) deploymentPatch {
	t.Helper()

	var found []deploymentPatch
	for i, p := range k.Patches {
		var shape any
		if err := yaml.Unmarshal([]byte(p.Patch), &shape); err != nil {
			t.Fatalf("parsing patches[%d]: %v", i, err)
		}
		if _, isDocument := shape.(map[string]any); !isDocument {
			continue
		}
		var doc deploymentPatch
		if err := yaml.Unmarshal([]byte(p.Patch), &doc); err != nil {
			t.Fatalf("parsing patches[%d]: %v", i, err)
		}
		if doc.Kind == "Deployment" && doc.Metadata.Name == name {
			found = append(found, doc)
		}
	}

	if len(found) != 1 {
		t.Fatalf("%s holds %d strategic merge patches against Deployment %s, want one: two of them would leave which env list is merged to the order of the file",
			kustomizationFile, len(found), name)
	}
	return found[0]
}

// containerNamed returns one container of a patched pod. The name is what
// strategic merge matches on, so a patch naming a container the base does not
// have adds a second one instead of setting anything.
func containerNamed(t *testing.T, patch cronJobPatch, name string) container {
	t.Helper()

	for _, c := range patch.Spec.JobTemplate.Spec.Template.Spec.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("the patch against CronJob %s carries no container %q", patch.Metadata.Name, name)
	return container{}
}

// envValue reports what one variable of a container is set to, and whether the
// patch names it at all.
func envValue(c container, name string) (string, bool) {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}
