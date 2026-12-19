package config_test

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/b42labs/tally/internal/reporting/config"
)

// setEnv applies vars and removes every other variable the package reads, so a
// test never inherits a value from the developer's shell. t.Setenv restores the
// previous environment when the test ends; removing a variable afterwards keeps
// that restoration intact, and it lets a test set a variable to the empty
// string to mean the empty value rather than the default.
func setEnv(t *testing.T, vars map[string]string) {
	t.Helper()

	for name := range vars {
		if !slices.Contains(config.EnvNames, name) {
			t.Fatalf("test sets %s, which the package does not read", name)
		}
	}
	for _, name := range config.EnvNames {
		value, set := vars[name]
		t.Setenv(name, value)
		if set {
			continue
		}
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("Unsetenv(%s): %v", name, err)
		}
	}
}

// writeSecret writes a file-mounted secret and returns its path.
func writeSecret(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

func TestLoadAppliesDefaults(t *testing.T) {
	setEnv(t, map[string]string{
		"TALLY_REPORTING_DB_URL":         "postgres://tally@localhost/tally",
		"TALLY_REPORTING_INTERNAL_TOKEN": "s3cret",
	})

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	if cfg.LogLevel != "INFO" {
		t.Errorf("LogLevel = %q, want %q", cfg.LogLevel, "INFO")
	}
	if cfg.HTTPPort != 8080 {
		t.Errorf("HTTPPort = %d, want 8080", cfg.HTTPPort)
	}
	if cfg.AuthMode != "enforced" {
		t.Errorf("AuthMode = %q, want %q", cfg.AuthMode, "enforced")
	}
	if cfg.UnhealthyThresholdSeconds != 600 {
		t.Errorf("UnhealthyThresholdSeconds = %d, want 600", cfg.UnhealthyThresholdSeconds)
	}
	if cfg.DBMaxConns != 10 {
		t.Errorf("DBMaxConns = %d, want 10", cfg.DBMaxConns)
	}
	// Rated cost is optional, so a deployment that names no engine database
	// loads and serves.
	if cfg.EngineDBURL != "" {
		t.Errorf("EngineDBURL = %q, want empty", cfg.EngineDBURL)
	}
	if cfg.EngineDBMaxConns != 4 {
		t.Errorf("EngineDBMaxConns = %d, want 4", cfg.EngineDBMaxConns)
	}
	if cfg.OIDCJWKSURL != "" {
		t.Errorf("OIDCJWKSURL = %q, want empty", cfg.OIDCJWKSURL)
	}
	if cfg.RequireSizeSchema {
		t.Error("RequireSizeSchema = true, want false")
	}
	if want := []string{"infrastructure_tenant"}; !slices.Equal(cfg.AttributingRelationTypes, want) {
		t.Errorf("AttributingRelationTypes = %q, want %q", cfg.AttributingRelationTypes, want)
	}
	if cfg.CloudsConfigPath != "" {
		t.Errorf("CloudsConfigPath = %q, want empty", cfg.CloudsConfigPath)
	}
	if cfg.SyncAllowAt {
		t.Error("SyncAllowAt = true, want false")
	}
	if cfg.SyncBudgetSeconds != 45 {
		t.Errorf("SyncBudgetSeconds = %d, want 45", cfg.SyncBudgetSeconds)
	}
	if cfg.SyncSettleSeconds != 60 {
		t.Errorf("SyncSettleSeconds = %d, want 60", cfg.SyncSettleSeconds)
	}
	if !cfg.MetricsEnabled {
		t.Error("MetricsEnabled = false, want true")
	}
	if cfg.MetricsRefreshSeconds != 60 {
		t.Errorf("MetricsRefreshSeconds = %d, want 60", cfg.MetricsRefreshSeconds)
	}
	if cfg.CostAnomalyFactor != 2 {
		t.Errorf("CostAnomalyFactor = %g, want 2", cfg.CostAnomalyFactor)
	}
	if cfg.CostAnomalyMinDailyCost != 1 {
		t.Errorf("CostAnomalyMinDailyCost = %g, want 1", cfg.CostAnomalyMinDailyCost)
	}
	if cfg.CostAlertMaxProjects != 2000 {
		t.Errorf("CostAlertMaxProjects = %d, want 2000", cfg.CostAlertMaxProjects)
	}
	if cfg.UnattachedVolumeDays != 30 {
		t.Errorf("UnattachedVolumeDays = %d, want 30", cfg.UnattachedVolumeDays)
	}
	if cfg.UnattachedVolumeRefreshSeconds != 900 {
		t.Errorf("UnattachedVolumeRefreshSeconds = %d, want 900", cfg.UnattachedVolumeRefreshSeconds)
	}
	if cfg.NetworkIdleDays != 30 {
		t.Errorf("NetworkIdleDays = %d, want 30", cfg.NetworkIdleDays)
	}
	if cfg.NetworkRefreshSeconds != 900 {
		t.Errorf("NetworkRefreshSeconds = %d, want 900", cfg.NetworkRefreshSeconds)
	}
	// Nothing is measured unless a deployment names the metrics store.
	if cfg.VMURL != "" || cfg.UsageQueriesPath != "" {
		t.Errorf("VMURL = %q, UsageQueriesPath = %q, want both empty", cfg.VMURL, cfg.UsageQueriesPath)
	}
	if cfg.InstanceUsageDays != 30 || cfg.InstanceUsageRetentionDays != 400 || cfg.InstanceUsageRefreshSeconds != 3600 {
		t.Errorf("InstanceUsageDays, RetentionDays, RefreshSeconds = %d, %d, %d, want 30, 400, 3600",
			cfg.InstanceUsageDays, cfg.InstanceUsageRetentionDays, cfg.InstanceUsageRefreshSeconds)
	}
	if cfg.InstanceIdleCPUPercent != 5 || cfg.InstanceIdleNetworkBPS != 10240 || cfg.InstanceIdleDiskBPS != 10240 {
		t.Errorf("the idle thresholds = %g, %g, %g, want 5, 10240, 10240",
			cfg.InstanceIdleCPUPercent, cfg.InstanceIdleNetworkBPS, cfg.InstanceIdleDiskBPS)
	}
	if cfg.InstanceOversizedCPUPercent != 30 || cfg.InstanceOversizedMemoryPercent != 50 {
		t.Errorf("the oversized thresholds = %g, %g, want 30, 50",
			cfg.InstanceOversizedCPUPercent, cfg.InstanceOversizedMemoryPercent)
	}
	if cfg.InstanceLoadCPUPercent != 90 || cfg.InstanceLoadMemoryPercent != 90 || cfg.InstanceLoadMinSeconds != 86400 {
		t.Errorf("the load settings = %g, %g, %d, want 90, 90, 86400",
			cfg.InstanceLoadCPUPercent, cfg.InstanceLoadMemoryPercent, cfg.InstanceLoadMinSeconds)
	}
	if err := cfg.ValidateServer(); err != nil {
		t.Errorf("ValidateServer() error = %v, want nil", err)
	}
}

func TestLoadReadsExplicitValues(t *testing.T) {
	setEnv(t, map[string]string{
		"TALLY_LOG_LEVEL":                             "DEBUG",
		"TALLY_REPORTING_HTTP_PORT":                   "9090",
		"TALLY_REPORTING_DB_URL":                      "postgres://tally@db/tally",
		"TALLY_REPORTING_AUTH_MODE":                   "disabled",
		"TALLY_REPORTING_UNHEALTHY_THRESHOLD_S":       "30",
		"TALLY_REPORTING_DB_MAX_CONNS":                "4",
		"TALLY_REPORTING_ENGINE_DB_URL":               "postgres://tally_reporting@db/tally_engine",
		"TALLY_REPORTING_ENGINE_DB_MAX_CONNS":         "2",
		"TALLY_INGEST_REQUIRE_SIZE_SCHEMA":            "true",
		"TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES":  "infrastructure_tenant,same_owner",
		"TALLY_REPORTING_CLOUDS_CONFIG":               "/etc/tally/clouds.yaml",
		"TALLY_REPORTING_SYNC_ALLOW_AT":               "true",
		"TALLY_REPORTING_SYNC_BUDGET_S":               "600",
		"TALLY_REPORTING_SYNC_SETTLE_S":               "600",
		"TALLY_METRICS_ENABLED":                       "false",
		"TALLY_REPORTING_METRICS_REFRESH_S":           "15",
		"TALLY_REPORTING_COST_ANOMALY_FACTOR":         "3.5",
		"TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST": "12.5",
		"TALLY_REPORTING_COST_ALERT_MAX_PROJECTS":     "50",
	})

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}

	if cfg.DBMaxConns != 4 {
		t.Errorf("DBMaxConns = %d, want 4", cfg.DBMaxConns)
	}
	if want := "postgres://tally_reporting@db/tally_engine"; cfg.EngineDBURL != want {
		t.Errorf("EngineDBURL = %q, want %q", cfg.EngineDBURL, want)
	}
	if cfg.EngineDBMaxConns != 2 {
		t.Errorf("EngineDBMaxConns = %d, want 2", cfg.EngineDBMaxConns)
	}
	if !cfg.RequireSizeSchema {
		t.Error("RequireSizeSchema = false, want true")
	}
	if want := []string{"infrastructure_tenant", "same_owner"}; !slices.Equal(cfg.AttributingRelationTypes, want) {
		t.Errorf("AttributingRelationTypes = %q, want %q", cfg.AttributingRelationTypes, want)
	}

	if cfg.LogLevel != "DEBUG" {
		t.Errorf("LogLevel = %q, want %q", cfg.LogLevel, "DEBUG")
	}
	if cfg.HTTPPort != 9090 {
		t.Errorf("HTTPPort = %d, want 9090", cfg.HTTPPort)
	}
	if cfg.AuthMode != "disabled" {
		t.Errorf("AuthMode = %q, want %q", cfg.AuthMode, "disabled")
	}
	if cfg.UnhealthyThresholdSeconds != 30 {
		t.Errorf("UnhealthyThresholdSeconds = %d, want 30", cfg.UnhealthyThresholdSeconds)
	}
	if want := "/etc/tally/clouds.yaml"; cfg.CloudsConfigPath != want {
		t.Errorf("CloudsConfigPath = %q, want %q", cfg.CloudsConfigPath, want)
	}
	if !cfg.SyncAllowAt {
		t.Error("SyncAllowAt = false, want true")
	}
	if cfg.SyncBudgetSeconds != 600 {
		t.Errorf("SyncBudgetSeconds = %d, want 600", cfg.SyncBudgetSeconds)
	}
	if cfg.SyncSettleSeconds != 600 {
		t.Errorf("SyncSettleSeconds = %d, want 600", cfg.SyncSettleSeconds)
	}
	if cfg.MetricsEnabled {
		t.Error("MetricsEnabled = true, want false")
	}
	if cfg.MetricsRefreshSeconds != 15 {
		t.Errorf("MetricsRefreshSeconds = %d, want 15", cfg.MetricsRefreshSeconds)
	}
	if cfg.CostAnomalyFactor != 3.5 {
		t.Errorf("CostAnomalyFactor = %g, want 3.5", cfg.CostAnomalyFactor)
	}
	if cfg.CostAnomalyMinDailyCost != 12.5 {
		t.Errorf("CostAnomalyMinDailyCost = %g, want 12.5", cfg.CostAnomalyMinDailyCost)
	}
	if cfg.CostAlertMaxProjects != 50 {
		t.Errorf("CostAlertMaxProjects = %d, want 50", cfg.CostAlertMaxProjects)
	}
}

