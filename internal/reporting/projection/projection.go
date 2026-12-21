// Package projection folds ingested events into current_resources, the one row
// per (cloud, resource_type, resource_id) that says what a resource is right
// now. The row is derived state: the events table is the source of truth, and
// every row here can be thrown away and folded again from it.
//
// Two paths write a row. Apply folds a batch of just-ingested events onto the
// row as it stands, which costs one read and one write per resource key. That
// works only while no event of the batch is older than what the row already
// folded, because the incremental fold cannot slot an event underneath the ones
// already applied. A late event therefore sends Apply to Replay, which folds the
// resource's whole history through internal/core/timeline. Both paths write the
// same row for the same history, which is what keeps the order events arrive in
// out of the result.
//
// Both paths take the transaction-scoped advisory lock on the resource key
// before they read anything, so two transactions that touch the same resource
// fold one after the other, and a Rebuild waits for the ingest transaction
// holding the key instead of writing over its result.
//
// Rows are never deleted. A deleted resource keeps its row with state "deleted"
// and deleted_at set, which is the candidate index later phases scan.
//
// A row also says since when its state holds, in state_since: the start of the
// trailing run of the resource's intervals that share its state, or deleted_at
// on a deleted row. Replay is the reference for it. The incremental fold keeps
// it as long as it can tell the run apart; a change at the very instant the
// current state began is one it cannot, and goes to Replay like a late event. A
// row written before the column existed carries NULL until Replay folds it,
// which FillStateSince does in the background and Apply does on the first event
// that reaches the row.
//
// The normative specification is roadmap/01-phase-1-core-platform-openstack.md,
// WP 1.7.
package projection

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/b42labs/tally/internal/core/application"
	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/core/timeline"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// stateDeleted is the state a deleted resource keeps. The core sets it itself
// instead of reading it off the delete event, which carries no state.
const stateDeleted = "deleted"

// emptySize is what the NOT NULL size column holds for a resource whose history
// has not reported a size yet.
const emptySize = "{}"

// rebuildBatchSize is how many resource keys one Rebuild transaction replays. It
// bounds how long a transaction holds its locks, and a run that dies partway
// leaves every batch before it rebuilt, so the run can simply be repeated.
const rebuildBatchSize = 100

// stateSincePageSize is how many keys one page of FillStateSince lists. The
// page is replayed in batches of rebuildBatchSize.
const stateSincePageSize = 1000

// maxNamedFailures is how many keys whose replay failed one FillStateSince pass
// names in its error. The keys past them are counted, so the error of a pass
// stays the same size however many keys fail.
const maxNamedFailures = 20

// errNeedsReplay is what fold returns for an event the incremental path cannot
// place: a change of state, a delete or a re-create at an instant that is not
// after the one the current state began at. The timeline drops the zero-length
// interval such an event closes, so the run the row is in may reach further
// back than the fold can see, and only a Replay of the history can tell.
var errNeedsReplay = errors.New("the state changes at the instant the current state began")

// The check migration 0010 put on current_resources, as Postgres names it when
// a fold breaks it. Matching the constraint and not the SQLSTATE alone is what
// keeps another check violation from being taken for a poisoned history and
// skipped.
const (
	checkViolation       = "23514"
	virtualKeyConstraint = "current_resources_virtual_key"
)

// Key identifies the resource a projection row belongs to. It is the primary key
// of current_resources and the string the advisory lock hashes.
type Key struct {
	Cloud        string
	ResourceType string
	ResourceID   string
}

// id renders the key the way LockResource concatenates it, which is what the
// error messages of this package name a resource by.
func (k Key) id() string {
	return k.Cloud + ":" + k.ResourceType + ":" + k.ResourceID
}

// Filter narrows a Rebuild to part of the fleet. An empty field filters nothing,
// so the zero Filter rebuilds every resource the events table knows.
type Filter struct {
	Cloud        string
	ResourceType string
}

