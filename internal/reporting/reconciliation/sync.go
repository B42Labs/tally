package reconciliation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/b42labs/tally/internal/core/application"
	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/core/ids"
	"github.com/b42labs/tally/internal/reporting/audit"
	"github.com/b42labs/tally/internal/reporting/ingest"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/projection"
	"github.com/b42labs/tally/internal/reporting/projects"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// The statuses a finished run leaves behind. A row holding neither is a run
// that never finished, which is what the column's default 'running' says.
const (
	statusCompleted = "completed"
	statusFailed    = "failed"
)

// stateDeleted is the state the projection row of a deleted resource holds. The
// diff reads it to tell a resource that is gone from one the platform still has.
const stateDeleted = "deleted"

// The kinds a correction comes in. Each is the last segment of the event type
// and the last component of the synthetic event id, so the id of a correction
// and the effect it has cannot drift apart.
const (
	kindCreate = "create"
	kindUpdate = "update"
	kindDelete = "delete"
)

// The reasons a run defers a correction. Each is a key of Deferred in the
// stored stats and the reason label of the deferred counter.
const (
	reasonTransitional = "transitional"
	reasonRecent       = "recent"
)

// correctionBatchSize is how many corrections one transaction carries. The
// ingest pipeline takes a transaction-scoped advisory lock per resource, so a
// batch is also how many of the shared lock table's slots the run holds at
// once, and the first sync of a fleet emits one correction per resource it
// holds. projection.Rebuild bounds its replay at the same size for the same
// reason. The delete of a move travels with its create and is not counted, so a
// batch of nothing but moves holds twice as many.
const correctionBatchSize = 100

// maxRecordedErrors is how many reasons one run keeps in Stats.Errors. Nothing
// bounds how many an adapter can produce — one per unreadable observation and
// one per refused correction — and the slice is marshaled into a jsonb column,
// answered to the caller, and joined into one error string.
const maxRecordedErrors = 100

// maxErrorBytes is how much of one reason is kept. Nothing bounds how long one
// is either: an HTTP client hands the response body back verbatim, so a
// platform answering a listing with a multi-megabyte error page writes that page
// into the run's row and its log line. The head of it is what an operator works
// from, the way the dead letter next door keeps the head of a refused item.
const maxErrorBytes = 4 << 10

// completionBudget bounds the two writes a run ends with. They run detached
// from the caller's context, which strips its deadline along with its
// cancellation: without a bound of their own they would wait on a stalled pool
// forever, and the run would never reach the unlock behind them, leaving the
// cloud's advisory lock held for the life of the process.
const completionBudget = 10 * time.Second

// Stats is what one run did. It is stored as the sync_runs stats column and
// returned to the caller unchanged, so the row and the answer say the same
// thing.
type Stats struct {
	// Created, Updated, Refreshed, and Deleted count the corrections a batch the
	// database committed carried, one per synthetic event. A batch that was
	// rolled back is in none of them: the row would otherwise report corrections
	// that never happened.
	//
	// Updated counts the corrections of a difference a platform event could have
	// carried. Refreshed counts the updates whose whole difference lay in the
	// observation's Unannounced members, which no event carries, in its
	// Introduced members the projection row did not hold yet, which the events
	// of an older collector did not carry, or in the application, whose change
	// no notification announces. Such a correction is no sign of a lost event.
	Created   int `json:"created"`
	Updated   int `json:"updated"`
	Refreshed int `json:"refreshed"`
	Deleted   int `json:"deleted"`
	// Deferred counts the corrections the run found and left to a later run. The
	// diff sets it before the first batch is ingested, so a run that fails while
	// ingesting still records it, and a committed batch adds the moves it held
	// back.
	Deferred Deferred `json:"deferred"`
	// Projects counts the registry rows the run's project step wrote. It is set
	// once the step's transaction committed, and stays zero on a cloud whose
	// entry does not set register_projects.
	Projects ProjectStats `json:"projects"`
	// Errors is what went wrong: a type the adapter could not enumerate, an
	// observation it reported incompletely, a correction the pipeline refused,
	// or the error that ended the run. A run with an error here is 'failed'. It
	// carries the first maxRecordedErrors reasons only, because nothing bounds
	// how many an adapter can produce.
	Errors []string `json:"errors"`
	// ErrorCount is how many reasons the run recorded, the ones past the cap
	// included. It is what says that Errors is a sample rather than the whole
	// record.
	ErrorCount int `json:"error_count"`
}

// Deferred counts the corrections a run did not book, by the reason it waited.
// A resource deferred in five runs counts in each of the five: the counts are
// of corrections a run did not book, not of distinct resources.
//
// The two corrections that move a resource between types wait together and count
// once. Recent also counts a move the run could not finish, because it did not
// reach the end of the type the resource leaves, observed no size for the type
// it enters, or could not store the type rules of the cloud, and a move of a
// resource whose row gained a newer event while the run was booking.
type Deferred struct {
	Transitional int `json:"transitional"`
	Recent       int `json:"recent"`
}

// ProjectStats counts the registry rows one run registered and updated.
type ProjectStats struct {
	Registered int `json:"registered"`
	Updated    int `json:"updated"`
}

// Result is what a sync run reports back.
type Result struct {
	// RunID is the id of the sync_runs row. It is also what the run's synthetic
	// event ids are derived from, which is what makes them stable per run.
	RunID string
	// Stats is the tally of the run, the same one the row carries.
	Stats Stats
}

// Syncer reconciles the clouds it was configured with. Its zero value is not
// usable; New builds one. It is safe for concurrent use, and two runs of one
// cloud are kept apart by an advisory lock rather than by a mutex, so that the
// guarantee holds across replicas as well.
type Syncer struct {
	db       *store.Store
	pipeline *ingest.Pipeline
	clouds   map[string]CloudConfig
	adapters map[string]Adapter
	now      func() time.Time
	settle   time.Duration
	metrics  *metrics.Metrics
	// network stores the network a cloud lists. A Syncer without one lists
	// none.
	network *network.Recorder
}

// New builds a Syncer over the clouds cfg names and the adapters that observe
// them, indexing the clouds by name so that a sync resolves its configuration
// without walking the list.
//
// now is where every poll-time timestamp comes from. It is injected rather than
// read from the clock, so that a test can state which instant a correction the
// platform gave no timestamp for is dated at.
//
// settle is the window before a run inside which a change is left to the
// collector: a run books no correction for a resource the platform changed, or
// the projection recorded an event for, within it. 0 turns the window off; a
// resource the platform reports as in transition is deferred either way.
//
// m counts the runs and what they reconciled. A nil m records nothing.
func New(db *store.Store, pipeline *ingest.Pipeline, cfg Config, adapters map[string]Adapter,
	now func() time.Time, settle time.Duration, m *metrics.Metrics,
) *Syncer {
	clouds := make(map[string]CloudConfig, len(cfg.Clouds))
	for _, cloud := range cfg.Clouds {
		clouds[cloud.Cloud] = cloud
	}
	return &Syncer{
		db: db, pipeline: pipeline, clouds: clouds, adapters: adapters, now: now, settle: settle,
		metrics: m,
	}
}

// WithNetwork has the Syncer store the floating IPs and routers of every cloud
// whose entry sets observe_network through recorder, and returns it. It is a
// method rather than a parameter of New because the network listing is
// optional and New has many callers that do not want it.
func (s *Syncer) WithNetwork(recorder *network.Recorder) *Syncer {
	s.network = recorder
	return s
}

