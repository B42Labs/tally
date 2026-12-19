// Command tally-reporting serves the Reporting API.
//
// It reads its configuration from the environment, refuses a configuration it
// cannot honor, and then serves the routes of the OpenAPI contract on the
// configured port. Its database pool connects lazily, so the process comes up
// while TimescaleDB is unavailable and reports that state through the probes
// rather than through a failed start. A second pool, on the engine database,
// serves rated cost and the pricing model when TALLY_REPORTING_ENGINE_DB_URL
// names one; it connects lazily as well, and the probes do not read it.
//
// A background pass fills the state_since of the projection rows that carry
// none, at start and then once an hour, whatever TALLY_METRICS_ENABLED says.
// With TALLY_REPORTING_VM_URL set, another one measures what each OpenStack
// instance used on the finished days, on the same schedule and under the same
// rule. With metrics enabled, a third one sums the OpenStack volumes that stay
// unattached into their gauges every TALLY_REPORTING_UNATTACHED_VOLUME_REFRESH_S
// seconds, with TALLY_REPORTING_VM_URL set a fourth one the instances that
// reserve more than they use every TALLY_REPORTING_INSTANCE_USAGE_REFRESH_S
// seconds, a fifth one the floating IPs and routers of the clouds that observe
// their network every TALLY_REPORTING_NETWORK_REFRESH_S seconds, and with
// TALLY_REPORTING_VM_URL set a sixth one the instances that run at the limit of
// their size on the interval of the fourth.
//
// SIGINT and SIGTERM begin a graceful shutdown: the server stops accepting
// connections, in-flight requests get a bounded budget to finish, and the
// process exits zero.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/b42labs/tally/internal/engine/counters"
	"github.com/b42labs/tally/internal/reporting/auth"
	"github.com/b42labs/tally/internal/reporting/config"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/httpapi"
	"github.com/b42labs/tally/internal/reporting/ingest"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/instanceusage/measure"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/projection"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/reconciliation/adapters"
	"github.com/b42labs/tally/internal/reporting/registry"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/unattached"
)

const (
	// readHeaderTimeout bounds how long a client may take to send its request
	// headers, which is what keeps a stalled connection from holding a slot.
	readHeaderTimeout = 5 * time.Second
	// readTimeout bounds the whole request, headers and body together.
	readTimeout = 30 * time.Second
	// writeTimeout bounds the response. Without it a client that stops reading
	// holds its handler goroutine for as long as it likes. The sync route moves
	// this deadline for its own response, to the configured sync budget plus a
	// margin.
	writeTimeout = 60 * time.Second
	// idleTimeout bounds a kept-alive connection between requests. Go derives it
	// from readTimeout when it is zero, and a zero readTimeout clears the read
	// deadline entirely: idle connections would then pile up until the process
	// runs out of file descriptors.
	idleTimeout = 120 * time.Second
	// shutdownTimeout is what in-flight requests get once a signal arrives. It
	// stays under the grace period Kubernetes gives a terminating pod, so the
	// process ends on its own terms rather than on SIGKILL.
	shutdownTimeout = 10 * time.Second
	// stateSinceInterval is how often the state_since pass runs after the one
	// at start. It catches the rows a pod of the previous release wrote during a
	// rolling upgrade and the rows the guard of migration 0014 emptied.
	stateSinceInterval = time.Hour
	// instanceUsageInterval is how often the instance usage pass runs after the
	// one at start. A day is measured once, so most passes find nothing to do,
	// and the hour bounds how long after a day has settled its report is
	// current.
	instanceUsageInterval = time.Hour
	// instanceUsageBudget is how long one instance usage pass goes on to further
	// days and clouds. The first pass of a deployment measures every day of the
	// window; what it does not get to is left to the next one.
	instanceUsageBudget = 30 * time.Minute
	// schemaPollInterval is how often the instance usage asks whether the
	// reporting database carries the schema it needs, after the first answer at
	// start said no. A deploy may start this process before its migration has
	// run, and the hour to the next pass is long to wait for that.
	schemaPollInterval = 5 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx); err != nil {
		// The configured logger may not exist yet, because loading the
		// configuration is the first thing that can fail.
		slog.Error("tally-reporting stopped", "error", err)
		os.Exit(1)
	}
}