// Apply folds newEvents onto the projection row of key. Callers group the events
// they just inserted per resource key and call this once per key from the same
// transaction, so that the events and the row they imply commit together.
//
// The fold is incremental as long as no event of the batch predates the row's
// last_event_at. One that does is a late event, which the incremental fold
// cannot place, so the call turns into a Replay of the whole history. Two more
// cases turn into one: a row without a state_since, which was written before
// the column existed or by a writer that left it out, and an event that changes
// the state at the instant the current state began, which the incremental fold
// cannot tell the start of the state's run for. An empty batch changes nothing.
//
// m counts the replay these cases cause. A nil m records nothing.
func Apply(ctx context.Context, tx pgx.Tx, key Key, newEvents []event.Stored, m *metrics.Metrics) error {
	if len(newEvents) == 0 {
		return nil
	}

	q := sqlcgen.New(tx)
	if err := lock(ctx, q, key); err != nil {
		return err
	}
	current, found, err := loadRow(ctx, q, key)
	if err != nil {
		return err
	}

	ordered := slices.Clone(newEvents)
	slices.SortStableFunc(ordered, timeline.Compare)

	if found && (!current.hasStateSince || ordered[0].Timestamp.Before(current.lastEventAt)) {
		return Replay(ctx, tx, key, m)
	}

	for _, e := range ordered {
		if err := current.fold(e); err != nil {
			// Nothing is written before the loop ends, so the replay starts from
			// the row as it stands.
			if errors.Is(err, errNeedsReplay) {
				return Replay(ctx, tx, key, m)
			}
			return err
		}
	}
	return upsert(ctx, q, key, current)
}

// Replay folds the full history of key into its projection row, which is how a
// late event and an operator-triggered rebuild both reach a correct row.
//
// A key without history leaves the row untouched: there is nothing to derive a
// snapshot from.
//
// The advisory lock is taken here as well. It is reentrant within a transaction,
// so the Apply path that lands here pays nothing for it, and taking it is what
// keeps a rebuild from folding a resource another transaction is ingesting.
//
// m counts the replay. A nil m records nothing.
func Replay(ctx context.Context, tx pgx.Tx, key Key, m *metrics.Metrics) error {
	// Every replay counts, including one that finds no history and writes no row:
	// what the counter reports is how often this path was taken, not how many
	// rows came out of it.
	m.ProjectionReplayed(key.Cloud)

	q := sqlcgen.New(tx)
	if err := lock(ctx, q, key); err != nil {
		return err
	}

	// No scope and no page size: the projection row is derived from every event
	// stored for the key, whoever owned the resource when each of them arrived
	// and however many there are.
	rows, err := q.ListEventsForResource(ctx, sqlcgen.ListEventsForResourceParams{
		Cloud:        key.Cloud,
		ResourceType: key.ResourceType,
		ResourceID:   key.ResourceID,
	})
	if err != nil {
		return fmt.Errorf("loading the history of %s: %w", key.id(), err)
	}
	if len(rows) == 0 {
		return nil
	}

	history := make([]event.Stored, len(rows))
	for i, row := range rows {
		stored, err := Decode(row)
		if err != nil {
			return err
		}
		history[i] = stored
	}

	// The query orders the history, so its first event is the one the row
	// reports as the earliest and its final event the one it reports as the
	// last seen.
	last := history[len(history)-1]
	tl := timeline.Build(history)

	current := snapshot{
		platform:      last.Platform,
		projectID:     last.ProjectID,
		size:          []byte(emptySize),
		application:   application.Untagged,
		firstEventAt:  history[0].Timestamp,
		createdAt:     tl.CreatedAt,
		deletedAt:     tl.DeletedAt,
		lastEventType: last.EventType,
		lastEventAt:   last.Timestamp,
	}
	// The size comes from the events rather than from the intervals: a resource
	// created and deleted at one instant leaves a zero-duration interval, which
	// bills nothing and is therefore dropped, but the size its history reported
	// is still what the row has to carry. The incremental fold takes the size of
	// the last event that reported one, so this does too. The application is
	// taken the same way, from the last event that names one. A delete is left
	// out of that: neither the incremental fold nor the timeline reads its
	// payload, and the row has to name the application the usage is billed under.
	for _, e := range history {
		if e.Payload.Application != nil && event.Categorize(e.EventType) != event.CategoryDelete {
			current.application = application.Name(*e.Payload.Application)
		}
		if e.Payload.Size == nil {
			continue
		}
		size, err := json.Marshal(e.Payload.Size)
		if err != nil {
			return fmt.Errorf("marshaling the size of %s: %w", key.id(), err)
		}
		current.size = size
	}
	// A history that starts without a create leaves CreatedAt nil, and a history
	// whose changes all fall on one instant leaves no interval behind.
	if n := len(tl.Intervals); n > 0 {
		current.state = tl.Intervals[n-1].State
	}
	if tl.DeletedAt != nil {
		current.state = stateDeleted
	}
	// A history that leaves neither an interval nor a delete has nothing the
	// state could have begun at but its last event.
	switch {
	case tl.DeletedAt != nil:
		current.stateSince = *tl.DeletedAt
	case len(tl.Intervals) > 0:
		current.stateSince = trailingRunStart(tl.Intervals)
	default:
		current.stateSince = last.Timestamp
	}
	current.hasStateSince = true
	payload, err := json.Marshal(last.Payload)
	if err != nil {
		return fmt.Errorf("marshaling the payload of event %s: %w", last.EventID, err)
	}
	current.lastPayload = payload

	return upsert(ctx, q, key, current)
}