func TestLoadBoundsTheCostAlertSettings(t *testing.T) {
	loads := []struct {
		name, variable, value string
		check                 func(config.Config) bool
	}{
		{
			name: "a factor of 100 loads", variable: "TALLY_REPORTING_COST_ANOMALY_FACTOR", value: "100",
			check: func(c config.Config) bool { return c.CostAnomalyFactor == 100 },
		},
		{
			name: "a factor just above 1 loads", variable: "TALLY_REPORTING_COST_ANOMALY_FACTOR", value: "1.01",
			check: func(c config.Config) bool { return c.CostAnomalyFactor == 1.01 },
		},
		{
			name: "a minimum of 0 loads", variable: "TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST", value: "0",
			check: func(c config.Config) bool { return c.CostAnomalyMinDailyCost == 0 },
		},
		{
			name: "a limit of 1 loads", variable: "TALLY_REPORTING_COST_ALERT_MAX_PROJECTS", value: "1",
			check: func(c config.Config) bool { return c.CostAlertMaxProjects == 1 },
		},
		{
			name: "an empty factor is the default", variable: "TALLY_REPORTING_COST_ANOMALY_FACTOR", value: "",
			check: func(c config.Config) bool { return c.CostAnomalyFactor == 2 },
		},
	}
	for _, tc := range loads {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{
				"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally",
				tc.variable:              tc.value,
			})

			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("Load() error = %v, want nil", err)
			}
			if !tc.check(cfg) {
				t.Errorf("Load() = %+v, want %s read as %q", cfg, tc.variable, tc.value)
			}
		})
	}

	refusals := []struct {
		variable, value, want string
	}{
		{"TALLY_REPORTING_COST_ANOMALY_FACTOR", "1", "TALLY_REPORTING_COST_ANOMALY_FACTOR: 1 must be above 1 and at most 100"},
		{"TALLY_REPORTING_COST_ANOMALY_FACTOR", "0.5", "TALLY_REPORTING_COST_ANOMALY_FACTOR: 0.5 must be above 1 and at most 100"},
		{"TALLY_REPORTING_COST_ANOMALY_FACTOR", "100.5", "TALLY_REPORTING_COST_ANOMALY_FACTOR: 100.5 must be above 1 and at most 100"},
		{"TALLY_REPORTING_COST_ANOMALY_FACTOR", "101", "TALLY_REPORTING_COST_ANOMALY_FACTOR: 101 must be above 1 and at most 100"},
		{"TALLY_REPORTING_COST_ANOMALY_FACTOR", "NaN", "TALLY_REPORTING_COST_ANOMALY_FACTOR: NaN must be above 1 and at most 100"},
		{"TALLY_REPORTING_COST_ANOMALY_FACTOR", "two", "parsing the environment:"},
		{"TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST", "-0.01", "TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST: -0.01 must not be negative"},
		{"TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST", "-1", "TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST: -1 must not be negative"},
		{"TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST", "NaN", "TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST: NaN must be a finite number"},
		{"TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST", "Inf", "TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST: +Inf must be a finite number"},
		{"TALLY_REPORTING_COST_ALERT_MAX_PROJECTS", "0", "TALLY_REPORTING_COST_ALERT_MAX_PROJECTS: 0 must be positive"},
		{"TALLY_REPORTING_COST_ALERT_MAX_PROJECTS", "-1", "TALLY_REPORTING_COST_ALERT_MAX_PROJECTS: -1 must be positive"},
	}
	for _, tc := range refusals {
		t.Run(tc.variable+"="+tc.value, func(t *testing.T) {
			setEnv(t, map[string]string{
				"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally",
				tc.variable:              tc.value,
			})

			_, err := config.Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load() error = %v, want it to carry %q", err, tc.want)
			}
		})
	}
}