// run assembles the service and serves it until ctx is cancelled or the server
// stops on its own. It returns nil for a shutdown that completed, so a signal
// leaves a zero exit status, and an error for everything else.
func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading the configuration: %w", err)
	}
	if err := cfg.ValidateServer(); err != nil {
		return fmt.Errorf("checking the configuration: %w", err)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.SlogLevel(),
	})).With("service", "tally-reporting")

	if auth.Mode(cfg.AuthMode) == auth.ModeDisabled {
		logger.Warn("authentication is disabled, every request is served without a credential")
	}

	db, err := store.New(ctx, cfg.DBURL, cfg.DBMaxConns)
	if err != nil {
		return fmt.Errorf("opening the database pool: %w", err)
	}
	defer db.Close()

	// Rated cost and the pricing model are served only by a deployment that
	// names the engine database. An engine outage fails those operations
	// alone: readiness reads the reporting database, so ingest stays in
	// rotation.
	var ratedCost *costs.Store
	if cfg.EngineDBURL == "" {
		logger.Info("rated cost and the pricing model are not served: TALLY_REPORTING_ENGINE_DB_URL is unset")
	} else {
		if ratedCost, err = costs.New(ctx, cfg.EngineDBURL, cfg.EngineDBMaxConns); err != nil {
			return fmt.Errorf("opening the engine database pool: %w", err)
		}
		defer ratedCost.Close()
	}

	queries := sqlcgen.New(db.Pool())

	// The instance usage is measured and reported only by a deployment that
	// names its metrics store. The URL and the queries file are read here, so a
	// bad value refuses the process instead of failing every pass. The report is
	// one for the three operations and the gauges, and it never reads the
	// metrics store. Without the engine database it prices nothing.
	var measurer *measure.Measurer
	var usageReport *instanceusage.Report
	// The pass counts the time above the thresholds a day is measured under,
	// and the report counts a day only under the thresholds it was measured
	// with, so the two read the same values.
	loadThresholds := instanceusage.LoadThresholds{
		CPUPercent:    cfg.InstanceLoadCPUPercent,
		MemoryPercent: cfg.InstanceLoadMemoryPercent,
	}
	if cfg.VMURL == "" {
		logger.Info("instance usage is not measured: TALLY_REPORTING_VM_URL is unset")
	} else {
		vm, err := counters.NewVMClient(cfg.VMURL, nil)
		if err != nil {
			return fmt.Errorf("TALLY_REPORTING_VM_URL: %w", err)
		}
		usageQueries, err := instanceusage.LoadQueries(cfg.UsageQueriesPath)
		if err != nil {
			return fmt.Errorf("TALLY_REPORTING_USAGE_QUERIES: %w", err)
		}
		// Only a file of the operator's can lack the key, one written for a
		// release that had none.
		if usageQueries.Egress == "" {
			logger.Warn("the bytes instances send are not measured: the usage queries file has no egress expression",
				"file", cfg.UsageQueriesPath)
		}
		measurer = measure.New(db, vm, usageQueries).WithLoad(loadThresholds)
		usageReport = instanceusage.New(queries, ratedCost)
	}
	usageThresholds := instanceusage.Thresholds{
		IdleCPUPercent:         cfg.InstanceIdleCPUPercent,
		IdleNetworkBPS:         cfg.InstanceIdleNetworkBPS,
		IdleDiskBPS:            cfg.InstanceIdleDiskBPS,
		OversizedCPUPercent:    cfg.InstanceOversizedCPUPercent,
		OversizedMemoryPercent: cfg.InstanceOversizedMemoryPercent,
	}

	// One Prometheus registry for the process. Every component that records gets
	// the same Metrics value, so what a batch counts and what a sync run counts
	// land in the instruments one scrape reads.
	promReg := prometheus.NewRegistry()
	m := metrics.New(promReg)

	// The pipeline owns the registry, which caches compiled size schemas for the
	// life of the process. Nothing else validates a size against a stored schema
	// today.
	pipeline := ingest.New(registry.New(), cfg.RequireSizeSchema, nil, m)

	// The clouds file is read here rather than per sync run, so a broken one
	// refuses the process instead of failing every request that reaches the sync
	// endpoint. The registry carries the OpenStack adapter, and LoadConfig checks
	// every configured cloud's adapter name and platform against it at startup:
	// a cloud that names an unregistered adapter, or one that observes a
	// different platform than the cloud declares, stops the process before it
	// listens.
	adapterRegistry := map[string]reconciliation.Adapter{
		"openstack": adapters.NewOpenStack(logger),
	}
	cloudsCfg, err := reconciliation.LoadConfig(cfg.CloudsConfigPath, adapterRegistry)
	if err != nil {
		return fmt.Errorf("loading the clouds config: %w", err)
	}
	// A cloud whose entry sets observe_network has its floating IPs and routers
	// stored by every sync. An instance behind one counts as active on a day by
	// the same threshold the instance usage report reads.
	syncer := reconciliation.New(db, pipeline, cloudsCfg, adapterRegistry, time.Now,
		time.Duration(cfg.SyncSettleSeconds)*time.Second, m).
		WithNetwork(network.NewRecorder(db, cfg.InstanceIdleNetworkBPS))

	// One report serves the two unattached-volume operations and the gauges.
	// Without the engine database it prices nothing.
	report := unattached.New(queries, ratedCost)
	// One report serves the three network usage operations. Without
	// TALLY_REPORTING_VM_URL it reads no measured traffic, even where day rows
	// of an earlier measurement remain.
	networkReport := network.New(queries, ratedCost, cfg.VMURL != "")

	router, err := httpapi.NewRouter(httpapi.Options{
		Logger:                   logger,
		DB:                       db,
		UnhealthyThreshold:       time.Duration(cfg.UnhealthyThresholdSeconds) * time.Second,
		Queries:                  queries,
		Store:                    db,
		AuthMode:                 auth.Mode(cfg.AuthMode),
		InternalToken:            cfg.InternalToken,
		Authenticator:            auth.NewStaticTokenAuthenticator(queries),
		Pipeline:                 pipeline,
		AttributingRelationTypes: cfg.AttributingRelationTypes,
		Syncer:                   syncer,
		SyncAllowAt:              cfg.SyncAllowAt,
		SyncBudget:               time.Duration(cfg.SyncBudgetSeconds) * time.Second,
		Metrics:                  m,
		MetricsEnabled:           cfg.MetricsEnabled,
		Costs:                    ratedCost,
		Unattached:               report,
		UnattachedMinDays:        cfg.UnattachedVolumeDays,
		InstanceUsage:            usageReport,
		InstanceUsageDays:        cfg.InstanceUsageDays,
		InstanceUsageThresholds:  usageThresholds,
		InstanceLoadThresholds:   loadThresholds,
		InstanceLoadMinSeconds:   cfg.InstanceLoadMinSeconds,
		Network:                  networkReport,
		NetworkIdleDays:          cfg.NetworkIdleDays,
	})
	if err != nil {
		return fmt.Errorf("building the router: %w", err)
	}

	// The rows written before migration 0014 get their state_since from a replay
	// of their history. The pass writes the projection, not a gauge, so it runs
	// with the instrumentation off as well. Every replica runs it: a replay
	// takes the key's advisory lock and skips a row another replica filled
	// meanwhile, so two replicas wait for each other rather than replay a key
	// twice.
	go fillStateSince(ctx, db, m, logger, stateSinceInterval)

	// The day rows are what the instance usage report answers from, not a gauge,
	// so this pass runs with the instrumentation off as well. Every replica runs
	// it: a day is written once, whichever of them gets to it first.
	if measurer != nil {
		go func() {
			if awaitSchema(ctx, db, logger, "instance usage", schemaPollInterval) {
				measureInstanceUsage(ctx, measurer, cfg.InstanceUsageDays, cfg.InstanceUsageRetentionDays, logger,
					instanceUsageInterval)
			}
		}()
	}

	// The gauge reports what the projection holds rather than what passed
	// through it, so a reader of its own keeps it current. It runs only while
	// the scrape route is served: with the instrumentation off the route answers
	// 404, and every refresh would be a query nothing reads. The counters record
	// either way, because the components hold this Metrics value whatever the
	// flag says. The context is the process's, so the goroutine ends with it.
	if cfg.MetricsEnabled {
		go metrics.NewRefresher(db, m, logger).
			Run(ctx, time.Duration(cfg.MetricsRefreshSeconds)*time.Second)
	}
	// The cost gauges read the engine's cost snapshots, so they need the engine
	// database as well. Without it they carry no series, and the cost rules
	// find nothing to compare.
	if cfg.MetricsEnabled && ratedCost != nil {
		go metrics.NewCostRefresher(db, ratedCost, m, logger, metrics.CostOptions{
			AnomalyFactor: cfg.CostAnomalyFactor,
			MinDailyCost:  cfg.CostAnomalyMinDailyCost,
			MaxProjects:   cfg.CostAlertMaxProjects,
		}).Run(ctx, time.Duration(cfg.MetricsRefreshSeconds)*time.Second)
	}
	// The unattached-volume gauges run with or without the engine database:
	// without it they count the volumes and their size, and the cost gauge has
	// no series.
	if cfg.MetricsEnabled {
		go metrics.NewUnattachedRefresher(report, m, logger, metrics.UnattachedOptions{
			MinDays: cfg.UnattachedVolumeDays,
		}).Run(ctx, time.Duration(cfg.UnattachedVolumeRefreshSeconds)*time.Second)
	}
	// The instance usage gauges sum the day rows the pass above writes. Without
	// a metrics store there is no pass, and the gauges carry no series rather
	// than zeros nobody measured.
	if cfg.MetricsEnabled && usageReport != nil {
		refresher := metrics.NewInstanceUsageRefresher(usageReport, m, logger, metrics.InstanceUsageOptions{
			Days:       cfg.InstanceUsageDays,
			Thresholds: usageThresholds,
		})
		go func() {
			if awaitSchema(ctx, db, logger, "instance usage", schemaPollInterval) {
				refresher.Run(ctx, time.Duration(cfg.InstanceUsageRefreshSeconds)*time.Second)
			}
		}()
	}
	// The instance load gauges sum the same day rows, and read the columns of
	// migration 0018, so they wait for the schema as well.
	if cfg.MetricsEnabled && usageReport != nil {
		refresher := metrics.NewInstanceLoadRefresher(usageReport, m, logger, metrics.InstanceLoadOptions{
			Days:       cfg.InstanceUsageDays,
			MinSeconds: int64(cfg.InstanceLoadMinSeconds),
			Thresholds: loadThresholds,
		})
		go func() {
			if awaitSchema(ctx, db, logger, "instance load", schemaPollInterval) {
				refresher.Run(ctx, time.Duration(cfg.InstanceUsageRefreshSeconds)*time.Second)
			}
		}()
	}
	// The network usage gauges run with or without a metrics store: without
	// one they count the unbound resources and call every bound one
	// unmeasured. They read the tables of migration 0017, so they wait for the
	// schema the way the instance usage pass does.
	if cfg.MetricsEnabled {
		refresher := metrics.NewNetworkRefresher(networkReport, m, logger, metrics.NetworkOptions{
			MinDays: cfg.NetworkIdleDays,
		})
		go func() {
			if awaitSchema(ctx, db, logger, "network usage", schemaPollInterval) {
				refresher.Run(ctx, time.Duration(cfg.NetworkRefreshSeconds)*time.Second)
			}
		}()
	}

	server := &http.Server{
		Addr:              ":" + strconv.Itoa(cfg.HTTPPort),
		Handler:           router,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}

	// The channel is buffered so that the serving goroutine ends even when the
	// shutdown path stops reading from it.
	serveErr := make(chan error, 1)
	logger.Info("listening", "port", cfg.HTTPPort)
	go func() { serveErr <- server.ListenAndServe() }()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serving HTTP: %w", err)
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	// The shutdown runs on its own context: ctx is already cancelled, and the
	// budget belongs to the in-flight requests, not to the signal.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutting down: %w", err)
	}
	return nil
}