// trailingRunStart is the start of the trailing run of intervals: walking back
// from the last one while the interval before it has the same state and ends
// where the next one starts. A size, project or application change inside one
// state splits an interval and keeps the run; a gap, which a delete followed by
// a later create leaves, ends it.
//
// The engine's trailingStateRuns in internal/engine/runs applies the same rule
// to the metering drafts of a cost snapshot, and the unattached-volume report
// prices a state run only while the two agree.
func trailingRunStart(intervals []timeline.Interval) time.Time {
	first := len(intervals) - 1
	for first > 0 {
		before, next := intervals[first-1], intervals[first]
		if before.State != next.State || before.End == nil || !before.End.Equal(next.Start) {
			break
		}
		first--
	}
	return intervals[first].Start
}

// Rebuild replays every resource key the filter selects and returns how many it
// replayed. It is the operational guarantee behind the projection: whatever a
// row holds, the history it is derived from can produce it again.
//
// The keys are listed outside a transaction and replayed in batches, one
// transaction each. A run that fails partway returns the keys it got through
// along with the error, and repeating it costs only the work it redoes.
//
// A key whose history was written under a virtual platform or cloud folds into a
// row current_resources refuses. The run leaves that row as it stands, goes on
// with the keys after it, and returns an error naming every key it skipped: the
// history behind such a key can only be corrected by an operator who knows which
// real cloud it belonged to, and until then it must not cost the rest of the
// fleet its rebuild. The keys are listed in the error because nothing else
// enumerates what a run left stale.
//
// m counts one replay per key the run reaches. A nil m records nothing.
func Rebuild(ctx context.Context, s *store.Store, filter Filter, m *metrics.Metrics) (int, error) {
	rows, err := sqlcgen.New(s.Pool()).ListResourceKeys(ctx, sqlcgen.ListResourceKeysParams{
		Cloud:        text(filter.Cloud),
		ResourceType: text(filter.ResourceType),
	})
	if err != nil {
		return 0, fmt.Errorf("listing the resource keys: %w", err)
	}

	keys := make([]Key, len(rows))
	for i, row := range rows {
		keys[i] = Key{Cloud: row.Cloud, ResourceType: row.ResourceType, ResourceID: row.ResourceID}
	}
	// The query orders the keys under the database's collation, which sorts
	// punctuation and case differently from the byte-wise order a batch of
	// events is folded in. Sorting them here is what makes a rebuild and a
	// concurrent batch take the locks of the keys they share in one order.
	slices.SortFunc(keys, CompareKey)

	rebuilt := 0
	var poisoned []Key
	for batch := range slices.Chunk(keys, rebuildBatchSize) {
		replayed, skipped, err := replayBatch(ctx, s, batch, m, replayAll)
		if err != nil {
			return rebuilt, fmt.Errorf("rebuilding the projections: %w", err)
		}
		rebuilt += replayed
		poisoned = append(poisoned, skipped...)
	}
	if len(poisoned) > 0 {
		ids := make([]string, len(poisoned))
		for i, key := range poisoned {
			ids[i] = key.id()
		}
		return rebuilt, fmt.Errorf("%d resource key(s) hold a history written under a virtual platform or cloud and keep the row they had: %s",
			len(poisoned), strings.Join(ids, ", "))
	}
	return rebuilt, nil
}