func TestLoadBoundsTheUnattachedVolumeSettings(t *testing.T) {
	loads := []struct {
		name, variable, value string
		check                 func(config.Config) bool
	}{
		{
			name: "a threshold of 0 loads", variable: "TALLY_REPORTING_UNATTACHED_VOLUME_DAYS", value: "0",
			check: func(c config.Config) bool { return c.UnattachedVolumeDays == 0 },
		},
		{
			name: "a threshold of 3650 loads", variable: "TALLY_REPORTING_UNATTACHED_VOLUME_DAYS", value: "3650",
			check: func(c config.Config) bool { return c.UnattachedVolumeDays == 3650 },
		},
		{
			name: "an interval of 1 loads", variable: "TALLY_REPORTING_UNATTACHED_VOLUME_REFRESH_S", value: "1",
			check: func(c config.Config) bool { return c.UnattachedVolumeRefreshSeconds == 1 },
		},
	}
	for _, tc := range loads {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{
				"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally",
				tc.variable:              tc.value,
			})

			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("Load() error = %v, want nil", err)
			}
			if !tc.check(cfg) {
				t.Errorf("Load() = %+v, want %s read as %q", cfg, tc.variable, tc.value)
			}
		})
	}

	refusals := []struct {
		variable, value, want string
	}{
		{"TALLY_REPORTING_UNATTACHED_VOLUME_DAYS", "-1", "TALLY_REPORTING_UNATTACHED_VOLUME_DAYS: -1 must not be negative"},
		{"TALLY_REPORTING_UNATTACHED_VOLUME_DAYS", "3651", "TALLY_REPORTING_UNATTACHED_VOLUME_DAYS: 3651 must be at most 3650"},
		{"TALLY_REPORTING_UNATTACHED_VOLUME_DAYS", "thirty", "parsing the environment:"},
		{"TALLY_REPORTING_UNATTACHED_VOLUME_REFRESH_S", "0", "TALLY_REPORTING_UNATTACHED_VOLUME_REFRESH_S: 0 must be positive"},
		{"TALLY_REPORTING_UNATTACHED_VOLUME_REFRESH_S", "-1", "TALLY_REPORTING_UNATTACHED_VOLUME_REFRESH_S: -1 must be positive"},
	}
	for _, tc := range refusals {
		t.Run(tc.variable+"="+tc.value, func(t *testing.T) {
			setEnv(t, map[string]string{
				"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally",
				tc.variable:              tc.value,
			})

			_, err := config.Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load() error = %v, want it to carry %q", err, tc.want)
			}
		})
	}
}