// Sync reconciles one cloud: it asks the adapter what the platform holds, diffs
// that against the projection, and ingests the difference as synthetic events
// through the ordinary pipeline.
//
// at is the instant the run is told it happens at. A nil at leaves the run on
// the clock the Syncer was built with, which is what every run does by default.
// A non-nil at is the run's one instant instead: every poll-time correction is
// dated at it, the sync_runs row is started at it, and the adapter is told the
// run is at it, so the window the adapter bounds itself by and the instants the
// corrections carry come from the same clock. The row's started_at has to carry
// it because that column is where the next run of this cloud starts its window,
// which is also why the instants told to the runs of one cloud must not go
// backwards.
//
// A run that recorded anything in Stats.Errors is 'failed' in sync_runs and
// comes back with a non-nil error, whether that error ended the run or only
// spoiled part of it. The Result is returned in either case, so that a caller
// can report the run id and the tally of a run that went badly. What such a run
// did observe is kept: an enumeration failure is missing information, and the
// corrections it did not keep the run from are facts either way.
//
// An adapter that implements SizeNamer has the cloud's size names replaced once
// the listing finished. A failure there is recorded like any other and fails
// the run, but it costs no resource type its completeness: the names say
// nothing about what the cloud holds.
//
// An adapter that implements Retyper has the cloud's type rules replaced right
// after that, under the same terms: a failure is recorded, fails the run, leaves
// the stored rules as they were, and costs no resource type its completeness. It
// holds back every move between two types, because a resource must not change its
// type before the pipeline can send its events after it. A run that finds no rule
// deletes the stored ones behind its correction batches instead, and keeps the
// ones that lead to a type it left a resource live under.
//
// A cloud whose entry sets register_projects, on an adapter that implements
// ProjectLister, has the projects the platform lists registered once the listing
// finished, and a registered one whose name or facts changed updated. A failure
// there fails the run like the size names do, and costs no resource type its
// completeness either. Nothing is written for a project the platform no longer
// lists.
//
// A cloud whose entry sets observe_network, on an adapter that implements
// NetworkLister and a Syncer built WithNetwork, has its floating IPs and routers
// stored as the last step, after every correction batch: a slow port listing
// cannot cost the run a correction. A failure there fails the run like the size
// names do and leaves the stored network as it was. A run that ended before
// this step lists no network.
func (s *Syncer) Sync(ctx context.Context, cloud string, at *time.Time) (Result, error) {
	entry, ok := s.clouds[cloud]
	if !ok {
		return Result{}, fmt.Errorf("syncing %s: %w", cloud, ErrUnknownCloud)
	}
	adapter, ok := s.adapters[entry.Adapter]
	if !ok {
		return Result{}, fmt.Errorf("syncing %s: no adapter named %q is registered", cloud, entry.Adapter)
	}

	// The run's own clock. A told instant is read once and answered for the rest
	// of the run, so that every stamp the run writes says the same thing however
	// long the run takes.
	now := s.now
	if at != nil {
		instant := at.UTC()
		now = func() time.Time { return instant }
	}

	// The lock lives for the session rather than for a transaction, so the run
	// holds a connection of its own for as long as it works.
	conn, err := s.db.Pool().Acquire(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("acquiring a connection for the sync of %s: %w", cloud, err)
	}
	locked, err := sqlcgen.New(conn).TrySyncLock(ctx, cloud)
	if err != nil {
		conn.Release()
		return Result{}, fmt.Errorf("locking the sync of %s: %w", cloud, err)
	}
	if !locked {
		conn.Release()
		return Result{}, fmt.Errorf("syncing %s: %w", cloud, ErrAlreadyRunning)
	}
	defer release(ctx, conn, cloud)

	q := sqlcgen.New(s.db.Pool())
	// The run row is written outside a transaction, so that a run in flight can
	// be seen at 'running' while it works rather than appearing when it ends.
	//
	// A told run states its started_at rather than leaving the column to now():
	// the next run of this cloud starts its window at that value, so a told run
	// whose row said now() would leave the window open from the wall clock rather
	// than from the instant it reconciled at.
	var startedAt pgtype.Timestamptz
	if at != nil {
		startedAt = pgtype.Timestamptz{Time: now(), Valid: true}
	}
	id, err := q.InsertSyncRun(ctx, sqlcgen.InsertSyncRunParams{Cloud: cloud, StartedAt: startedAt})
	if err != nil {
		return Result{}, fmt.Errorf("recording the sync run of %s: %w", cloud, err)
	}
	runID := id.String()
	// The empty slice rather than a nil one: the stored stats say "errors": []
	// for a clean run, which is a document an operator can read the same way
	// whatever the run did.
	stats := Stats{Errors: []string{}}

	// Once the row exists, no path may leave it at 'running'. Every error return
	// from here on goes through abort, which records the error in the row and
	// hands the caller the run id and the tally alongside it.
	abort := func(err error) (Result, error) {
		recordError(&stats, err.Error())
		if cerr := s.finish(ctx, id, cloud, stats); cerr != nil {
			err = errors.Join(err, cerr)
		}
		return Result{RunID: runID, Stats: stats}, err
	}

	since, err := lastCompleted(ctx, q, cloud)
	if err != nil {
		return abort(err)
	}
	// A deletion a run deferred happened before that run started, so the deleted
	// listing reaches back by the settle window to name it again. One the last
	// run booked is named again as well and corrects nothing.
	if since != nil && s.settle > 0 {
		reach := since.Add(-s.settle)
		since = &reach
	}

	// The instant the run looks at the platform. The adapter measures its deleted
	// listing from it and the diff its settle window, so both place the run at
	// the same instant.
	runAt := now().UTC()
	observed, incomplete, err := collect(ctx, adapter, entry.AdapterConfig, since, runAt, &stats)
	if err != nil {
		return abort(fmt.Errorf("listing the resources of %s: %w", cloud, err))
	}

	if namer, ok := adapter.(SizeNamer); ok {
		if err := s.storeSizeNames(ctx, namer, entry); err != nil {
			recordError(&stats, err.Error())
		}
	}
	// ruled says that no rule of the cloud is missing, which holds for an adapter
	// that lists none. ruleless says that the run found no rule, so that the stored
	// ones are to go.
	ruled, ruleless := true, false
	if retyper, ok := adapter.(Retyper); ok {
		stored, err := s.storeTypeRules(ctx, retyper, entry, observed, incomplete)
		if err != nil {
			recordError(&stats, err.Error())
			ruled = false
		}
		ruleless = err == nil && stored == 0
	}
	if lister, ok := adapter.(ProjectLister); ok && entry.RegisterProjects {
		counts, err := s.registerProjects(ctx, lister, entry)
		if err != nil {
			recordError(&stats, err.Error())
		}
		stats.Projects = counts
	}

	types, err := adapter.ResourceTypes(entry.AdapterConfig)
	if err != nil {
		return abort(fmt.Errorf("reading the resource types of %s: %w", cloud, err))
	}
	// Only a type the run reached the end of can say that a row it did not name
	// is gone. The set is the positive one for that reason: a type that holds
	// nothing is still a type that was enumerated. A type the adapter lists and
	// the run did not finish is in the map as false, which tells it from a type
	// this adapter says nothing about.
	//
	// An observation the adapter reported without naming a type is missing
	// information about the inventory as a whole rather than about one type of
	// it: there is no type to hold back, so no type may conclude that a row it
	// did not name is gone. collect records such an item under the empty key,
	// which screen refuses as a resource type, and the whole pass steps aside.
	enumerated := make(map[string]bool, len(types))
	for _, resourceType := range types {
		enumerated[resourceType] = !incomplete[""] && !incomplete[resourceType]
	}

	rows, err := q.ListCurrentResourcesByCloud(ctx, cloud)
	if err != nil {
		return abort(fmt.Errorf("loading the projection of %s: %w", cloud, err))
	}

	if checker, ok := adapter.(AbsenceChecker); ok {
		asked := false
		for _, resourceType := range types {
			ids := unobserved(resourceType, rows, observed)
			if !enumerated[resourceType] || len(ids) == 0 {
				continue
			}
			asked = true
			if err := checker.CheckAbsent(ctx, entry.AdapterConfig, resourceType, ids); err != nil {
				recordError(&stats,
					fmt.Sprintf("confirming the absent %s resources of %s: %v", resourceType, cloud, err))
				// False rather than taken out: the adapter still lists the type.
				enumerated[resourceType] = false
			}
		}
		// The platform may have taken its time to answer, and the settle window can
		// only defer a resource whose event diff sees.
		if asked {
			if rows, err = q.ListCurrentResourcesByCloud(ctx, cloud); err != nil {
				return abort(fmt.Errorf("loading the projection of %s: %w", cloud, err))
			}
		}
	}

	corrected, err := diff(runID, entry, observed, rows, enumerated, ruled, now, runAt, s.settle)
	if err != nil {
		return abort(err)
	}
	stats.Deferred = corrected.deferred
	// The corrections go in one transaction per batch rather than one for the
	// whole run, the way projection.Rebuild replays in batches and for the same
	// reason: the pipeline takes an advisory lock per resource that the
	// transaction holds until it commits, and the first sync of a fleet emits a
	// correction per resource. A run that fails partway keeps the batches it
	// committed, so the next one has less to do rather than exactly as much.
	for batch := range slices.Chunk(corrected.events, correctionBatchSize) {
		var done booked
		if err := s.db.WithTx(ctx, func(tx pgx.Tx) error {
			var err error
			done, err = s.book(ctx, tx, batch, corrected.leaving)
			return err
		}); err != nil {
			return abort(fmt.Errorf("ingesting the corrections of %s: %w", cloud, err))
		}
		stats.Deferred.Recent += done.heldBack

		// Counted once the batch is committed rather than once it is built: a
		// batch the database rolled back wrote nothing, and a row claiming those
		// corrections is a record of a fleet that never went through them.
		for _, e := range done.events {
			switch event.Categorize(e.EventType) {
			case event.CategoryCreate:
				stats.Created++
			case event.CategoryUpdate:
				// A refresh is a sync.update like any other update. The diff kept
				// its verdict by event id, and that is the only place it lives.
				if corrected.refreshes[e.EventID] {
					stats.Refreshed++
				} else {
					stats.Updated++
				}
			case event.CategoryDelete:
				stats.Deleted++
			}
		}
		// A refused correction is the run's problem rather than the batch's: it
		// was dead-lettered, the corrections around it landed, and the reason is
		// what an operator works from.
		for _, rejected := range done.rejected {
			recordError(&stats,
				fmt.Sprintf("event %s rejected: %s", rejected.EventID, rejected.Reason))
		}
	}

	if ruleless {
		if err := s.deleteTypeRules(ctx, entry, incomplete); err != nil {
			recordError(&stats, err.Error())
		}
	}

	if lister, ok := adapter.(NetworkLister); ok && entry.ObserveNetwork && s.network != nil {
		if err := s.storeNetwork(ctx, lister, entry, runAt); err != nil {
			recordError(&stats, err.Error())
		}
	}

	result := Result{RunID: runID, Stats: stats}
	if err := s.finish(ctx, id, cloud, stats); err != nil {
		return result, err
	}
	if stats.ErrorCount > 0 {
		return result, fmt.Errorf("the sync of %s did not finish clean: %s",
			cloud, strings.Join(stats.Errors, "; "))
	}
	return result, nil
}