// FillStateSince replays every projection row whose state_since is NULL and
// returns how many keys it replayed and how many rows are still NULL after the
// pass. It is the background pass that fills the rows written before the column
// existed, and the rows a writer of the previous release changed during a
// rolling upgrade.
//
// One pass pages through the NULL rows by key, from after the last key of the
// page before, and replays each page in batches of rebuildBatchSize the way
// Rebuild does. The cursor is what ends a pass over rows that stay NULL: a key
// whose events are gone writes nothing, a key whose history the virtual-key
// check refuses is skipped, a key whose replay fails is passed over, and a row
// the guard of migration 0014 just emptied waits for the next pass.
//
// A key is replayed only while its row is still NULL once the key's advisory
// lock is held, so two processes running a pass at once wait for each other's
// batches and do not replay a key twice.
//
// A batch that fails is replayed again one key at a time, so one key whose
// replay fails costs the pass that key alone. The pass then goes on and returns
// both counts with the failures joined: the first maxNamedFailures each name
// their key, and the rest are counted. A batch of more than one key where every
// key fails on its own as well, each on an error of the database rather than of
// its history, a read-only database or a revoked grant for example, ends the
// pass with the failures so far. So does a failure to list or count the rows,
// and a done ctx; all three return the replays so far and no count of the rows
// left.
//
// m counts one replay per key the pass replays. A nil m records nothing.
func FillStateSince(ctx context.Context, s *store.Store, m *metrics.Metrics) (replayed, left int, err error) {
	q := sqlcgen.New(s.Pool())
	var cursor sqlcgen.ListResourceKeysWithoutStateSinceParams
	var failed []error
	failedKeys := 0
	// failure joins the failures the pass named and counts the keys past them.
	failure := func() error {
		if more := failedKeys - len(failed); more > 0 {
			return errors.Join(append(failed, fmt.Errorf("%d more keys failed", more))...)
		}
		return errors.Join(failed...)
	}
	for {
		cursor.PageSize = stateSincePageSize
		rows, err := q.ListResourceKeysWithoutStateSince(ctx, cursor)
		if err != nil {
			return replayed, 0, fmt.Errorf("listing the resources without a state_since: %w", err)
		}

		keys := make([]Key, len(rows))
		for i, row := range rows {
			keys[i] = Key{Cloud: row.Cloud, ResourceType: row.ResourceType, ResourceID: row.ResourceID}
		}
		// The next page starts after the last row in the database's order, which
		// the sort below for the lock order does not keep.
		if n := len(rows); n > 0 {
			cursor.CursorCloud = text(rows[n-1].Cloud)
			cursor.CursorResourceType = text(rows[n-1].ResourceType)
			cursor.CursorResourceID = text(rows[n-1].ResourceID)
		}
		slices.SortFunc(keys, CompareKey)
		for batch := range slices.Chunk(keys, rebuildBatchSize) {
			n, _, err := replayBatch(ctx, s, batch, m, fillOne)
			if err == nil {
				replayed += n
				continue
			}
			if ctx.Err() != nil {
				return replayed, 0, err
			}
			dbFailures := 0
			for _, key := range batch {
				n, _, err := replayBatch(ctx, s, []Key{key}, m, fillOne)
				if err != nil {
					if ctx.Err() != nil {
						return replayed, 0, err
					}
					if isDatabaseFailure(err) {
						dbFailures++
					}
					failedKeys++
					if len(failed) < maxNamedFailures {
						failed = append(failed, fmt.Errorf("filling the state_since of %s: %w", key.id(), err))
					}
					continue
				}
				replayed += n
			}
			// Not one key of the batch went through on its own, and every one failed
			// on the database rather than on its history: the rest of the pass would
			// only repeat it. The rows left NULL after a pass are mostly the ones
			// whose history fails, so a batch of those alone goes on.
			if len(batch) > 1 && dbFailures == len(batch) {
				return replayed, 0, fmt.Errorf("every key of a batch of %d failed on its own: %w", len(batch), failure())
			}
		}
		if len(rows) < stateSincePageSize {
			break
		}
	}

	count, err := q.CountResourcesWithoutStateSince(ctx)
	if err != nil {
		return replayed, 0, fmt.Errorf("counting the resources without a state_since: %w", err)
	}
	return replayed, int(count), failure()
}