func TestLoadBoundsTheNetworkSettings(t *testing.T) {
	loads := []struct {
		name, variable, value string
		check                 func(config.Config) bool
	}{
		{
			name: "a threshold of 1 loads", variable: "TALLY_REPORTING_NETWORK_IDLE_DAYS", value: "1",
			check: func(c config.Config) bool { return c.NetworkIdleDays == 1 },
		},
		{
			name: "a threshold of 3650 loads", variable: "TALLY_REPORTING_NETWORK_IDLE_DAYS", value: "3650",
			check: func(c config.Config) bool { return c.NetworkIdleDays == 3650 },
		},
		{
			name: "an interval of 1 loads", variable: "TALLY_REPORTING_NETWORK_REFRESH_S", value: "1",
			check: func(c config.Config) bool { return c.NetworkRefreshSeconds == 1 },
		},
	}
	for _, tc := range loads {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{
				"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally",
				tc.variable:              tc.value,
			})

			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("Load() error = %v, want nil", err)
			}
			if !tc.check(cfg) {
				t.Errorf("Load() = %+v, want %s read as %q", cfg, tc.variable, tc.value)
			}
		})
	}

	refusals := []struct {
		variable, value, want string
	}{
		{"TALLY_REPORTING_NETWORK_IDLE_DAYS", "0", "TALLY_REPORTING_NETWORK_IDLE_DAYS: 0 must be positive"},
		{"TALLY_REPORTING_NETWORK_IDLE_DAYS", "3651", "TALLY_REPORTING_NETWORK_IDLE_DAYS: 3651 must be at most 3650"},
		{"TALLY_REPORTING_NETWORK_IDLE_DAYS", "thirty", "parsing the environment:"},
		{"TALLY_REPORTING_NETWORK_REFRESH_S", "0", "TALLY_REPORTING_NETWORK_REFRESH_S: 0 must be positive"},
		{"TALLY_REPORTING_NETWORK_REFRESH_S", "-1", "TALLY_REPORTING_NETWORK_REFRESH_S: -1 must be positive"},
	}
	for _, tc := range refusals {
		t.Run(tc.variable+"="+tc.value, func(t *testing.T) {
			setEnv(t, map[string]string{
				"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally",
				tc.variable:              tc.value,
			})

			_, err := config.Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load() error = %v, want it to carry %q", err, tc.want)
			}
		})
	}
}

