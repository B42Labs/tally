// Package config parses the Reporting API's environment configuration. The HTTP
// server and the admin CLI load the same Config and then run the validation
// gate that fits them, so the CLI is never blocked by a setting only a
// listening server needs.
//
// Configuration comes from the environment alone, prefixed TALLY_. Secrets also
// accept the *_FILE convention, which is how a Kubernetes Secret volume reaches
// the process without the value appearing in a pod spec.
//
// The normative specification is roadmap/00-conventions.md section 8.
package config

import (
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"

	"github.com/caarlos0/env/v11"

	"github.com/b42labs/tally/internal/core/costalert"
	"github.com/b42labs/tally/internal/core/envsecret"
	"github.com/b42labs/tally/internal/core/project"
)

// The variables this package reads. They are named here because the errors
// quote them: an operator gets the variable to fix, not a Go field name.
const (
	envLogLevel           = "TALLY_LOG_LEVEL"
	envHTTPPort           = "TALLY_REPORTING_HTTP_PORT"
	envDBURL              = "TALLY_REPORTING_DB_URL"
	envDBMaxConns         = "TALLY_REPORTING_DB_MAX_CONNS"
	envEngineDBURL        = "TALLY_REPORTING_ENGINE_DB_URL"
	envEngineDBMaxConns   = "TALLY_REPORTING_ENGINE_DB_MAX_CONNS"
	envAuthMode           = "TALLY_REPORTING_AUTH_MODE"
	envInternalToken      = "TALLY_REPORTING_INTERNAL_TOKEN"
	envUnhealthyThreshold = "TALLY_REPORTING_UNHEALTHY_THRESHOLD_S"
	envOIDCJWKSURL        = "TALLY_REPORTING_OIDC_JWKS_URL"
	envRequireSizeSchema  = "TALLY_INGEST_REQUIRE_SIZE_SCHEMA"
	envAttributingTypes   = "TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES"
	envCloudsConfig       = "TALLY_REPORTING_CLOUDS_CONFIG"
	envSyncAllowAt        = "TALLY_REPORTING_SYNC_ALLOW_AT"
	envSyncBudget         = "TALLY_REPORTING_SYNC_BUDGET_S"
	envSyncSettle         = "TALLY_REPORTING_SYNC_SETTLE_S"
	envMetricsEnabled     = "TALLY_METRICS_ENABLED"
	envMetricsRefresh     = "TALLY_REPORTING_METRICS_REFRESH_S"
	envAnomalyFactor      = "TALLY_REPORTING_COST_ANOMALY_FACTOR"
	envAnomalyMinDaily    = "TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST"
	envCostAlertMax       = "TALLY_REPORTING_COST_ALERT_MAX_PROJECTS"
	envUnattachedDays     = "TALLY_REPORTING_UNATTACHED_VOLUME_DAYS"
	envUnattachedRefresh  = "TALLY_REPORTING_UNATTACHED_VOLUME_REFRESH_S"
	envVMURL              = "TALLY_REPORTING_VM_URL"
	envUsageQueries       = "TALLY_REPORTING_USAGE_QUERIES"
	envUsageDays          = "TALLY_REPORTING_INSTANCE_USAGE_DAYS"
	envUsageRetention     = "TALLY_REPORTING_INSTANCE_USAGE_RETENTION_DAYS"
	envUsageRefresh       = "TALLY_REPORTING_INSTANCE_USAGE_REFRESH_S"
	envIdleCPU            = "TALLY_REPORTING_INSTANCE_IDLE_CPU_PERCENT"
	envIdleNetwork        = "TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS"
	envIdleDisk           = "TALLY_REPORTING_INSTANCE_IDLE_DISK_BPS"
	envOversizedCPU       = "TALLY_REPORTING_INSTANCE_OVERSIZED_CPU_PERCENT"
	envOversizedMemory    = "TALLY_REPORTING_INSTANCE_OVERSIZED_MEMORY_PERCENT"
	envLoadCPU            = "TALLY_REPORTING_INSTANCE_LOAD_CPU_PERCENT"
	envLoadMemory         = "TALLY_REPORTING_INSTANCE_LOAD_MEMORY_PERCENT"
	envLoadMinSeconds     = "TALLY_REPORTING_INSTANCE_LOAD_MIN_S"
	envNetworkIdleDays    = "TALLY_REPORTING_NETWORK_IDLE_DAYS"
	envNetworkRefresh     = "TALLY_REPORTING_NETWORK_REFRESH_S"
)