// booked is what one batch of corrections came to: the events it handed to the
// pipeline, the ones of those the pipeline refused, and how many moves it held
// back.
type booked struct {
	events   []event.Event
	rejected []ingest.Rejected
	heldBack int
}

// book ingests one batch of corrections through tx. leaving holds the delete
// that belongs to a create of the batch, by the event id of the create, for a
// resource that moves between two types.
//
// The two halves of a move land together or not at all. The delete is ingested
// after the pipeline took the create and never for a create it refused, which
// leaves the resource live under the type it had. A delete carries no size, so
// the pipeline has nothing to refuse it for.
//
// A move whose left row is deleted, or holds an event newer than the move, is
// held back whole: the platform reported that event after the run read the rows,
// and a delete dated before it would leave an update behind the end of the
// resource. The rows are read under the lock on the type moves of the cloud, which
// waits for every ingest transaction that already looked a resource up, so the
// event such a transaction folded is seen. One that starts later waits for the
// batch and finds the resource where the move left it.
func (s *Syncer) book(ctx context.Context, tx pgx.Tx, batch []event.Event, leaving map[string]event.Event,
) (booked, error) {
	// The locks of both halves are taken up front and in one order, because the
	// pipeline sorts the resources of one call only.
	var keys []projection.Key
	var moving bool
	for _, e := range batch {
		keys = append(keys, keyOf(e))
		if left, ok := leaving[e.EventID]; ok {
			keys = append(keys, keyOf(left))
			moving = true
		}
	}
	q := sqlcgen.New(tx)
	if moving {
		// Taken ahead of the locks on the resources, as an ingest transaction does.
		if err := q.LockTypeMoves(ctx, batch[0].Cloud); err != nil {
			return booked{}, fmt.Errorf("locking the type moves of %s: %w", batch[0].Cloud, err)
		}
		if err := projection.Lock(ctx, tx, keys); err != nil {
			return booked{}, err
		}
	}

	var done booked
	for _, e := range batch {
		if left, ok := leaving[e.EventID]; ok {
			row, err := q.GetCurrentResource(ctx, sqlcgen.GetCurrentResourceParams{
				Cloud: left.Cloud, ResourceType: left.ResourceType, ResourceID: left.ResourceID,
			})
			if err != nil {
				return booked{}, fmt.Errorf("reading the row %s %s leaves: %w", left.ResourceType, left.ResourceID, err)
			}
			if row.State == stateDeleted || row.LastEventAt.Time.After(left.Timestamp) {
				done.heldBack++
				continue
			}
		}
		done.events = append(done.events, e)
	}

	var err error
	if done.rejected, err = s.ingest(ctx, tx, done.events); err != nil {
		return booked{}, err
	}
	refused := make(map[string]bool, len(done.rejected))
	for _, rejected := range done.rejected {
		refused[rejected.EventID] = true
	}
	var deletes []event.Event
	for _, e := range done.events {
		if left, ok := leaving[e.EventID]; ok && !refused[e.EventID] {
			deletes = append(deletes, left)
		}
	}
	rejected, err := s.ingest(ctx, tx, deletes)
	if err != nil {
		return booked{}, err
	}
	done.events = append(done.events, deletes...)
	done.rejected = append(done.rejected, rejected...)
	return done, nil
}

// ingest hands corrections to the pipeline and returns the ones it refused.
func (s *Syncer) ingest(ctx context.Context, tx pgx.Tx, corrections []event.Event) ([]ingest.Rejected, error) {
	items := make([]json.RawMessage, len(corrections))
	for i, e := range corrections {
		raw, err := json.Marshal(e)
		if err != nil {
			return nil, fmt.Errorf("marshaling the correction %s: %w", e.EventID, err)
		}
		items[i] = raw
	}
	outcome, err := s.pipeline.Ingest(ctx, tx, items, event.SourceReconciliation, nil)
	return outcome.Rejected, err
}

// keyOf is the projection key of the resource an event is about.
func keyOf(e event.Event) projection.Key {
	return projection.Key{Cloud: e.Cloud, ResourceType: e.ResourceType, ResourceID: e.ResourceID}
}