func TestLoadBoundsTheInstanceUsageSettings(t *testing.T) {
	const prefix = "TALLY_REPORTING_INSTANCE_"
	percent := []string{"0", "100"}
	outside := map[string]string{
		"-0.5": "must not be negative", "100.5": "must be at most 100", "NaN": "must be a finite number",
	}
	loadPercent := []string{"0", "97.5", "100"}
	loadOutside := map[string]string{
		"-1": "must not be negative", "101": "must be at most 100", "NaN": "must be a finite number",
	}
	rates := []string{"0", "2097152", "1e12"}
	outsideRate := map[string]string{
		"-1": "must not be negative", "NaN": "must be a finite number", "Inf": "must be a finite number",
	}

	for _, tc := range []struct {
		variable string
		read     func(config.Config) float64
		loads    []string
		refused  map[string]string
	}{
		{
			prefix + "USAGE_DAYS", func(c config.Config) float64 { return float64(c.InstanceUsageDays) },
			[]string{"1", "90"},
			map[string]string{"0": "must be positive", "91": "must be at most 90"},
		},
		{
			prefix + "USAGE_RETENTION_DAYS", func(c config.Config) float64 { return float64(c.InstanceUsageRetentionDays) },
			[]string{"90", "3650"},
			map[string]string{"89": "must be at least 90", "3651": "must be at most 3650"},
		},
		{
			prefix + "USAGE_REFRESH_S", func(c config.Config) float64 { return float64(c.InstanceUsageRefreshSeconds) },
			[]string{"1"},
			map[string]string{"0": "must be positive", "-1": "must be positive"},
		},
		{
			prefix + "IDLE_CPU_PERCENT", func(c config.Config) float64 { return c.InstanceIdleCPUPercent },
			percent, outside,
		},
		{
			prefix + "IDLE_NETWORK_BPS", func(c config.Config) float64 { return c.InstanceIdleNetworkBPS },
			rates, outsideRate,
		},
		{
			prefix + "IDLE_DISK_BPS", func(c config.Config) float64 { return c.InstanceIdleDiskBPS },
			rates, outsideRate,
		},
		{
			prefix + "OVERSIZED_CPU_PERCENT", func(c config.Config) float64 { return c.InstanceOversizedCPUPercent },
			percent, outside,
		},
		{
			prefix + "OVERSIZED_MEMORY_PERCENT", func(c config.Config) float64 { return c.InstanceOversizedMemoryPercent },
			percent, outside,
		},
		{
			prefix + "LOAD_CPU_PERCENT", func(c config.Config) float64 { return c.InstanceLoadCPUPercent },
			loadPercent, loadOutside,
		},
		{
			prefix + "LOAD_MEMORY_PERCENT", func(c config.Config) float64 { return c.InstanceLoadMemoryPercent },
			loadPercent, loadOutside,
		},
		{
			prefix + "LOAD_MIN_S", func(c config.Config) float64 { return float64(c.InstanceLoadMinSeconds) },
			[]string{"0", "7776000"},
			map[string]string{"-1": "must not be negative", "7776001": "must be at most 7776000"},
		},
	} {
		for _, value := range tc.loads {
			t.Run(tc.variable+"="+value, func(t *testing.T) {
				setEnv(t, map[string]string{
					"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally",
					tc.variable:              value,
				})
				cfg, err := config.Load()
				if err != nil {
					t.Fatalf("Load() error = %v, want nil", err)
				}
				want, err := strconv.ParseFloat(value, 64)
				if err != nil {
					t.Fatalf("ParseFloat(%q) error = %v, want nil", value, err)
				}
				if got := tc.read(cfg); got != want {
					t.Errorf("%s = %g, want %g", tc.variable, got, want)
				}
			})
		}
		for value, want := range tc.refused {
			t.Run(tc.variable+"="+value, func(t *testing.T) {
				setEnv(t, map[string]string{
					"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally",
					tc.variable:              value,
				})
				_, err := config.Load()
				if err == nil || !strings.HasPrefix(err.Error(), tc.variable+": ") || !strings.Contains(err.Error(), want) {
					t.Errorf("Load() error = %v, want it to name %s and to say %q", err, tc.variable, want)
				}
			})
		}
	}

	t.Run("the url and the queries path are read as they are", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL":        "postgres://tally@localhost/tally",
			"TALLY_REPORTING_VM_URL":        "http://victoriametrics:8428",
			"TALLY_REPORTING_USAGE_QUERIES": "/etc/tally/usage-queries.yaml",
		})
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if cfg.VMURL != "http://victoriametrics:8428" || cfg.UsageQueriesPath != "/etc/tally/usage-queries.yaml" {
			t.Errorf("VMURL = %q, UsageQueriesPath = %q", cfg.VMURL, cfg.UsageQueriesPath)
		}
	})
}

func TestLoadRejectsUnparsablePort(t *testing.T) {
	setEnv(t, map[string]string{
		"TALLY_REPORTING_HTTP_PORT": "http",
		"TALLY_REPORTING_DB_URL":    "postgres://tally@localhost/tally",
	})

	_, err := config.Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if prefix := "parsing the environment:"; !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("Load() error = %q, want it to start with %q", err, prefix)
	}
}

func TestLoadRejectsUnparsableRequireSizeSchema(t *testing.T) {
	setEnv(t, map[string]string{
		"TALLY_INGEST_REQUIRE_SIZE_SCHEMA": "banana",
		"TALLY_REPORTING_DB_URL":           "postgres://tally@localhost/tally",
	})

	_, err := config.Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if prefix := "parsing the environment:"; !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("Load() error = %q, want it to start with %q", err, prefix)
	}
}

func TestLoadRejectsUnparsableMetricsEnabled(t *testing.T) {
	setEnv(t, map[string]string{
		"TALLY_METRICS_ENABLED":  "maybe",
		"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally",
	})

	_, err := config.Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if prefix := "parsing the environment:"; !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("Load() error = %q, want it to start with %q", err, prefix)
	}
}

func TestLoadRejectsUnparsableSyncAllowAt(t *testing.T) {
	setEnv(t, map[string]string{
		"TALLY_REPORTING_SYNC_ALLOW_AT": "sometimes",
		"TALLY_REPORTING_DB_URL":        "postgres://tally@localhost/tally",
	})

	_, err := config.Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if prefix := "parsing the environment:"; !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("Load() error = %q, want it to start with %q", err, prefix)
	}
}

func TestLoadRejectsUnparsableSyncBudget(t *testing.T) {
	setEnv(t, map[string]string{
		"TALLY_REPORTING_SYNC_BUDGET_S": "45s",
		"TALLY_REPORTING_DB_URL":        "postgres://tally@localhost/tally",
	})

	_, err := config.Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if prefix := "parsing the environment:"; !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("Load() error = %q, want it to start with %q", err, prefix)
	}
}

func TestLoadRejectsUnparsableSyncSettle(t *testing.T) {
	setEnv(t, map[string]string{
		"TALLY_REPORTING_SYNC_SETTLE_S": "abc",
		"TALLY_REPORTING_DB_URL":        "postgres://tally@localhost/tally",
	})

	_, err := config.Load()
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if prefix := "parsing the environment:"; !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("Load() error = %q, want it to start with %q", err, prefix)
	}
}

func TestLoadRejectsInvalidEnumValues(t *testing.T) {
	tests := []struct {
		name     string
		vars     map[string]string
		wantText string
	}{
		{
			name:     "unknown log level",
			vars:     map[string]string{"TALLY_LOG_LEVEL": "TRACE"},
			wantText: "TRACE",
		},
		{
			name:     "log level in lower case",
			vars:     map[string]string{"TALLY_LOG_LEVEL": "info"},
			wantText: "info",
		},
		{
			name:     "unknown auth mode",
			vars:     map[string]string{"TALLY_REPORTING_AUTH_MODE": "off"},
			wantText: "off",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]string{"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally"}
			for name, value := range tc.vars {
				vars[name] = value
			}
			setEnv(t, vars)

			_, err := config.Load()
			if err == nil {
				t.Fatal("Load() error = nil, want an error")
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("Load() error = %q, want it to name %q", err, tc.wantText)
			}
		})
	}
}