// EnvNames is every variable this package reads, including the *_FILE
// companions of the secrets. Tests blank all of them, so a value in the
// developer's shell never reaches the code under test.
var EnvNames = []string{
	envLogLevel,
	envHTTPPort,
	envDBURL,
	envDBURL + envsecret.Suffix,
	envDBMaxConns,
	envEngineDBURL,
	envEngineDBURL + envsecret.Suffix,
	envEngineDBMaxConns,
	envAuthMode,
	envInternalToken,
	envInternalToken + envsecret.Suffix,
	envUnhealthyThreshold,
	envOIDCJWKSURL,
	envRequireSizeSchema,
	envAttributingTypes,
	envCloudsConfig,
	envSyncAllowAt,
	envSyncBudget,
	envSyncSettle,
	envMetricsEnabled,
	envMetricsRefresh,
	envAnomalyFactor,
	envAnomalyMinDaily,
	envCostAlertMax,
	envUnattachedDays,
	envUnattachedRefresh,
	envVMURL,
	envUsageQueries,
	envUsageDays,
	envUsageRetention,
	envUsageRefresh,
	envIdleCPU,
	envIdleNetwork,
	envIdleDisk,
	envOversizedCPU,
	envOversizedMemory,
	envLoadCPU,
	envLoadMemory,
	envLoadMinSeconds,
	envNetworkIdleDays,
	envNetworkRefresh,
}

// The accepted values of TALLY_REPORTING_AUTH_MODE.
const (
	authModeEnforced = "enforced"
	authModeDisabled = "disabled"
)

// maxSyncBudgetSeconds caps TALLY_REPORTING_SYNC_BUDGET_S at one day. No run
// needs more, and the cap keeps the conversion to time.Duration far from
// overflow.
const maxSyncBudgetSeconds = 86400

// maxSyncSettleSeconds caps TALLY_REPORTING_SYNC_SETTLE_S at one hour. A larger
// window would hold every correction of a recent change back for longer than
// any sync schedule runs apart.
const maxSyncSettleSeconds = 3600

// maxUnattachedVolumeDays caps TALLY_REPORTING_UNATTACHED_VOLUME_DAYS at ten
// years, the bound the min_days parameter of the Reporting API has.
const maxUnattachedVolumeDays = 3650

// maxNetworkIdleDays caps TALLY_REPORTING_NETWORK_IDLE_DAYS at ten years, the
// bound the min_days parameter of the network usage reports has.
const maxNetworkIdleDays = 3650

// The bounds of the two instance usage settings counted in days. The window is
// capped at 90 days, the bound the days parameter of the Reporting API has, and
// the retention starts there, so no window reaches past it.
const (
	maxInstanceUsageDays          = 90
	minInstanceUsageRetentionDays = 90
	maxInstanceUsageRetentionDays = 3650
)

// maxInstanceLoadSeconds caps TALLY_REPORTING_INSTANCE_LOAD_MIN_S at the
// longest window, in seconds: no instance spends more time above a threshold.
const maxInstanceLoadSeconds = maxInstanceUsageDays * 86400

// logLevels maps the accepted values of TALLY_LOG_LEVEL to their slog level.
// The match is exact: a lower-case "info" is a typo, and silently accepting it
// would hide the mistake behind a working service.
var logLevels = map[string]slog.Level{
	"DEBUG": slog.LevelDebug,
	"INFO":  slog.LevelInfo,
	"WARN":  slog.LevelWarn,
	"ERROR": slog.LevelError,
}