// replayAll is the replay of Rebuild, which folds every key it lists.
func replayAll(ctx context.Context, tx pgx.Tx, key Key, m *metrics.Metrics) (bool, error) {
	return true, Replay(ctx, tx, key, m)
}

// fillOne is the replay of FillStateSince. It takes the key's lock first and
// replays the key only while its row is still without a state_since: another
// pass or an Apply may have filled it since the page was listed.
func fillOne(ctx context.Context, tx pgx.Tx, key Key, m *metrics.Metrics) (bool, error) {
	q := sqlcgen.New(tx)
	if err := lock(ctx, q, key); err != nil {
		return false, err
	}
	row, found, err := loadRow(ctx, q, key)
	if err != nil {
		return false, err
	}
	if found && row.hasStateSince {
		return false, nil
	}
	return true, Replay(ctx, tx, key, m)
}

// replayBatch replays one batch of keys in one transaction and reports how many
// rows it wrote and which keys it left alone. replay is one key's replay, and
// reports whether it replayed the key.
//
// A fold the projection's check refuses aborts the statement, and Postgres
// leaves the transaction it ran in unusable, so every key is replayed inside a
// savepoint of its own: the keys folded before the offending one keep what they
// wrote, and the keys after it are still replayed. Every other failure is the
// run's and takes the batch with it.
func replayBatch(ctx context.Context, s *store.Store, batch []Key, m *metrics.Metrics,
	replay func(context.Context, pgx.Tx, Key, *metrics.Metrics) (bool, error),
) (int, []Key, error) {
	replayed := 0
	var poisoned []Key
	if err := s.WithTx(ctx, func(tx pgx.Tx) error {
		for _, key := range batch {
			savepoint, err := tx.Begin(ctx)
			if err != nil {
				return fmt.Errorf("opening the savepoint of %s: %w", key.id(), err)
			}
			done, err := replay(ctx, savepoint, key, m)
			if err != nil {
				if !isVirtualKeyViolation(err) {
					return err
				}
				if rollback := savepoint.Rollback(ctx); rollback != nil {
					return fmt.Errorf("rolling the savepoint of %s back: %w", key.id(), rollback)
				}
				poisoned = append(poisoned, key)
				continue
			}
			if err := savepoint.Commit(ctx); err != nil {
				return fmt.Errorf("releasing the savepoint of %s: %w", key.id(), err)
			}
			if done {
				replayed++
			}
		}
		return nil
	}); err != nil {
		// The transaction rolled back, so the batch wrote nothing and skipped
		// nothing an operator has to hear about.
		return 0, nil, err
	}
	return replayed, poisoned, nil
}

// isVirtualKeyViolation reports whether err is the projection refusing a row
// under a virtual platform or cloud, which is a history to be corrected rather
// than a run to be given up on.
func isVirtualKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == checkViolation &&
		pgErr.ConstraintName == virtualKeyConstraint
}

// isDatabaseFailure reports whether err is the database refusing the work
// rather than a key's history refusing its replay: a connection that could not
// be opened or was lost, a read-only transaction (25006), a missing grant
// (42501), a server shutting down (class 57P) or out of resources (class 53).
// An error it does not know is taken for the key's, which costs the pass that
// key alone.
func isDatabaseFailure(err error) bool {
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "25006" || pgErr.Code == "42501" ||
			strings.HasPrefix(pgErr.Code, "08") || strings.HasPrefix(pgErr.Code, "57P") ||
			strings.HasPrefix(pgErr.Code, "53")
	}
	return pgconn.Timeout(err) || pgconn.SafeToRetry(err)
}

// CompareKey orders two resource keys byte-wise over their three fields. It is
// exported because every path that folds several resources has to take their
// advisory locks in this one order: two transactions locking the keys they
// share in opposite orders deadlock, and Postgres kills one of them.
func CompareKey(a, b Key) int {
	return cmp.Or(
		strings.Compare(a.Cloud, b.Cloud),
		strings.Compare(a.ResourceType, b.ResourceType),
		strings.Compare(a.ResourceID, b.ResourceID),
	)
}