// fillStateSince runs a pass of projection.FillStateSince at once and then on
// every tick of interval, until ctx is done. A pass that fails is logged and
// tried again on the next tick, with the count of the rows left when the pass
// got to count them; a pass that replayed nothing logs nothing.
func fillStateSince(ctx context.Context, db *store.Store, m *metrics.Metrics, logger *slog.Logger, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		replayed, left, err := projection.FillStateSince(ctx, db, m)
		switch {
		case err != nil && left > 0:
			logger.Warn("could not fill state_since", "error", err, "replayed", replayed, "left", left)
		case err != nil:
			logger.Warn("could not fill state_since", "error", err, "replayed", replayed)
		case replayed > 0:
			logger.Info("filled state_since", "replayed", replayed, "left", left)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// awaitSchema blocks until the reporting database carries the schema this build
// needs, and asks again on every tick of interval. It logs once that subject
// waits, and reports false when ctx ends first.
func awaitSchema(ctx context.Context, db *store.Store, logger *slog.Logger, subject string,
	interval time.Duration,
) bool {
	err := db.Ready(ctx)
	if err == nil {
		return true
	}
	logger.Info(subject+" waits for the reporting schema", "error", err)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if db.Ready(ctx) == nil {
				return true
			}
		}
	}
}

// measureInstanceUsage measures the missing days of every cloud at once and then
// on every tick of interval, until ctx is done. Each pass starts nothing further
// after instanceUsageBudget. A pass that fails is logged and tried again on the
// next tick, after the days it recorded are logged. A cloud whose metrics store
// held too few CPU samples for days with active instances is logged once per
// pass with the number of those days.
func measureInstanceUsage(
	ctx context.Context, m *measure.Measurer, days, retentionDays int, logger *slog.Logger, interval time.Duration,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		measured, err := m.Pass(ctx, time.Now(), days, retentionDays, instanceUsageBudget)

		// The days of one cloud follow each other, so a cloud's count is
		// complete when the next one begins.
		skipped := 0
		for i, day := range measured {
			if day.Measured {
				logger.Info("measured instance usage", "cloud", day.Cloud, "day", day.Day.Format(time.DateOnly),
					"instances", day.Instances)
			} else {
				skipped++
			}
			if last := i == len(measured)-1 || measured[i+1].Cloud != day.Cloud; last && skipped > 0 {
				logger.Warn("too few CPU samples for days with active instances", "cloud", day.Cloud, "days", skipped)
				skipped = 0
			}
		}
		if err != nil {
			logger.Warn("could not measure instance usage", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