// finish ends a run: it writes the final row and, once that write landed,
// counts what the run did. A run counts once, when its final row is written, so
// a completion the database refused leaves the run in neither the sync_runs
// table nor the counters. Both paths out of a run go through here, which is
// what keeps the row and the counters saying the same thing.
func (s *Syncer) finish(ctx context.Context, id uuid.UUID, cloud string, stats Stats) error {
	if err := s.complete(ctx, id, stats); err != nil {
		return err
	}
	s.metrics.SyncRunFinished(cloud, runStatus(stats))
	// One call per action and per reason, the zero counts included: a finished
	// run makes every series appear, so a run that deleted nothing reports a
	// delete count of zero rather than no series at all.
	s.metrics.ResourcesReconciled(cloud, "created", stats.Created)
	s.metrics.ResourcesReconciled(cloud, "updated", stats.Updated)
	s.metrics.ResourcesReconciled(cloud, "refreshed", stats.Refreshed)
	s.metrics.ResourcesReconciled(cloud, "deleted", stats.Deleted)
	s.metrics.ResourcesDeferred(cloud, reasonTransitional, stats.Deferred.Transitional)
	s.metrics.ResourcesDeferred(cloud, reasonRecent, stats.Deferred.Recent)
	s.metrics.SyncErrorsRecorded(cloud, stats.ErrorCount)
	return nil
}

// runStatus is the status a finished run ends at. The sync_runs row and the
// status label of the run counter both come from here, so the two cannot drift.
func runStatus(stats Stats) string {
	if stats.ErrorCount > 0 {
		return statusFailed
	}
	return statusCompleted
}

// complete writes the run's final row at the status runStatus derives from the
// errors the run recorded, so that the two cannot disagree.
//
// The write runs on a context detached from the caller's. A run ends because
// its deadline passed as readily as because it finished, and a completion that
// the expired context refuses would leave the row at 'running' for a run that
// is over. It gets a deadline of its own, because the detached context has
// none: this write has to acquire a connection while the run still holds one,
// and waiting for it without a bound would hold the run's advisory lock forever.
func (s *Syncer) complete(ctx context.Context, id uuid.UUID, stats Stats) error {
	raw, err := json.Marshal(stats)
	if err != nil {
		return fmt.Errorf("marshaling the stats of sync run %s: %w", id, err)
	}

	done, cancel := context.WithTimeout(context.WithoutCancel(ctx), completionBudget)
	defer cancel()
	if err := sqlcgen.New(s.db.Pool()).CompleteSyncRun(done,
		sqlcgen.CompleteSyncRunParams{ID: id, Status: runStatus(stats), Stats: raw},
	); err != nil {
		return fmt.Errorf("completing sync run %s: %w", id, err)
	}
	return nil
}

// release gives the run's connection back after unlocking the cloud on it. It
// covers the successful return, the error return, and a panic alike, because a
// lock nobody releases keeps every later run of the cloud out.
//
// The unlock runs on a detached context for the same reason the completion
// does: a run whose context expired still holds the lock, and an unlock the
// dead context refuses would send the session back into the pool holding it. A
// session that could not be unlocked is therefore closed rather than reused,
// which is what makes the database drop the session-scoped lock with it. The
// detached context is bounded, because an unlock that waits forever on a
// database that stopped answering never reaches that close either.
func release(ctx context.Context, conn *pgxpool.Conn, cloud string) {
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), completionBudget)
	defer cancel()
	if err := sqlcgen.New(conn).UnlockSync(detached, cloud); err != nil {
		_ = conn.Conn().Close(detached)
	}
	conn.Release()
}

// lastCompleted is where an incremental run starts: the started_at of the last
// run of this cloud that completed. A cloud that never completed one gets no
// bound, which is what makes its first run a full one.
//
// A failed run does not move the bound. What it could not enumerate is exactly
// what it may have missed, so the next run walks that window again.
func lastCompleted(ctx context.Context, q *sqlcgen.Queries, cloud string) (*time.Time, error) {
	startedAt, err := q.GetLastCompletedSyncStartedAt(ctx, cloud)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading the last completed sync of %s: %w", cloud, err)
	}
	since := startedAt.Time
	return &since, nil
}

// collect drains the adapter's stream into the observations the diff works on.
// A later report of a resource replaces an earlier one, so an adapter that
// lists a resource twice states its final word rather than two facts.
//
// at is the instant this run is at, and it is the run's own clock rather than
// the adapter's: a window the adapter bounds itself by is measured from the
// same instant the run dates its corrections at.
//
// The second result is the set of resource types that stayed incomplete, which
// the missed-delete pass leaves alone. An error the stream yields is either an
// EnumerationError, which costs its type and nothing else, or an error about
// the run as a whole, which ends it: a platform that stopped answering says
// nothing about what it holds, and reading that as an empty inventory would
// delete a fleet.
func collect(ctx context.Context, adapter Adapter, cfg map[string]any, since *time.Time,
	at time.Time, stats *Stats,
) (map[resourceKey]ObservedResource, map[string]bool, error) {
	observed := map[resourceKey]ObservedResource{}
	incomplete := map[string]bool{}

	for obs, err := range adapter.ListResources(ctx, cfg, since, at) {
		if err != nil {
			var enumErr *EnumerationError
			if !errors.As(err, &enumErr) {
				return nil, nil, err
			}
			incomplete[enumErr.ResourceType] = true
			recordError(stats, err.Error())
			continue
		}
		if reason := screen(obs); reason != "" {
			// The type counts as incomplete as well: an item this run could not
			// read is an item it did not see, and the row it would have matched
			// must not be deleted for an absence the adapter caused. An item that
			// names no type is recorded under the empty key, which holds every
			// type back: it is missing information about the inventory as a whole
			// rather than about one type of it.
			recordError(stats, reason)
			incomplete[obs.ResourceType] = true
			continue
		}
		observed[resourceKey{ResourceType: obs.ResourceType, ResourceID: obs.ResourceID}] = obs
	}
	// A stream that stopped because the run's deadline passed enumerated nothing
	// conclusive. An adapter that returns on a cancelled context without yielding
	// an error would otherwise hand back a partial inventory that reads as a
	// complete one, and every resource it did not reach as a missed delete.
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("the resource stream ended early: %w", err)
	}
	return observed, incomplete, nil
}