// snapshot is a projection row while it is being folded. It holds size and
// payload as the JSON the columns take, so a row read back from the database
// carries them through the fold untouched.
type snapshot struct {
	platform  string
	projectID string
	state     string
	size      []byte
	// application is the name the resource is reported under, never empty.
	application string
	// firstEventAt is the earliest event folded into the row. It is not
	// optional the way createdAt is: a row is written only where there is a
	// history to derive it from, so every row has one, whether or not that
	// history opens with a create.
	firstEventAt  time.Time
	createdAt     *time.Time
	deletedAt     *time.Time
	lastEventType string
	lastEventAt   time.Time
	lastPayload   []byte
	// stateSince is the instant the row's state began, and hasStateSince
	// whether the row carries one: a row written before the column existed, or
	// by a writer that left it out, does not.
	stateSince    time.Time
	hasStateSince bool
}

// fold applies one event to the snapshot. It is the incremental path, so it
// takes e for the newest event the resource has: nothing here reconsiders what
// earlier events decided.
//
// The state's run restarts at e when e is a delete, when the row is new, when
// the state changes, or when a create brings a deleted resource back. A restart
// at an instant that is not after the current state_since returns
// errNeedsReplay and leaves the snapshot to be thrown away.
func (s *snapshot) fold(e event.Stored) error {
	category := event.Categorize(e.EventType)
	before, wasDeleted, isNew := s.state, s.deletedAt != nil, s.firstEventAt.IsZero()

	switch category {
	case event.CategoryCreate:
		ts := e.Timestamp
		s.createdAt, s.deletedAt = &ts, nil
		if err := s.applyPayload(e.Payload); err != nil {
			return err
		}
	case event.CategoryDelete:
		ts := e.Timestamp
		s.deletedAt = &ts
		s.state = stateDeleted
	case event.CategoryUpdate:
		if err := s.applyPayload(e.Payload); err != nil {
			return err
		}
	}

	restart := category == event.CategoryDelete || isNew || s.state != before ||
		(category == event.CategoryCreate && wasDeleted)
	if restart {
		if s.hasStateSince && !e.Timestamp.After(s.stateSince) {
			return errNeedsReplay
		}
		s.stateSince, s.hasStateSince = e.Timestamp, true
	}

	payload, err := json.Marshal(e.Payload)
	if err != nil {
		return fmt.Errorf("marshaling the payload of event %s: %w", e.EventID, err)
	}
	// A batch holding an event older than the row's last_event_at goes to
	// Replay instead of here, so the first event folded onto a row that has
	// none is the earliest one that row will ever see.
	if s.firstEventAt.IsZero() {
		s.firstEventAt = e.Timestamp
	}
	s.platform, s.projectID = e.Platform, e.ProjectID
	s.lastEventType, s.lastEventAt, s.lastPayload = e.EventType, e.Timestamp, payload
	return nil
}

// applyPayload takes over the state, the application and the size the payload
// reports. A member the payload leaves out means the resource kept it, which is
// how timeline reads a payload as well.
func (s *snapshot) applyPayload(p event.PayloadEnvelope) error {
	if p.State != nil {
		s.state = *p.State
	}
	if p.Application != nil {
		s.application = application.Name(*p.Application)
	}
	if p.Size == nil {
		return nil
	}
	size, err := json.Marshal(p.Size)
	if err != nil {
		return fmt.Errorf("marshaling the size: %w", err)
	}
	s.size = size
	return nil
}

// Lock takes the transaction-scoped advisory locks on keys in the order of
// CompareKey, for a caller that reads rows before it folds onto them or that folds
// in more than one call. The locks are reentrant, so Apply pays nothing for a key
// that is held.
func Lock(ctx context.Context, tx pgx.Tx, keys []Key) error {
	q := sqlcgen.New(tx)
	for _, key := range slices.SortedFunc(slices.Values(keys), CompareKey) {
		if err := lock(ctx, q, key); err != nil {
			return err
		}
	}
	return nil
}

// lock takes the transaction-scoped advisory lock on key. It blocks until every
// other transaction folding the same resource has committed or rolled back.
func lock(ctx context.Context, q *sqlcgen.Queries, key Key) error {
	if err := q.LockResource(ctx, sqlcgen.LockResourceParams{
		Column1: key.Cloud,
		Column2: key.ResourceType,
		Column3: key.ResourceID,
	}); err != nil {
		return fmt.Errorf("locking %s: %w", key.id(), err)
	}
	return nil
}