// Config is the Reporting API's resolved configuration. Every field is final by
// the time Load returns: file-backed secrets hold their content, and the two
// enumerated fields hold a value this package accepts.
type Config struct {
	// LogLevel is the slog threshold, one of DEBUG, INFO, WARN, or ERROR.
	LogLevel string `env:"TALLY_LOG_LEVEL" envDefault:"INFO"`
	// HTTPPort is the port the API server listens on.
	HTTPPort int `env:"TALLY_REPORTING_HTTP_PORT" envDefault:"8080"`
	// DBURL is the PostgreSQL connection string. It has no default because a
	// guessed database is worse than none. Supports the *_FILE convention.
	DBURL string `env:"TALLY_REPORTING_DB_URL"`
	// DBMaxConns bounds the connection pool. It is sized against the database's
	// max_connections divided by the replica count, which is what pgxpool cannot
	// know: left to itself it derives the bound from the node's CPU count, so a
	// pod landing on a large node opens far more connections than the database
	// budgeted for.
	DBMaxConns int32 `env:"TALLY_REPORTING_DB_MAX_CONNS" envDefault:"10"`
	// EngineDBURL is the connection string of the engine database, as the
	// login role tally_reporting, which may only select. It is optional: a
	// deployment that leaves it empty serves no rated cost and no pricing
	// model, and the run, billing-period and pricing operations answer 404.
	// Supports the *_FILE convention.
	EngineDBURL string `env:"TALLY_REPORTING_ENGINE_DB_URL"`
	// EngineDBMaxConns bounds the pool on the engine database, for the reason
	// DBMaxConns bounds its own. It is small because every request it serves
	// is one read: of a finished run, of the cost snapshots, or of the pricing
	// model that rates a period.
	EngineDBMaxConns int32 `env:"TALLY_REPORTING_ENGINE_DB_MAX_CONNS" envDefault:"4"`
	// AuthMode is "enforced" or "disabled". Disabled short-circuits every
	// authentication middleware and exists for development and tests only.
	AuthMode string `env:"TALLY_REPORTING_AUTH_MODE" envDefault:"enforced"`
	// InternalToken is the shared secret guarding the /internal/* routes.
	// Supports the *_FILE convention.
	InternalToken string `env:"TALLY_REPORTING_INTERNAL_TOKEN"`
	// UnhealthyThresholdSeconds is how long readiness may keep failing before
	// liveness fails too and the orchestrator restarts the pod.
	UnhealthyThresholdSeconds int `env:"TALLY_REPORTING_UNHEALTHY_THRESHOLD_S" envDefault:"600"`
	// OIDCJWKSURL points at an OIDC provider's JWKS. It is the extension point
	// for accepting Bearer JWTs, and nothing implements it yet, so a set value
	// refuses startup instead of being ignored.
	OIDCJWKSURL string `env:"TALLY_REPORTING_OIDC_JWKS_URL"`
	// RequireSizeSchema is ingest's strict mode: when true, an event whose
	// payload carries a size for a (platform, resource_type) pair with no
	// registered schema is rejected; the default accepts it unvalidated, so a
	// registry that lags behind a new resource type does not stop collection.
	// The variable has no REPORTING infix because roadmap section WP 1.3 names
	// it TALLY_INGEST_REQUIRE_SIZE_SCHEMA.
	RequireSizeSchema bool `env:"TALLY_INGEST_REQUIRE_SIZE_SCHEMA" envDefault:"false"`
	// AttributingRelationTypes are the relation types the cycle guard walks when
	// a relation is created; an empty list disables the guard. Setting the
	// variable to the empty string yields that empty list. "member_of" and
	// "managed_by" reach a virtual project and attribute no cost, so a list
	// naming either is refused.
	AttributingRelationTypes []string `env:"TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES" envDefault:"infrastructure_tenant"`
	// CloudsConfigPath is the path to the deployment's clouds YAML, the file the
	// reconciliation framework reads at startup to learn which clouds it can
	// sync. It has no *_FILE companion because the value is a path already, not
	// a secret. Unset is valid and means no clouds are configured, so every sync
	// answers 404. Whether the file exists and parses is checked by
	// reconciliation.LoadConfig, not here.
	CloudsConfigPath string `env:"TALLY_REPORTING_CLOUDS_CONFIG"`
	// SyncAllowAt lets POST /internal/sync/{cloud} take the instant a run is at
	// from its request body, which the run then stamps its row and its
	// corrections with instead of reading a clock. It is for a development
	// deployment reconciling a simulated cloud, whose clock is not the wall
	// clock; a production deployment keeps the default, where such a request is
	// refused before a run starts.
	SyncAllowAt bool `env:"TALLY_REPORTING_SYNC_ALLOW_AT" envDefault:"false"`
	// SyncBudgetSeconds is how long one run of POST /internal/sync/{cloud} may
	// take. A run that has not finished by then ends failed and is answered 500.
	// The route holds its response open for the budget and 15 seconds more,
	// whatever the server's write timeout is for the other routes, so a caller
	// needs a timeout of the budget plus 20 seconds. A cloud whose enumeration
	// does not fit the default needs a larger value. A running sync keeps one
	// connection of TALLY_REPORTING_DB_MAX_CONNS checked out for as long as it
	// runs and takes a second one for each write, so the pool has to hold one
	// connection per cloud synced at the same time on top of what the API's other
	// routes need.
	SyncBudgetSeconds int `env:"TALLY_REPORTING_SYNC_BUDGET_S" envDefault:"45"`
	// SyncSettleSeconds is how long before a sync run a change must lie for the
	// run to correct it. A run books no correction for a resource the platform
	// changed, or the projection recorded an event for, within this many seconds
	// before the run: the notification of that change may still be on its way.
	// The next run books the correction if the difference is still there. 0 turns
	// the window off. A resource the platform reports as in transition is
	// deferred whatever this is set to. Keep it below the interval the sync is
	// scheduled at.
	SyncSettleSeconds int `env:"TALLY_REPORTING_SYNC_SETTLE_S" envDefault:"60"`
	// MetricsEnabled exposes the instrumentation: false makes GET /metrics answer
	// 404 and stops the gauge refreshers. The instruments still exist and keep
	// counting either way, so turning the flag back on costs nothing and loses
	// only the samples of the window it was off. The variable has no REPORTING
	// infix because roadmap section 8 lists it among the common variables every
	// service reads.
	MetricsEnabled bool `env:"TALLY_METRICS_ENABLED" envDefault:"true"`
	// MetricsRefreshSeconds is the interval on which the tally_current_resources
	// gauge is re-derived from the projection.
	MetricsRefreshSeconds int `env:"TALLY_REPORTING_METRICS_REFRESH_S" envDefault:"60"`
	// CostAnomalyFactor is how many times the mean cost per day of the recent
	// days the last full UTC day of a project has to cost for the alert rule
	// TallyProjectCostAnomaly to fire. A project whose cost_alerts metadata
	// carries an anomaly_factor uses that one instead. It must be above 1 and at
	// most 100, the bounds the metadata member has.
	CostAnomalyFactor float64 `env:"TALLY_REPORTING_COST_ANOMALY_FACTOR" envDefault:"2"`
	// CostAnomalyMinDailyCost is the cost of the last full UTC day below which
	// TallyProjectCostAnomaly stays quiet, in the currency the billing period is
	// rated in. It keeps a project that costs almost nothing from alerting each
	// time that small amount doubles. 0 lets every day count. It must be a
	// finite number that is not negative.
	CostAnomalyMinDailyCost float64 `env:"TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST" envDefault:"1"`
	// CostAlertMaxProjects bounds how many projects the cost per day, trend and
	// anomaly factor gauges carry. Above it the projects whose last full day
	// cost the most are kept, and tally_cost_projects_dropped counts the rest.
	// The bound keeps the series count of /metrics apart from the number of
	// projects a cloud bills. It must be positive.
	CostAlertMaxProjects int `env:"TALLY_REPORTING_COST_ALERT_MAX_PROJECTS" envDefault:"2000"`
	// UnattachedVolumeDays is how many days an OpenStack volume has to stay
	// in a state other than in-use before the unattached-volume report lists
	// it. The two report operations apply it to a request that names no
	// min_days, and the unattached-volume gauges count under it. It must be
	// between 0 and 3650.
	UnattachedVolumeDays int `env:"TALLY_REPORTING_UNATTACHED_VOLUME_DAYS" envDefault:"30"`
	// UnattachedVolumeRefreshSeconds is the interval on which the
	// unattached-volume gauges are summed again. One refresh reads and prices
	// every unattached volume of the fleet, so it runs less often than the
	// count of tally_current_resources. It must be positive.
	UnattachedVolumeRefreshSeconds int `env:"TALLY_REPORTING_UNATTACHED_VOLUME_REFRESH_S" envDefault:"900"`
	// VMURL is the base URL of the VictoriaMetrics read endpoint the instance
	// usage is measured from, such as http://victoriametrics:8428. It is
	// optional: left empty, nothing is measured, the instance usage gauges have
	// no series, and the instance usage operations answer 404. The network
	// usage reports still answer, with every bound resource unmeasured and no
	// daily traffic.
	// counters.NewVMClient checks it at startup, and it must be http or https
	// with a host.
	VMURL string `env:"TALLY_REPORTING_VM_URL"`
	// UsageQueriesPath is the path to the usage queries file, the MetricsQL
	// expressions the instance usage is measured with. Left empty, the file
	// embedded in the binary is used, which reads the series names the simulator
	// pushes. instanceusage.LoadQueries reads the file at startup, and only when
	// TALLY_REPORTING_VM_URL is set. A file without the optional egress
	// expression measures no sent bytes, and the start logs a warning that names
	// it.
	UsageQueriesPath string `env:"TALLY_REPORTING_USAGE_QUERIES"`
	// InstanceUsageDays is how many full UTC days the instance usage report
	// judges an instance over. The pass measures the missing ones among them,
	// the two report operations apply it to a request that names no days, and
	// the instance usage gauges count under it. It must be between 1 and 90.
	InstanceUsageDays int `env:"TALLY_REPORTING_INSTANCE_USAGE_DAYS" envDefault:"30"`
	// InstanceUsageRetentionDays is how many days back a measured day is kept.
	// The pass deletes the older ones. It must be between 90 and 3650.
	InstanceUsageRetentionDays int `env:"TALLY_REPORTING_INSTANCE_USAGE_RETENTION_DAYS" envDefault:"400"`
	// InstanceUsageRefreshSeconds is the interval on which the instance usage
	// gauges are summed again. The rows behind them change once a day. It must
	// be positive.
	InstanceUsageRefreshSeconds int `env:"TALLY_REPORTING_INSTANCE_USAGE_REFRESH_S" envDefault:"3600"`
	// InstanceIdleCPUPercent is the share of its vCPUs an instance has to stay
	// below in its busiest hour to be idle. It must be between 0 and 100, and 0
	// finds no measured instance idle.
	InstanceIdleCPUPercent float64 `env:"TALLY_REPORTING_INSTANCE_IDLE_CPU_PERCENT" envDefault:"5"`
	// InstanceIdleNetworkBPS is the network traffic, in bytes per second in and
	// out together, an instance has to stay below in its busiest hour to be
	// idle. It must be a finite number that is not negative.
	InstanceIdleNetworkBPS float64 `env:"TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS" envDefault:"10240"`
	// InstanceIdleDiskBPS is the disk traffic, in bytes per second read and
	// written together, an instance has to stay below in its busiest hour to be
	// idle. It must be a finite number that is not negative.
	InstanceIdleDiskBPS float64 `env:"TALLY_REPORTING_INSTANCE_IDLE_DISK_BPS" envDefault:"10240"`
	// InstanceOversizedCPUPercent is the share of its vCPUs an instance that is
	// not idle has to stay below in its busiest hour to be oversized. It must be
	// between 0 and 100.
	InstanceOversizedCPUPercent float64 `env:"TALLY_REPORTING_INSTANCE_OVERSIZED_CPU_PERCENT" envDefault:"30"`
	// InstanceOversizedMemoryPercent is the share of its memory an instance that
	// is not idle has to stay below in its busiest hour to be oversized. It must
	// be between 0 and 100.
	InstanceOversizedMemoryPercent float64 `env:"TALLY_REPORTING_INSTANCE_OVERSIZED_MEMORY_PERCENT" envDefault:"50"`
	// InstanceLoadCPUPercent is the share of its vCPUs an instance's CPU has to
	// be above at a five-minute step for the step to count as time at the
	// limit, against the smallest size it had on the day. It is counted when a
	// day is measured and stored with the day, and the instance load report
	// counts only the days measured under the value it has now. After a change,
	// tally-reporting-admin measure-instance-usage counts the earlier days
	// again. It must be between 0 and 100.
	InstanceLoadCPUPercent float64 `env:"TALLY_REPORTING_INSTANCE_LOAD_CPU_PERCENT" envDefault:"90"`
	// InstanceLoadMemoryPercent is the share of its memory an instance's memory
	// has to be above at a five-minute step for the step to count as time at the
	// limit, counted and stored as InstanceLoadCPUPercent is. It must be between
	// 0 and 100.
	InstanceLoadMemoryPercent float64 `env:"TALLY_REPORTING_INSTANCE_LOAD_MEMORY_PERCENT" envDefault:"90"`
	// InstanceLoadMinSeconds is how long, in seconds, an instance's time above
	// one of the two load thresholds has to add up to over the counted days of
	// the window for the instance load report to list it. The list and the
	// project sums of the report apply it to a request that names no
	// min_seconds, and the instance load gauges count under it. It must be
	// between 0 and 7776000, the longest window.
	InstanceLoadMinSeconds int `env:"TALLY_REPORTING_INSTANCE_LOAD_MIN_S" envDefault:"86400"`
	// NetworkIdleDays is how many days a floating IP or router has to be
	// unbound, or bound without traffic, before the network usage report
	// calls it idle. The three report operations apply it to a request that
	// names no min_days, and the network usage gauges count under it. It must
	// be between 1 and 3650.
	NetworkIdleDays int `env:"TALLY_REPORTING_NETWORK_IDLE_DAYS" envDefault:"30"`
	// NetworkRefreshSeconds is the interval on which the network usage gauges
	// are summed again. The rows behind them change with each sync and each
	// measured day. It must be positive.
	NetworkRefreshSeconds int `env:"TALLY_REPORTING_NETWORK_REFRESH_S" envDefault:"900"`
}