// storeSizeNames replaces the size names stored for the cloud of entry with the
// ones namer lists, in one transaction. A listing that failed is no
// information rather than an empty list, and one naming an entry incompletely
// is an adapter bug: either leaves the stored rows as they are, and so does a
// write the database refused. A listing that succeeded empty deletes them.
func (s *Syncer) storeSizeNames(ctx context.Context, namer SizeNamer, entry CloudConfig) error {
	names, err := namer.SizeNames(ctx, entry.AdapterConfig)
	if err != nil {
		return fmt.Errorf("listing the size names of %s: %w", entry.Cloud, err)
	}

	// Sorted, so a listing with two incomplete entries names the same one on
	// every run, and the rows are inserted in one order.
	values := slices.SortedFunc(maps.Keys(names), compareSizeValue)
	for _, value := range values {
		if name := names[value]; value.ResourceType == "" || value.Member == "" ||
			value.Value == "" || name == "" {
			return fmt.Errorf("storing the size names of %s: the adapter reported an incomplete size name "+
				"(resource type %q, member %q, value %q, name %q)",
				entry.Cloud, value.ResourceType, value.Member, value.Value, name)
		}
	}

	if err := s.db.WithTx(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if err := q.DeleteSizeNames(ctx, entry.Cloud); err != nil {
			return fmt.Errorf("deleting the stored names: %w", err)
		}
		for _, value := range values {
			if err := q.InsertSizeName(ctx, sqlcgen.InsertSizeNameParams{
				Cloud:        entry.Cloud,
				ResourceType: value.ResourceType,
				Member:       value.Member,
				Value:        value.Value,
				Name:         names[value],
			}); err != nil {
				return fmt.Errorf("inserting the name of %q: %w", value.Value, err)
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("storing the size names of %s: %w", entry.Cloud, err)
	}
	return nil
}

// storeTypeRules replaces the type rules stored for the cloud of entry with the
// ones retyper lists and the ones the live resources of observed carry, in one
// transaction. The second kind keeps the events of a resource with it when the
// platform no longer lists the value its type is told by. A listing that failed
// is no information rather than an empty list, and one naming a rule incompletely
// is an adapter bug, and so is a rule that leads back to its own type: each
// leaves the stored rows as they are, and so does a write the database refused.
//
// It returns how many rules it stored. Where that is none, the stored rows are as
// they were: the caller deletes them with deleteTypeRules once it moved the
// resources they lead to.
//
// A rule that leads to a type of incomplete, the types this run did not reach the
// end of, is never deleted: the run cannot tell whether a resource it did not see
// still carries it.
func (s *Syncer) storeTypeRules(ctx context.Context, retyper Retyper, entry CloudConfig,
	observed map[resourceKey]ObservedResource, incomplete map[string]bool,
) (int, error) {
	listed, err := retyper.TypeRules(ctx, entry.AdapterConfig)
	if err != nil {
		return 0, fmt.Errorf("listing the type rules of %s: %w", entry.Cloud, err)
	}

	rules := slices.Clone(listed)
	for _, obs := range observed {
		if obs.TypeRule != nil && obs.DeletedAt == nil {
			rules = append(rules, *obs.TypeRule)
		}
	}
	// Sorted, so a listing with two incomplete rules names the same one on every
	// run, and the rows are inserted in one order. A value that is listed and
	// carried is one rule.
	slices.SortFunc(rules, compareTypeRule)
	rules = slices.Compact(rules)
	if len(rules) == 0 {
		return 0, nil
	}
	for _, rule := range rules {
		if rule.ResourceType == "" || rule.Member == "" || rule.Value == "" || rule.Becomes == "" ||
			rule.Becomes == rule.ResourceType {
			return 0, fmt.Errorf("storing the type rules of %s: the adapter reported an incomplete type rule "+
				"(resource type %q, member %q, value %q, becomes %q)",
				entry.Cloud, rule.ResourceType, rule.Member, rule.Value, rule.Becomes)
		}
	}

	if err := s.db.WithTx(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		// An observation without a type leaves every type unread, so nothing is
		// deleted for it.
		if !incomplete[""] {
			if err := q.DeleteTypeRules(ctx, sqlcgen.DeleteTypeRulesParams{
				Cloud: entry.Cloud, Unread: unreadTypes(incomplete),
			}); err != nil {
				return fmt.Errorf("deleting the stored rules: %w", err)
			}
		}
		for _, rule := range rules {
			if err := q.InsertTypeRule(ctx, sqlcgen.InsertTypeRuleParams{
				Cloud:        entry.Cloud,
				ResourceType: rule.ResourceType,
				Member:       rule.Member,
				Value:        rule.Value,
				Becomes:      rule.Becomes,
			}); err != nil {
				return fmt.Errorf("inserting the rule for %q: %w", rule.Value, err)
			}
		}
		return nil
	}); err != nil {
		return 0, fmt.Errorf("storing the type rules of %s: %w", entry.Cloud, err)
	}
	return len(rules), nil
}

// deleteTypeRules deletes the type rules of the cloud of entry, for a run that
// found none and has booked its corrections. It keeps the rules storeTypeRules
// never deletes, and every rule that leads to a type the projection still holds a
// resource live under. Such a resource is one the run left to a later one, and
// without a rule its next event would open a second row under the type it arrives
// under.
func (s *Syncer) deleteTypeRules(ctx context.Context, entry CloudConfig, incomplete map[string]bool) error {
	if incomplete[""] {
		return nil
	}
	if err := s.db.WithTx(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		// An ingest transaction that read the rules before can be opening a row
		// under the type one of them leads to.
		if err := q.LockTypeMoves(ctx, entry.Cloud); err != nil {
			return fmt.Errorf("locking the type moves: %w", err)
		}
		return q.DeleteUnheldTypeRules(ctx, sqlcgen.DeleteUnheldTypeRulesParams{
			Cloud: entry.Cloud, Unread: unreadTypes(incomplete),
		})
	}); err != nil {
		return fmt.Errorf("deleting the type rules of %s: %w", entry.Cloud, err)
	}
	return nil
}

// unreadTypes is the resource types of incomplete as a query takes them: the
// empty slice rather than a nil one, which the query reads as NULL.
func unreadTypes(incomplete map[string]bool) []string {
	return slices.AppendSeq([]string{}, maps.Keys(incomplete))
}

// storeNetwork stores the floating IPs and routers lister lists for the cloud
// of entry, as the cloud was at the run's instant at. A listing that failed is
// no information rather than an empty network, so it writes nothing, and neither
// does a write the database refused. A listing that succeeded empty deletes the
// stored rows of the cloud.
func (s *Syncer) storeNetwork(ctx context.Context, lister NetworkLister, entry CloudConfig, at time.Time) error {
	resources, err := lister.ListNetwork(ctx, entry.AdapterConfig)
	if err != nil {
		return fmt.Errorf("listing the network of %s: %w", entry.Cloud, err)
	}
	if err := s.network.Record(ctx, entry.Cloud, resources, at); err != nil {
		return fmt.Errorf("recording the network of %s: %w", entry.Cloud, err)
	}
	return nil
}

// registerProjects registers the projects lister lists for the cloud of entry,
// and updates the registered ones whose name or facts changed, in one
// transaction. A listing that failed, and one naming a project incompletely or
// twice, write nothing, and so does a transaction the database rolled back: the
// counts are zero then, because nothing was kept.
func (s *Syncer) registerProjects(ctx context.Context, lister ProjectLister, entry CloudConfig,
) (ProjectStats, error) {
	listed, err := lister.ListProjects(ctx, entry.AdapterConfig)
	if err != nil {
		return ProjectStats{}, fmt.Errorf("listing the projects of %s: %w", entry.Cloud, err)
	}

	// Sorted, so a listing with two incomplete items names the same one on every
	// run, and the rows are written in one order.
	slices.SortFunc(listed, func(a, b ObservedProject) int { return cmp.Compare(a.ExternalID, b.ExternalID) })
	observed := make([]projects.Observed, 0, len(listed))
	for i, project := range listed {
		if project.ExternalID == "" || project.Name == "" {
			return ProjectStats{}, fmt.Errorf("registering the projects of %s: the adapter reported an "+
				"incomplete project (external id %q, name %q)", entry.Cloud, project.ExternalID, project.Name)
		}
		if i > 0 && listed[i-1].ExternalID == project.ExternalID {
			return ProjectStats{}, fmt.Errorf("registering the projects of %s: the adapter reported the project %q twice",
				entry.Cloud, project.ExternalID)
		}
		observed = append(observed, observedOf(lister, entry, project))
	}

	var stats ProjectStats
	if err := s.db.WithTx(ctx, func(tx pgx.Tx) error {
		var err error
		stats.Registered, stats.Updated, err = projects.RefreshCloud(ctx, sqlcgen.New(tx),
			audit.ActorInternal, entry.Cloud, observed)
		return err
	}); err != nil {
		return ProjectStats{}, fmt.Errorf("registering the projects of %s: %w", entry.Cloud, err)
	}
	return stats, nil
}