func TestLoadRejectsNonPositiveBounds(t *testing.T) {
	tests := []struct {
		name     string
		vars     map[string]string
		wantText string
	}{
		{
			name:     "a zero unhealthy threshold would fail liveness on the first outage",
			vars:     map[string]string{"TALLY_REPORTING_UNHEALTHY_THRESHOLD_S": "0"},
			wantText: "TALLY_REPORTING_UNHEALTHY_THRESHOLD_S",
		},
		{
			name:     "a negative unhealthy threshold behaves the same way",
			vars:     map[string]string{"TALLY_REPORTING_UNHEALTHY_THRESHOLD_S": "-1"},
			wantText: "TALLY_REPORTING_UNHEALTHY_THRESHOLD_S",
		},
		{
			name:     "a zero pool bound leaves no connection to query with",
			vars:     map[string]string{"TALLY_REPORTING_DB_MAX_CONNS": "0"},
			wantText: "TALLY_REPORTING_DB_MAX_CONNS",
		},
		{
			name:     "a zero engine pool bound leaves no connection to read rated cost with",
			vars:     map[string]string{"TALLY_REPORTING_ENGINE_DB_MAX_CONNS": "0"},
			wantText: "TALLY_REPORTING_ENGINE_DB_MAX_CONNS: 0 must be positive",
		},
		{
			name:     "a negative engine pool bound behaves the same way",
			vars:     map[string]string{"TALLY_REPORTING_ENGINE_DB_MAX_CONNS": "-1"},
			wantText: "TALLY_REPORTING_ENGINE_DB_MAX_CONNS: -1 must be positive",
		},
		{
			name:     "a zero metrics refresh interval leaves the refresher no interval to wait",
			vars:     map[string]string{"TALLY_REPORTING_METRICS_REFRESH_S": "0"},
			wantText: "TALLY_REPORTING_METRICS_REFRESH_S",
		},
		{
			name:     "a negative metrics refresh interval behaves the same way",
			vars:     map[string]string{"TALLY_REPORTING_METRICS_REFRESH_S": "-5"},
			wantText: "TALLY_REPORTING_METRICS_REFRESH_S",
		},
		{
			name:     "a zero sync budget ends every run before it lists anything",
			vars:     map[string]string{"TALLY_REPORTING_SYNC_BUDGET_S": "0"},
			wantText: "TALLY_REPORTING_SYNC_BUDGET_S: 0 must be positive",
		},
		{
			name:     "a negative sync budget behaves the same way",
			vars:     map[string]string{"TALLY_REPORTING_SYNC_BUDGET_S": "-1"},
			wantText: "TALLY_REPORTING_SYNC_BUDGET_S: -1 must be positive",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]string{"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally"}
			for name, value := range tc.vars {
				vars[name] = value
			}
			setEnv(t, vars)

			_, err := config.Load()
			if err == nil {
				t.Fatal("Load() error = nil, want an error")
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("Load() error = %q, want it to name %q", err, tc.wantText)
			}
		})
	}
}

func TestLoadBoundsTheSyncBudget(t *testing.T) {
	t.Run("the largest budget loads", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL":        "postgres://tally@localhost/tally",
			"TALLY_REPORTING_SYNC_BUDGET_S": "86400",
		})

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if cfg.SyncBudgetSeconds != 86400 {
			t.Errorf("SyncBudgetSeconds = %d, want 86400", cfg.SyncBudgetSeconds)
		}
	})

	t.Run("a budget of more than a day is refused", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL":        "postgres://tally@localhost/tally",
			"TALLY_REPORTING_SYNC_BUDGET_S": "86401",
		})

		_, err := config.Load()
		if err == nil {
			t.Fatal("Load() error = nil, want an error")
		}
		if want := "TALLY_REPORTING_SYNC_BUDGET_S: 86401 must be at most 86400"; !strings.Contains(err.Error(), want) {
			t.Errorf("Load() error = %q, want it to carry %q", err, want)
		}
	})

	t.Run("an empty value is the default", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL":        "postgres://tally@localhost/tally",
			"TALLY_REPORTING_SYNC_BUDGET_S": "",
		})

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if cfg.SyncBudgetSeconds != 45 {
			t.Errorf("SyncBudgetSeconds = %d, want the default 45", cfg.SyncBudgetSeconds)
		}
	})
}

func TestLoadBoundsTheSyncSettle(t *testing.T) {
	loads := []struct {
		name  string
		value string
		want  int
	}{
		{name: "zero turns the window off", value: "0", want: 0},
		{name: "the largest window loads", value: "3600", want: 3600},
		{name: "an empty value is the default", value: "", want: 60},
	}
	for _, tc := range loads {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{
				"TALLY_REPORTING_DB_URL":        "postgres://tally@localhost/tally",
				"TALLY_REPORTING_SYNC_SETTLE_S": tc.value,
			})

			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("Load() error = %v, want nil", err)
			}
			if cfg.SyncSettleSeconds != tc.want {
				t.Errorf("SyncSettleSeconds = %d, want %d", cfg.SyncSettleSeconds, tc.want)
			}
		})
	}

	refusals := []struct {
		name     string
		value    string
		wantText string
	}{
		{
			name:     "a negative window is refused",
			value:    "-1",
			wantText: "TALLY_REPORTING_SYNC_SETTLE_S: -1 must not be negative",
		},
		{
			name:     "a window of more than an hour is refused",
			value:    "3601",
			wantText: "TALLY_REPORTING_SYNC_SETTLE_S: 3601 must be at most 3600",
		},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{
				"TALLY_REPORTING_DB_URL":        "postgres://tally@localhost/tally",
				"TALLY_REPORTING_SYNC_SETTLE_S": tc.value,
			})

			_, err := config.Load()
			if err == nil {
				t.Fatal("Load() error = nil, want an error")
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("Load() error = %q, want it to carry %q", err, tc.wantText)
			}
		})
	}
}