// Load reads the environment, resolves the file-backed secrets, and checks the
// enumerated values. It does not check whether the required values are present:
// which ones are required depends on the caller, which is what ValidateServer
// and ValidateAdmin decide.
func Load() (Config, error) {
	cfg, err := env.ParseAs[Config]()
	if err != nil {
		return Config{}, fmt.Errorf("parsing the environment: %w", err)
	}

	if cfg.DBURL, err = envsecret.Resolve(envDBURL, cfg.DBURL); err != nil {
		return Config{}, err
	}
	if cfg.EngineDBURL, err = envsecret.Resolve(envEngineDBURL, cfg.EngineDBURL); err != nil {
		return Config{}, err
	}
	if cfg.InternalToken, err = envsecret.Resolve(envInternalToken, cfg.InternalToken); err != nil {
		return Config{}, err
	}

	if _, ok := logLevels[cfg.LogLevel]; !ok {
		return Config{}, fmt.Errorf("%s: %q must be DEBUG, INFO, WARN, or ERROR", envLogLevel, cfg.LogLevel)
	}
	if cfg.AuthMode != authModeEnforced && cfg.AuthMode != authModeDisabled {
		return Config{}, fmt.Errorf("%s: %q must be %q or %q", envAuthMode, cfg.AuthMode, authModeEnforced, authModeDisabled)
	}
	// Zero reads as "no threshold" and does the opposite: the first failed ping
	// already outlasts it, so liveness fails immediately and every replica
	// restarts at once, which is the storm the threshold exists to prevent.
	if cfg.UnhealthyThresholdSeconds <= 0 {
		return Config{}, fmt.Errorf("%s: %d must be positive", envUnhealthyThreshold, cfg.UnhealthyThresholdSeconds)
	}
	if cfg.DBMaxConns <= 0 {
		return Config{}, fmt.Errorf("%s: %d must be positive", envDBMaxConns, cfg.DBMaxConns)
	}
	if cfg.EngineDBMaxConns <= 0 {
		return Config{}, fmt.Errorf("%s: %d must be positive", envEngineDBMaxConns, cfg.EngineDBMaxConns)
	}
	if cfg.MetricsRefreshSeconds <= 0 {
		return Config{}, fmt.Errorf("%s: %d must be positive", envMetricsRefresh, cfg.MetricsRefreshSeconds)
	}
	// The bounds of the factor are those of the anomaly_factor member a project
	// carries. The negated test also refuses NaN, which compares false.
	if !(cfg.CostAnomalyFactor > costalert.MinAnomalyFactor && cfg.CostAnomalyFactor <= costalert.MaxAnomalyFactor) {
		return Config{}, fmt.Errorf("%s: %g must be above %g and at most %g", envAnomalyFactor,
			cfg.CostAnomalyFactor, costalert.MinAnomalyFactor, costalert.MaxAnomalyFactor)
	}
	if math.IsNaN(cfg.CostAnomalyMinDailyCost) || math.IsInf(cfg.CostAnomalyMinDailyCost, 0) {
		return Config{}, fmt.Errorf("%s: %g must be a finite number", envAnomalyMinDaily, cfg.CostAnomalyMinDailyCost)
	}
	if cfg.CostAnomalyMinDailyCost < 0 {
		return Config{}, fmt.Errorf("%s: %g must not be negative", envAnomalyMinDaily, cfg.CostAnomalyMinDailyCost)
	}
	if cfg.CostAlertMaxProjects <= 0 {
		return Config{}, fmt.Errorf("%s: %d must be positive", envCostAlertMax, cfg.CostAlertMaxProjects)
	}
	if cfg.UnattachedVolumeDays < 0 {
		return Config{}, fmt.Errorf("%s: %d must not be negative", envUnattachedDays, cfg.UnattachedVolumeDays)
	}
	if cfg.UnattachedVolumeDays > maxUnattachedVolumeDays {
		return Config{}, fmt.Errorf("%s: %d must be at most %d", envUnattachedDays, cfg.UnattachedVolumeDays,
			maxUnattachedVolumeDays)
	}
	if cfg.UnattachedVolumeRefreshSeconds <= 0 {
		return Config{}, fmt.Errorf("%s: %d must be positive", envUnattachedRefresh, cfg.UnattachedVolumeRefreshSeconds)
	}
	if cfg.NetworkIdleDays <= 0 {
		return Config{}, fmt.Errorf("%s: %d must be positive", envNetworkIdleDays, cfg.NetworkIdleDays)
	}
	if cfg.NetworkIdleDays > maxNetworkIdleDays {
		return Config{}, fmt.Errorf("%s: %d must be at most %d", envNetworkIdleDays, cfg.NetworkIdleDays,
			maxNetworkIdleDays)
	}
	if cfg.NetworkRefreshSeconds <= 0 {
		return Config{}, fmt.Errorf("%s: %d must be positive", envNetworkRefresh, cfg.NetworkRefreshSeconds)
	}
	if err := cfg.checkInstanceUsage(); err != nil {
		return Config{}, err
	}
	// A zero budget is a deadline that has already passed, so every run would
	// end before it lists anything.
	if cfg.SyncBudgetSeconds <= 0 {
		return Config{}, fmt.Errorf("%s: %d must be positive", envSyncBudget, cfg.SyncBudgetSeconds)
	}
	if cfg.SyncBudgetSeconds > maxSyncBudgetSeconds {
		return Config{}, fmt.Errorf("%s: %d must be at most %d", envSyncBudget, cfg.SyncBudgetSeconds, maxSyncBudgetSeconds)
	}
	if cfg.SyncSettleSeconds < 0 {
		return Config{}, fmt.Errorf("%s: %d must not be negative", envSyncSettle, cfg.SyncSettleSeconds)
	}
	if cfg.SyncSettleSeconds > maxSyncSettleSeconds {
		return Config{}, fmt.Errorf("%s: %d must be at most %d", envSyncSettle, cfg.SyncSettleSeconds, maxSyncSettleSeconds)
	}
	// env applies the default to a variable set to the empty string, the same as
	// to an unset one, so the raw value is what tells the two apart. Only the
	// explicit empty value disables the cycle guard; anything else that parses
	// into an empty entry is a stray comma, which would otherwise silently mean
	// a relation type no relation has.
	raw, isSet := os.LookupEnv(envAttributingTypes)
	if isSet && raw == "" {
		cfg.AttributingRelationTypes = []string{}
	}
	if slices.Contains(cfg.AttributingRelationTypes, "") {
		return Config{}, fmt.Errorf("%s: %q must not contain an empty relation type", envAttributingTypes, raw)
	}
	// "member_of" and "managed_by" carry structure rather than money: a reseller
	// is never billed its customer's usage, a meta-project never absorbs its
	// members' costs. A list naming either is refused, not defaulted away.
	for _, relationType := range cfg.AttributingRelationTypes {
		if project.IsVirtualRelationType(relationType) {
			return Config{}, fmt.Errorf("%s: %q reaches a virtual project and attributes no cost", envAttributingTypes, relationType)
		}
	}

	return cfg, nil
}