// RefreshProject reads one project of cloud from the platform and registers it,
// or updates its registry row, the way a sync's project step does for every
// project the platform lists. actor is who the audit row names.
//
// It takes no sync lock and writes no sync_runs row: it is one project read at a
// caller's request, not a run. A cloud the configuration does not name returns
// ErrUnknownCloud, and one whose entry does not set register_projects, or whose
// adapter lists no projects, ErrNotRegistering. An error the adapter returns is
// wrapped, so ErrProjectNotFound still matches.
func (s *Syncer) RefreshProject(ctx context.Context, cloud, externalID, actor string,
) (projects.Outcome, sqlcgen.Project, error) {
	entry, ok := s.clouds[cloud]
	if !ok {
		return "", sqlcgen.Project{}, fmt.Errorf("refreshing a project of %s: %w", cloud, ErrUnknownCloud)
	}
	lister, ok := s.adapters[entry.Adapter].(ProjectLister)
	if !ok || !entry.RegisterProjects {
		return "", sqlcgen.Project{}, fmt.Errorf("refreshing a project of %s: %w", cloud, ErrNotRegistering)
	}

	project, err := lister.Project(ctx, entry.AdapterConfig, externalID)
	if err != nil {
		return "", sqlcgen.Project{}, fmt.Errorf("reading the project %s of %s: %w", externalID, cloud, err)
	}
	if project.Name == "" || project.ExternalID != externalID {
		return "", sqlcgen.Project{}, fmt.Errorf("reading the project %s of %s: the adapter reported an "+
			"incomplete project", externalID, cloud)
	}

	var (
		outcome projects.Outcome
		stored  sqlcgen.Project
	)
	if err := s.db.WithTx(ctx, func(tx pgx.Tx) error {
		var err error
		outcome, stored, err = projects.Refresh(ctx, sqlcgen.New(tx), actor, observedOf(lister, entry, project))
		return err
	}); err != nil {
		return "", sqlcgen.Project{}, fmt.Errorf("refreshing the project %s of %s: %w", externalID, cloud, err)
	}
	return outcome, stored, nil
}

// observedOf is the registry's form of one project the adapter of entry
// reported: the platform and the cloud come from the entry, never from the
// platform's answer.
func observedOf(lister ProjectLister, entry CloudConfig, project ObservedProject,
) projects.Observed {
	return projects.Observed{
		Platform:    entry.Platform,
		Cloud:       entry.Cloud,
		ExternalID:  project.ExternalID,
		Name:        project.Name,
		FactsMember: lister.ProjectFactsMember(),
		Facts:       project.Facts,
	}
}

// recordError keeps one reason the run has to report, and counts it either way.
// Past the cap only the count grows: the entries are stored, answered, and
// joined into one string, and nothing bounds how many an adapter produces.
//
// A platform's error text is bytes this service did not choose — an HTTP client
// hands the response body back verbatim — so a reason is bounded in length as
// well as in number. PostgreSQL holds no NUL in a jsonb document either, so an
// unscreened one would fail the write that records why the run ended and leave
// the row at 'running' for a run that is over. It is spelled out rather than
// dropped, so what the platform sent stays legible; the encoder already
// replaces every other byte that is not UTF-8.
func recordError(stats *Stats, msg string) {
	stats.ErrorCount++
	if len(stats.Errors) >= maxRecordedErrors {
		return
	}
	if len(msg) > maxErrorBytes {
		// The cut can fall inside a character the platform sent. The encoder
		// replaces what is left of it, the way it replaces every other byte that is
		// not UTF-8.
		msg = msg[:maxErrorBytes] + "… (truncated)"
	}
	stats.Errors = append(stats.Errors, strings.ReplaceAll(msg, "\x00", `\x00`))
}

// screen reports why an observation cannot be diffed, and the empty string for
// one that can. What it refuses is an adapter bug rather than a fact about the
// platform: a correction that names no resource, or hands a live resource to no
// project, is worse than the drift it was meant to fix.
func screen(obs ObservedResource) string {
	if obs.ResourceType == "" {
		return fmt.Sprintf("the adapter reported the resource %q without a resource type", obs.ResourceID)
	}
	if obs.ResourceID == "" {
		return fmt.Sprintf("the adapter reported a %s without a resource id", obs.ResourceType)
	}
	// A deleted resource is reported by its key alone: what state it was in and
	// who owned it is what the projection row already holds.
	if obs.DeletedAt != nil {
		return ""
	}
	if obs.State == "" {
		return fmt.Sprintf("the adapter reported the live %s %s without a state",
			obs.ResourceType, obs.ResourceID)
	}
	if obs.ProjectID == "" {
		return fmt.Sprintf("the adapter reported the live %s %s without a project id",
			obs.ResourceType, obs.ResourceID)
	}
	return ""
}

// resourceKey identifies one resource within a cloud. Both sides of the diff
// are keyed by it, which is how an observation and the projection row it
// belongs to meet.
type resourceKey struct {
	ResourceType string
	ResourceID   string
}

// corrections is what a run found to correct.
type corrections struct {
	// events is every correction in the order the run books them, the deletes
	// that belong to a move left out.
	events []event.Event
	// leaving holds the delete of every row a resource moves away from, by the
	// event id of the create it belongs to. The two are booked together.
	leaving map[string]event.Event
	// refreshes holds the event ids of the updates that are refreshes: the state
	// and the project match the row, and what differs is the application, or size
	// members refreshOnly admits, or both. Such an update is a sync.update like
	// any other; the run counts it apart.
	refreshes map[string]bool
	deferred  Deferred
}