// loadRow reads the projection row of key FOR UPDATE and reports whether there
// is one. A key without a row starts from an empty snapshot, whose size is the
// empty object the NOT NULL column needs and whose application is untagged until
// an event names one.
func loadRow(ctx context.Context, q *sqlcgen.Queries, key Key) (snapshot, bool, error) {
	row, err := q.GetCurrentResourceForUpdate(ctx, sqlcgen.GetCurrentResourceForUpdateParams{
		Cloud:        key.Cloud,
		ResourceType: key.ResourceType,
		ResourceID:   key.ResourceID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return snapshot{size: []byte(emptySize), application: application.Untagged}, false, nil
		}
		return snapshot{}, false, fmt.Errorf("loading the projection row of %s: %w", key.id(), err)
	}

	return snapshot{
		platform:      row.Platform,
		projectID:     row.ProjectID,
		state:         row.State,
		size:          row.Size,
		application:   row.Application,
		firstEventAt:  row.FirstEventAt.Time,
		createdAt:     timePtr(row.CreatedAt),
		deletedAt:     timePtr(row.DeletedAt),
		lastEventType: row.LastEventType,
		lastEventAt:   row.LastEventAt.Time,
		lastPayload:   row.LastPayload,
		stateSince:    row.StateSince.Time,
		hasStateSince: row.StateSince.Valid,
	}, true, nil
}

// upsert writes the folded snapshot as the projection row of key.
func upsert(ctx context.Context, q *sqlcgen.Queries, key Key, s snapshot) error {
	if err := q.UpsertCurrentResource(ctx, sqlcgen.UpsertCurrentResourceParams{
		Cloud:         key.Cloud,
		Platform:      s.platform,
		ResourceType:  key.ResourceType,
		ResourceID:    key.ResourceID,
		ProjectID:     s.projectID,
		State:         s.state,
		Size:          s.size,
		Application:   s.application,
		FirstEventAt:  pgtype.Timestamptz{Time: s.firstEventAt, Valid: true},
		CreatedAt:     timestamptz(s.createdAt),
		DeletedAt:     timestamptz(s.deletedAt),
		LastEventType: s.lastEventType,
		LastEventAt:   pgtype.Timestamptz{Time: s.lastEventAt, Valid: true},
		LastPayload:   s.lastPayload,
		StateSince:    pgtype.Timestamptz{Time: s.stateSince, Valid: s.hasStateSince},
	}); err != nil {
		return fmt.Errorf("writing the projection row of %s: %w", key.id(), err)
	}
	return nil
}

// Decode turns one events row into the stored event the fold works on. A row
// whose payload column is NULL carries the empty envelope, which reports neither
// a state nor a size.
//
// It is exported so that every consumer folding a history reads the rows into
// the fold's input the same way this package does.
func Decode(row sqlcgen.Event) (event.Stored, error) {
	stored := event.Stored{
		Event: event.Event{
			EventID:      row.EventID,
			Timestamp:    row.Timestamp.Time,
			EventType:    row.EventType,
			Platform:     row.Platform,
			Cloud:        row.Cloud,
			ResourceType: row.ResourceType,
			ResourceID:   row.ResourceID,
			ProjectID:    row.ProjectID,
			Source:       event.Source(row.Source),
		},
		ReceivedAt: row.ReceivedAt.Time,
	}
	if len(row.Payload) > 0 {
		if err := json.Unmarshal(row.Payload, &stored.Payload); err != nil {
			return event.Stored{}, fmt.Errorf("decoding the payload of event %s: %w", row.EventID, err)
		}
	}
	return stored, nil
}

// text maps a filter field to the query parameter: an empty field is the absence
// of a filter and becomes NULL, which the query reads as "every value".
func text(s string) pgtype.Text {
	return pgtype.Text{String: s, Valid: s != ""}
}

// timestamptz maps an optional instant to the column value.
func timestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// timePtr maps a nullable column to the optional instant the fold carries.
func timePtr(ts pgtype.Timestamptz) *time.Time {
	if !ts.Valid {
		return nil
	}
	t := ts.Time
	return &t
}