// checkInstanceUsage checks the bounds of the instance usage settings. The URL
// and the queries file are checked by what reads them at startup.
func (c Config) checkInstanceUsage() error {
	if c.InstanceUsageDays <= 0 {
		return fmt.Errorf("%s: %d must be positive", envUsageDays, c.InstanceUsageDays)
	}
	if c.InstanceUsageDays > maxInstanceUsageDays {
		return fmt.Errorf("%s: %d must be at most %d", envUsageDays, c.InstanceUsageDays, maxInstanceUsageDays)
	}
	if c.InstanceUsageRetentionDays < minInstanceUsageRetentionDays {
		return fmt.Errorf("%s: %d must be at least %d", envUsageRetention, c.InstanceUsageRetentionDays,
			minInstanceUsageRetentionDays)
	}
	if c.InstanceUsageRetentionDays > maxInstanceUsageRetentionDays {
		return fmt.Errorf("%s: %d must be at most %d", envUsageRetention, c.InstanceUsageRetentionDays,
			maxInstanceUsageRetentionDays)
	}
	if c.InstanceUsageRefreshSeconds <= 0 {
		return fmt.Errorf("%s: %d must be positive", envUsageRefresh, c.InstanceUsageRefreshSeconds)
	}
	for _, threshold := range []struct {
		name    string
		value   float64
		percent bool
	}{
		{envIdleCPU, c.InstanceIdleCPUPercent, true},
		{envIdleNetwork, c.InstanceIdleNetworkBPS, false},
		{envIdleDisk, c.InstanceIdleDiskBPS, false},
		{envOversizedCPU, c.InstanceOversizedCPUPercent, true},
		{envOversizedMemory, c.InstanceOversizedMemoryPercent, true},
		{envLoadCPU, c.InstanceLoadCPUPercent, true},
		{envLoadMemory, c.InstanceLoadMemoryPercent, true},
	} {
		if math.IsNaN(threshold.value) || math.IsInf(threshold.value, 0) {
			return fmt.Errorf("%s: %g must be a finite number", threshold.name, threshold.value)
		}
		if threshold.value < 0 {
			return fmt.Errorf("%s: %g must not be negative", threshold.name, threshold.value)
		}
		if threshold.percent && threshold.value > 100 {
			return fmt.Errorf("%s: %g must be at most 100", threshold.name, threshold.value)
		}
	}
	if c.InstanceLoadMinSeconds < 0 {
		return fmt.Errorf("%s: %d must not be negative", envLoadMinSeconds, c.InstanceLoadMinSeconds)
	}
	if c.InstanceLoadMinSeconds > maxInstanceLoadSeconds {
		return fmt.Errorf("%s: %d must be at most %d", envLoadMinSeconds, c.InstanceLoadMinSeconds,
			maxInstanceLoadSeconds)
	}
	return nil
}