func TestLoadReadsAttributingRelationTypes(t *testing.T) {
	t.Run("an explicitly empty value disables the cycle guard", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL":                     "postgres://tally@localhost/tally",
			"TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES": "",
		})

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if len(cfg.AttributingRelationTypes) != 0 {
			t.Errorf("AttributingRelationTypes = %q, want the empty list", cfg.AttributingRelationTypes)
		}
	})

	t.Run("a stray comma is rejected", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL":                     "postgres://tally@localhost/tally",
			"TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES": "infrastructure_tenant,,same_owner",
		})

		_, err := config.Load()
		if err == nil {
			t.Fatal("Load() error = nil, want an error")
		}
		if !strings.Contains(err.Error(), "TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES") {
			t.Errorf("Load() error = %q, want it to name TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES", err)
		}
	})

	t.Run("a virtual relation type is rejected", func(t *testing.T) {
		values := []string{"member_of", "managed_by", "infrastructure_tenant,managed_by"}

		for _, value := range values {
			t.Run(value, func(t *testing.T) {
				setEnv(t, map[string]string{
					"TALLY_REPORTING_DB_URL":                     "postgres://tally@localhost/tally",
					"TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES": value,
				})

				_, err := config.Load()
				if err == nil {
					t.Fatal("Load() error = nil, want an error")
				}
				if !strings.Contains(err.Error(), "TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES") {
					t.Errorf("Load() error = %q, want it to name TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES", err)
				}
				if want := "reaches a virtual project and attributes no cost"; !strings.Contains(err.Error(), want) {
					t.Errorf("Load() error = %q, want it to contain %q", err, want)
				}
			})
		}
	})

	t.Run("the default is kept when the variable is unset", func(t *testing.T) {
		setEnv(t, map[string]string{"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally"})

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if want := []string{"infrastructure_tenant"}; !slices.Equal(cfg.AttributingRelationTypes, want) {
			t.Errorf("AttributingRelationTypes = %q, want %q", cfg.AttributingRelationTypes, want)
		}
	})
}

// TestEnvNamesCoversEveryField keeps the exported list and the struct tags from
// drifting apart. A variable missing from EnvNames is one the tests stop
// removing, which makes them depend on the shell they run in.
func TestEnvNamesCoversEveryField(t *testing.T) {
	fields := reflect.TypeFor[config.Config]()
	tagged := make(map[string]bool, fields.NumField())

	for i := range fields.NumField() {
		name, ok := fields.Field(i).Tag.Lookup("env")
		if !ok {
			t.Errorf("field %s carries no env tag", fields.Field(i).Name)
			continue
		}
		tagged[name] = true
		if !slices.Contains(config.EnvNames, name) {
			t.Errorf("EnvNames is missing %s, which field %s reads", name, fields.Field(i).Name)
		}
	}

	for _, name := range config.EnvNames {
		// The *_FILE companions have no field of their own.
		if !tagged[name] && !tagged[strings.TrimSuffix(name, "_FILE")] {
			t.Errorf("EnvNames holds %s, which no field reads", name)
		}
	}
}