// diff is the correction the observation implies for the projection: what the
// platform holds that the projection does not, what it holds differently, and
// what it no longer holds.
//
// enumerated names the resource types the adapter lists, and holds true for the
// ones the run reached the end of and whose absences, where the adapter checks
// them, it confirmed. A row of any other type is left alone, however absent it
// was from the observation.
//
// ruled says that the type rules of the cloud are the ones of this run. Without
// them the pipeline cannot send a collector's event after a resource that changed
// its type, so no resource moves, and none that carries a rule is created.
//
// now is the run's clock, which is where a correction the platform gave no
// instant for is dated.
//
// at is the instant the run looked at the platform, and settle the window
// before it. A difference on a resource the platform reports as in transition,
// or one whose change the platform or the projection dates inside the window,
// is no correction this run books: the collector's notification of it may still
// be on its way. The deferred count says how many waited, by the reason.
// The projection's own instant counts because the rows are read after the
// listing: a resource created after the platform answered and booked by the
// collector before the rows were read is a live row the observation does not
// name.
//
// A resource the platform reports under a type the projection does not hold it
// live under, while it holds the same id under another type, moves between the
// two. Its create is dated at poll time: the other type covers the time before,
// and a create at the platform's instant would hold that time twice. When the
// other row is still live and the observation does not name it, the create and
// the delete of that row are a pair. The run books both at one instant, the
// create first, or neither. A row of a type the adapter does not list belongs to
// another resource that shares the id, and moves nothing.
//
// A resource whose size is a daily measurement is refreshed at most once per UTC
// day. A refresh that would be the second event of a day is left out before the
// settle window is asked, and the deferred count does not hold it.
func diff(runID string, entry CloudConfig, observed map[resourceKey]ObservedResource,
	rows []sqlcgen.ListCurrentResourcesByCloudRow, enumerated map[string]bool, ruled bool,
	now func() time.Time, at time.Time, settle time.Duration,
) (corrections, error) {
	stored := make(map[resourceKey]sqlcgen.ListCurrentResourcesByCloudRow, len(rows))
	for _, row := range rows {
		stored[resourceKey{ResourceType: row.ResourceType, ResourceID: row.ResourceID}] = row
	}

	// The keys the projection holds a resource id under, in one order. An id has a
	// row for every type of the adapter its resource was ever booked under.
	heldUnder := make(map[string][]resourceKey, len(rows))
	for _, key := range slices.SortedFunc(maps.Keys(stored), compareResourceKey) {
		if _, listed := enumerated[key.ResourceType]; listed {
			heldUnder[key.ResourceID] = append(heldUnder[key.ResourceID], key)
		}
	}
	// The rows the observed pass decided about as the half of a pair, which the
	// absence pass leaves alone.
	settled := map[resourceKey]bool{}

	var events []event.Event
	leaving := map[string]event.Event{}
	refreshes := map[string]bool{}
	var deferred Deferred
	// A change after windowStart is recent. A window of 0 leaves it nil, which
	// turns the window off.
	var windowStart *time.Time
	if settle > 0 {
		start := at.Add(-settle)
		windowStart = &start
	}
	// Both passes walk their keys in one order, so that a run over one
	// observation always emits the same batch in the same sequence.
	for _, key := range slices.SortedFunc(maps.Keys(observed), compareResourceKey) {
		obs := observed[key]
		row, known := stored[key]
		state := obs.State
		var lastEvent *time.Time
		if known {
			lastEvent = &row.LastEventAt.Time
		}

		if obs.DeletedAt != nil {
			// A deletion the projection already holds, or one of a resource it
			// never held at all, corrects nothing. The owner is the row's: the
			// resource is gone, so who it belonged to is settled history.
			if known && row.State != stateDeleted {
				if deferred.changedRecently(windowStart, obs.DeletedAt, lastEvent) {
					continue
				}
				events = append(events,
					syntheticEvent(runID, entry, key, kindDelete,
						correctedAt(*obs.DeletedAt, row), row.ProjectID))
			}
			continue
		}

		if !known || row.State == stateDeleted {
			// The live row this resource leaves for the type it is observed under,
			// and the newest event that row holds.
			left, moves := leaves(key, heldUnder[key.ResourceID], stored, observed)
			var lastLeft *time.Time
			if moves {
				settled[left] = true
				at := stored[left].LastEventAt.Time
				lastLeft = &at
			}
			if deferred.inTransition(obs.Transitional) ||
				deferred.changedRecently(windowStart, obs.ChangedAt, lastEvent, lastLeft) {
				continue
			}
			// A create without the delete that belongs to it would hold the resource
			// under both types, and a delete without the create under neither. The
			// run that did not reach the end of the type the resource leaves must not
			// book the delete, and a create without a size is one the size schema of
			// the entered type can refuse.
			//
			// Without the rules of this run the next event the platform names under
			// another type would land behind the end of the row the resource left.
			if moves && (!enumerated[left.ResourceType] || obs.Size == nil) ||
				!ruled && (moves || obs.TypeRule != nil) {
				deferred.Recent++
				continue
			}
			// A resource the projection does not hold live starts a life here,
			// whether the run missed its creation or the resource has come back.
			// The platform's own instant is used when it exposes one; poll time is
			// the concept's accepted approximation when it does not.
			//
			// Only a resource the projection never held may be dated at that
			// instant. One whose row already holds a delete cannot be revived by a
			// create ordered before it: the fold takes the state from the newest
			// lifecycle event, which is then still that delete, so the correction
			// would land, count, and change nothing, and every later run would
			// write another one. One the projection holds under another type, live
			// or deleted, has its time before this run covered there.
			ts := now().UTC()
			if obs.CreatedAt != nil && !known && len(heldUnder[key.ResourceID]) == 0 {
				ts = *obs.CreatedAt
			}
			if moves {
				ts = correctedAt(ts, stored[left])
			}
			if known {
				ts = correctedAt(ts, row)
			}
			// A create reports the size the resource starts with. An adapter that
			// reported none leaves the resource sizeless rather than the event
			// invalid, so the correction still lands.
			size := obs.Size
			if size == nil {
				size = map[string]any{}
			}
			create := syntheticEvent(runID, entry, key, kindCreate, ts, obs.ProjectID)
			create.Payload = event.PayloadEnvelope{State: &state, Size: size, Application: obs.Application}
			events = append(events, create)
			if moves {
				leaving[create.EventID] = syntheticEvent(runID, entry, left, kindDelete, ts,
					stored[left].ProjectID)
			}
			continue
		}

		same, err := sameSize(obs.Size, row.Size)
		if err != nil {
			return corrections{}, fmt.Errorf("comparing the size of %s %s: %w",
				key.ResourceType, key.ResourceID, err)
		}
		if row.State == obs.State && row.ProjectID == obs.ProjectID && same &&
			sameApplication(obs.Application, row.Application) {
			continue
		}
		// An update whose whole difference lies in members no platform event
		// carries, or in members an older collector did not book that the row
		// does not hold yet, is a refresh: the sync delivers them rather than
		// correcting a lost event. So is one whose difference is the application,
		// alone or beside such members, because the platform announces no tag
		// change by itself. A state or an owner that differs is something an event
		// could have said.
		refresh := row.State == obs.State && row.ProjectID == obs.ProjectID
		if refresh && !same {
			refresh, err = refreshOnly(obs.Size, row.Size, obs.Unannounced, obs.Introduced)
			if err != nil {
				return corrections{}, fmt.Errorf("comparing the size of %s %s: %w",
					key.ResourceType, key.ResourceID, err)
			}
		}
		// A measured size is not refreshed on a UTC day that already holds an event
		// of the resource. The day is the one the correction would be dated on, which
		// a row dated ahead of this run moves. This comes before the settle window: a
		// refresh the day has no room for is not deferred, the next day measures
		// again.
		ts := correctedAt(now().UTC(), row)
		if refresh && obs.DailySize && sameUTCDay(ts, row.LastEventAt.Time) {
			continue
		}
		if deferred.inTransition(obs.Transitional) ||
			deferred.changedRecently(windowStart, obs.ChangedAt, lastEvent) {
			continue
		}
		// A resource that changed hands drifted like one that changed size, so
		// the correction names the owner the platform reports.
		update := syntheticEvent(runID, entry, key, kindUpdate, ts, obs.ProjectID)
		// A size or an application the adapter did not report is one that did not
		// change, and an event without it leaves the projection what it holds.
		update.Payload = event.PayloadEnvelope{State: &state, Size: obs.Size, Application: obs.Application}
		events = append(events, update)
		if refresh {
			refreshes[update.EventID] = true
		}
	}

	// What the projection holds live and the observation did not name at all. A
	// resource the adapter reported as deleted is not one of those: it already
	// got its correction at the instant the platform gave, and a second one
	// would carry the same synthetic id at poll time and bury that instant.
	for _, key := range slices.SortedFunc(maps.Keys(stored), compareResourceKey) {
		row := stored[key]
		if row.State == stateDeleted || !enumerated[key.ResourceType] || settled[key] {
			continue
		}
		if _, seen := observed[key]; seen {
			continue
		}
		// The platform gives no instant for a resource it no longer lists, so the
		// projection's is the only evidence of a change in flight.
		if deferred.changedRecently(windowStart, &row.LastEventAt.Time) {
			continue
		}
		events = append(events,
			syntheticEvent(runID, entry, key, kindDelete, correctedAt(now().UTC(), row), row.ProjectID))
	}
	return corrections{events: events, leaving: leaving, refreshes: refreshes, deferred: deferred}, nil
}

// unobserved names the resources of resourceType that rows holds live and the
// observation does not name, in ascending order. A resource the adapter reported
// as deleted is named.
func unobserved(resourceType string, rows []sqlcgen.ListCurrentResourcesByCloudRow,
	observed map[resourceKey]ObservedResource,
) []string {
	var ids []string
	for _, row := range rows {
		if row.ResourceType != resourceType || row.State == stateDeleted {
			continue
		}
		if _, seen := observed[resourceKey{ResourceType: resourceType, ResourceID: row.ResourceID}]; !seen {
			ids = append(ids, row.ResourceID)
		}
	}
	slices.Sort(ids)
	return ids
}

// leaves is the live row a resource observed under key moves away from: one of
// held, the keys the projection holds its id under, that is of another type,
// live, and not named by the observation. A row the observation names is another
// resource that shares the id, or one the platform reports as deleted, and the
// observed pass corrects it by itself. The second result is false when there is
// no such row.
func leaves(key resourceKey, held []resourceKey,
	stored map[resourceKey]sqlcgen.ListCurrentResourcesByCloudRow, observed map[resourceKey]ObservedResource,
) (resourceKey, bool) {
	for _, other := range held {
		if _, named := observed[other]; other != key && !named && stored[other].State != stateDeleted {
			return other, true
		}
	}
	return resourceKey{}, false
}