// ValidateServer is the API server's startup gate. It refuses a configuration
// the server cannot honor instead of starting and failing per request.
func (c Config) ValidateServer() error {
	if err := c.requireDBURL(); err != nil {
		return err
	}
	if c.AuthMode == authModeEnforced && c.InternalToken == "" {
		return fmt.Errorf("%s: must be set unless %s is %q", envInternalToken, envAuthMode, authModeDisabled)
	}
	if c.OIDCJWKSURL != "" {
		return fmt.Errorf("%s: OIDC authentication is not implemented", envOIDCJWKSURL)
	}
	return nil
}

// ValidateAdmin is the admin CLI's startup gate. The CLI works on the database
// directly and serves nothing, so the connection string is all it needs.
func (c Config) ValidateAdmin() error {
	return c.requireDBURL()
}

// requireDBURL holds the one check both gates share, so both name the missing
// variable the same way.
func (c Config) requireDBURL() error {
	if c.DBURL == "" {
		return fmt.Errorf("%s: must be set", envDBURL)
	}
	return nil
}

// SlogLevel is the slog level that LogLevel names. A Config that never went
// through Load, and so carries an unchecked level, logs at info.
func (c Config) SlogLevel() slog.Level {
	if level, ok := logLevels[c.LogLevel]; ok {
		return level
	}
	return slog.LevelInfo
}