func TestLoadResolvesFileSecrets(t *testing.T) {
	t.Run("database url comes from the file with the trailing newline trimmed", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL_FILE":    writeSecret(t, "postgres://tally@localhost/tally\n"),
			"TALLY_REPORTING_INTERNAL_TOKEN": "s3cret",
		})

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if want := "postgres://tally@localhost/tally"; cfg.DBURL != want {
			t.Errorf("DBURL = %q, want %q", cfg.DBURL, want)
		}
	})

	t.Run("internal token comes from the file without a trailing newline", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL":              "postgres://tally@localhost/tally",
			"TALLY_REPORTING_INTERNAL_TOKEN_FILE": writeSecret(t, "s3cret"),
		})

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if cfg.InternalToken != "s3cret" {
			t.Errorf("InternalToken = %q, want %q", cfg.InternalToken, "s3cret")
		}
	})

	t.Run("engine database url comes from the file with the trailing newline trimmed", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL":             "postgres://tally@localhost/tally",
			"TALLY_REPORTING_ENGINE_DB_URL_FILE": writeSecret(t, "postgres://tally_reporting@db/tally_engine\n"),
		})

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if want := "postgres://tally_reporting@db/tally_engine"; cfg.EngineDBURL != want {
			t.Errorf("EngineDBURL = %q, want %q", cfg.EngineDBURL, want)
		}
	})

	t.Run("the engine database url and its file companion are mutually exclusive", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL":             "postgres://tally@localhost/tally",
			"TALLY_REPORTING_ENGINE_DB_URL":      "postgres://tally_reporting@db/tally_engine",
			"TALLY_REPORTING_ENGINE_DB_URL_FILE": writeSecret(t, "postgres://tally_reporting@db/tally_engine\n"),
		})

		_, err := config.Load()
		want := "set TALLY_REPORTING_ENGINE_DB_URL or TALLY_REPORTING_ENGINE_DB_URL_FILE, not both"
		if err == nil || err.Error() != want {
			t.Errorf("Load() error = %v, want %q", err, want)
		}
	})

	t.Run("the variable and its file companion are mutually exclusive", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL":      "postgres://tally@localhost/tally",
			"TALLY_REPORTING_DB_URL_FILE": writeSecret(t, "postgres://tally@db/tally\n"),
		})

		_, err := config.Load()
		if err == nil {
			t.Fatal("Load() error = nil, want an error")
		}
		want := "set TALLY_REPORTING_DB_URL or TALLY_REPORTING_DB_URL_FILE, not both"
		if err.Error() != want {
			t.Errorf("Load() error = %q, want %q", err, want)
		}
	})

	t.Run("a missing file is reported with its cause", func(t *testing.T) {
		setEnv(t, map[string]string{
			"TALLY_REPORTING_DB_URL_FILE": filepath.Join(t.TempDir(), "absent"),
		})

		_, err := config.Load()
		if err == nil {
			t.Fatal("Load() error = nil, want an error")
		}
		if prefix := "reading TALLY_REPORTING_DB_URL_FILE:"; !strings.HasPrefix(err.Error(), prefix) {
			t.Errorf("Load() error = %q, want it to start with %q", err, prefix)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Load() error = %v, want it to wrap os.ErrNotExist", err)
		}
	})

	t.Run("an empty file is rejected", func(t *testing.T) {
		tests := []struct {
			name    string
			content string
		}{
			{name: "no bytes", content: ""},
			{name: "only a newline", content: "\n"},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				setEnv(t, map[string]string{
					"TALLY_REPORTING_DB_URL_FILE": writeSecret(t, tc.content),
				})

				_, err := config.Load()
				if err == nil {
					t.Fatal("Load() error = nil, want an error")
				}
				if !strings.Contains(err.Error(), "TALLY_REPORTING_DB_URL_FILE") {
					t.Errorf("Load() error = %q, want it to name TALLY_REPORTING_DB_URL_FILE", err)
				}
			})
		}
	})
}

func TestValidateServer(t *testing.T) {
	tests := []struct {
		name     string
		vars     map[string]string
		wantText string
	}{
		{
			name: "a complete configuration passes",
			vars: map[string]string{
				"TALLY_REPORTING_DB_URL":         "postgres://tally@localhost/tally",
				"TALLY_REPORTING_INTERNAL_TOKEN": "s3cret",
			},
		},
		{
			name:     "the database url is required",
			vars:     map[string]string{"TALLY_REPORTING_INTERNAL_TOKEN": "s3cret"},
			wantText: "TALLY_REPORTING_DB_URL",
		},
		{
			name:     "enforced auth requires the internal token",
			vars:     map[string]string{"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally"},
			wantText: "TALLY_REPORTING_INTERNAL_TOKEN",
		},
		{
			name: "disabled auth needs no internal token",
			vars: map[string]string{
				"TALLY_REPORTING_DB_URL":    "postgres://tally@localhost/tally",
				"TALLY_REPORTING_AUTH_MODE": "disabled",
			},
		},
		{
			name: "a configured jwks url refuses startup",
			vars: map[string]string{
				"TALLY_REPORTING_DB_URL":         "postgres://tally@localhost/tally",
				"TALLY_REPORTING_INTERNAL_TOKEN": "s3cret",
				"TALLY_REPORTING_OIDC_JWKS_URL":  "https://example.com/jwks",
			},
			wantText: "not implemented",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.vars)

			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("Load() error = %v, want nil", err)
			}

			err = cfg.ValidateServer()
			switch {
			case tc.wantText == "" && err != nil:
				t.Errorf("ValidateServer() error = %v, want nil", err)
			case tc.wantText != "" && err == nil:
				t.Errorf("ValidateServer() error = nil, want it to mention %q", tc.wantText)
			case tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText):
				t.Errorf("ValidateServer() error = %q, want it to mention %q", err, tc.wantText)
			}
		})
	}
}

func TestValidateAdmin(t *testing.T) {
	t.Run("the database url alone is enough", func(t *testing.T) {
		setEnv(t, map[string]string{"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally"})

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}
		if err := cfg.ValidateAdmin(); err != nil {
			t.Errorf("ValidateAdmin() error = %v, want nil", err)
		}
	})

	t.Run("the database url is required", func(t *testing.T) {
		setEnv(t, map[string]string{"TALLY_REPORTING_INTERNAL_TOKEN": "s3cret"})

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v, want nil", err)
		}

		err = cfg.ValidateAdmin()
		if err == nil {
			t.Fatal("ValidateAdmin() error = nil, want an error")
		}
		if !strings.Contains(err.Error(), "TALLY_REPORTING_DB_URL") {
			t.Errorf("ValidateAdmin() error = %q, want it to name TALLY_REPORTING_DB_URL", err)
		}
	})
}

func TestSlogLevel(t *testing.T) {
	tests := []struct {
		level string
		want  slog.Level
	}{
		{level: "DEBUG", want: slog.LevelDebug},
		{level: "INFO", want: slog.LevelInfo},
		{level: "WARN", want: slog.LevelWarn},
		{level: "ERROR", want: slog.LevelError},
	}

	for _, tc := range tests {
		t.Run(tc.level, func(t *testing.T) {
			setEnv(t, map[string]string{
				"TALLY_LOG_LEVEL":        tc.level,
				"TALLY_REPORTING_DB_URL": "postgres://tally@localhost/tally",
			})

			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("Load() error = %v, want nil", err)
			}
			if got := cfg.SlogLevel(); got != tc.want {
				t.Errorf("SlogLevel() = %v, want %v", got, tc.want)
			}
		})
	}
}