// inTransition reports whether a run leaves a correction to a later run because
// the platform is still changing the resource, and counts it if so. A caller
// asks it before changedRecently, so a correction that waits for both reasons
// counts once, as transitional.
func (d *Deferred) inTransition(transitional bool) bool {
	if transitional {
		d.Transitional++
	}
	return transitional
}

// changedRecently reports whether a run leaves a correction to a later run
// because one of instants lies after windowStart, and counts it if so. An
// instant after the run is recent too: a platform clock ahead of this host, or
// a told instant behind the cloud's present, dates a change the run cannot
// place before itself. A nil instant is never recent, and a nil windowStart
// turns the window off.
func (d *Deferred) changedRecently(windowStart *time.Time, instants ...*time.Time) bool {
	if windowStart == nil {
		return false
	}
	for _, instant := range instants {
		if instant != nil && instant.After(*windowStart) {
			d.Recent++
			return true
		}
	}
	return false
}

// correctedAt is when a correction of row is dated. It starts from the instant
// the platform gave where the platform gave one and from poll time where it did
// not, and neither is a guarantee of falling past what the row already holds: a
// platform whose clock runs ahead of this one dates its events in this service's
// future, and one that reports a deletion of a resource this run only just
// discovered dates it before the poll the discovery was approximated at.
//
// A correction the fold does not order last decides nothing. Both fold paths
// take a resource's state from its newest event, so a correction slotted
// underneath one would land, count, and change nothing, and every later run
// would mint another event id for the same drift. One that would fall there is
// dated one instant past the row's newest event instead, which is the resolution
// the column holds.
func correctedAt(ts time.Time, row sqlcgen.ListCurrentResourcesByCloudRow) time.Time {
	if ts.Before(row.LastEventAt.Time) {
		return row.LastEventAt.Time.Add(time.Microsecond).UTC()
	}
	return ts
}

// sameUTCDay reports whether a and b fall on one calendar day in UTC, whatever
// zone either is in: Truncate rounds the instant and not the clock a zone shows.
func sameUTCDay(a, b time.Time) bool {
	return a.Truncate(24 * time.Hour).Equal(b.Truncate(24 * time.Hour))
}

// syntheticEvent is the shell every correction shares: the id the run derives
// for it, the coordinates of the cloud it belongs to, and the source that marks
// it as this framework's output rather than a collector's.
//
// A delete carries no payload. The core forces the state of a deleted resource
// itself, and a size is not something a resource that is gone reports.
func syntheticEvent(runID string, entry CloudConfig, key resourceKey, kind string,
	ts time.Time, projectID string,
) event.Event {
	return event.Event{
		EventID:      ids.SyntheticEventID(runID, entry.Cloud, key.ResourceType, key.ResourceID, kind),
		Timestamp:    ts,
		EventType:    "sync." + kind,
		Platform:     entry.Platform,
		Cloud:        entry.Cloud,
		ResourceType: key.ResourceType,
		ResourceID:   key.ResourceID,
		ProjectID:    projectID,
		Source:       event.SourceReconciliation,
	}
}

// sameSize reports whether the observed size says what the projection row
// already holds. The comparison runs over the decoded documents rather than
// over their bytes, so a size an adapter built from an int and the JSON number
// the database returns for it are one size rather than drift.
//
// An adapter that reported no size reported no evidence: that reads as
// unchanged, never as a size that became empty.
func sameSize(observed map[string]any, stored []byte) (bool, error) {
	if observed == nil {
		return true, nil
	}

	raw, err := json.Marshal(observed)
	if err != nil {
		return false, fmt.Errorf("marshaling the observed size: %w", err)
	}
	var reported, held any
	if err := json.Unmarshal(raw, &reported); err != nil {
		return false, fmt.Errorf("decoding the observed size: %w", err)
	}
	if err := json.Unmarshal(stored, &held); err != nil {
		return false, fmt.Errorf("decoding the stored size: %w", err)
	}
	return reflect.DeepEqual(reported, held), nil
}

// sameApplication reports whether the observed application is the one the row is
// reported under. An observation that names none differs from no row. The row
// holds the name, so a resource without the tag is compared as untagged rather
// than as the empty string it is observed with.
func sameApplication(observed *string, stored string) bool {
	return observed == nil || application.Name(*observed) == stored
}

// refreshOnly reports whether every member the observed size and the stored one
// differ in is named in unannounced, the members no platform event carries, or
// is named in introduced and held by the observed size alone: a member the
// events of an older collector did not carry, which the sync delivers for the
// first time. An update whose whole difference lies there is a refresh rather
// than drift.
//
// Empty unannounced and introduced lists make no update a refresh, and nothing
// is decoded for them. Otherwise both sides are decoded the way sameSize decodes
// them. A stored null reads as a size without members, and a stored document
// that is not an object has no members to tell apart, so it makes no refresh
// either. Any other member one side holds and the other does not differs.
func refreshOnly(observed map[string]any, stored []byte, unannounced, introduced []string) (bool, error) {
	if len(unannounced) == 0 && len(introduced) == 0 {
		return false, nil
	}

	raw, err := json.Marshal(observed)
	if err != nil {
		return false, fmt.Errorf("marshaling the observed size: %w", err)
	}
	var reported, held any
	if err := json.Unmarshal(raw, &reported); err != nil {
		return false, fmt.Errorf("decoding the observed size: %w", err)
	}
	if err := json.Unmarshal(stored, &held); err != nil {
		return false, fmt.Errorf("decoding the stored size: %w", err)
	}
	reportedMembers, ok := sizeMembers(reported)
	if !ok {
		return false, nil
	}
	heldMembers, ok := sizeMembers(held)
	if !ok {
		return false, nil
	}

	// The union of both sides' members: one that only one side holds differs,
	// unless it is unannounced or an introduced member the row does not hold.
	for _, members := range []map[string]any{reportedMembers, heldMembers} {
		for member := range members {
			if sameMember(reportedMembers, heldMembers, member) ||
				slices.Contains(unannounced, member) {
				continue
			}
			if _, inRow := heldMembers[member]; !inRow && slices.Contains(introduced, member) {
				continue
			}
			return false, nil
		}
	}
	return true, nil
}

// sizeMembers is a decoded size document as its members. A JSON null is a size
// without members; the second result is false for a document that is not an
// object.
func sizeMembers(decoded any) (map[string]any, bool) {
	if decoded == nil {
		return map[string]any{}, true
	}
	members, ok := decoded.(map[string]any)
	return members, ok
}

// sameMember reports whether two decoded size documents agree on one member: both
// hold it, and with the same value.
func sameMember(a, b map[string]any, member string) bool {
	va, inA := a[member]
	vb, inB := b[member]
	return inA && inB && reflect.DeepEqual(va, vb)
}

// compareSizeValue orders two size values byte-wise over their three fields,
// which is the order a run stores its size names in.
func compareSizeValue(a, b SizeValue) int {
	return cmp.Or(
		strings.Compare(a.ResourceType, b.ResourceType),
		strings.Compare(a.Member, b.Member),
		strings.Compare(a.Value, b.Value),
	)
}

// compareTypeRule orders two type rules byte-wise over their four fields, which
// is the order a run stores its type rules in.
func compareTypeRule(a, b TypeRule) int {
	return cmp.Or(
		strings.Compare(a.ResourceType, b.ResourceType),
		strings.Compare(a.Member, b.Member),
		strings.Compare(a.Value, b.Value),
		strings.Compare(a.Becomes, b.Becomes),
	)
}

// compareResourceKey orders two keys byte-wise over their two fields, which is
// the order the corrections of one run are emitted in.
func compareResourceKey(a, b resourceKey) int {
	return cmp.Or(
		strings.Compare(a.ResourceType, b.ResourceType),
		strings.Compare(a.ResourceID, b.ResourceID),
	)
}
