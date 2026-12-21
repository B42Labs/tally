// Package ingest is the batch pipeline every event reaches the reporting
// database through. It decodes an item, validates it, checks it against the
// scope its credential may report for, moves a collector's event to the
// resource type a sync stored a rule for, puts a stored name in place of a size
// value a sync named, checks its size against the registered schema, stores
// it, and folds what it stored into the projection. All of that runs in the
// caller's transaction, so a batch lands whole or not at all.
//
// A refused item does not fail the batch. Schema and size violations are
// dead-lettered into rejected_events and reported per item, which is what lets
// a collector drop the batch from its buffer once the call returns. A scope
// violation is a security event rather than schema drift, so it leaves an audit
// row and no dead-letter row (decision D5).
//
// The source a stored event reports is the one the caller passes, never the one
// the item claims: a collector cannot mark its events as reconciliation output.
// That is also what lets reconciliation reuse this pipeline, by calling Ingest
// with event.SourceReconciliation and no scope.
//
// The events of a batch are inserted in sorted order, and the resource keys
// they belong to are folded in sorted order too, so two batches that overlap
// take the row locks of the events they share and the advisory locks of the
// resources they share in the same order. Without that, two concurrent batches
// naming the same two events or the same two resources in opposite orders
// deadlock (SQLSTATE 40P01) and Postgres kills one of them. A collector's batch
// takes the shared lock on the type moves of its cloud before any of these, which
// keeps a sync from moving a resource the batch already placed.
//
// The normative specification is roadmap/01-phase-1-core-platform-openstack.md,
// WP 1.6.
package ingest

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/reporting/audit"
	"github.com/b42labs/tally/internal/reporting/auth"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/projection"
	"github.com/b42labs/tally/internal/reporting/registry"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// reasonScope is what a scope violation is reported as. It carries no detail:
// which platform and cloud the credential may report for is not something the
// answer to a rejected batch has to spell out.
const reasonScope = "scope"

// The audit row a scope violation leaves. The action names the events table and
// the verb, which is the form every action in the log takes.
const (
	auditObjectType      = "events"
	actionScopeViolation = auditObjectType + ".scope_violation"
)

// sizeAsReported is the provider member under which a resolved event records
// the value each replaced size member arrived with. The pipeline owns it: an
// item that brings one of its own and is resolved carries the pipeline's value
// instead.
const sizeAsReported = "size_as_reported"

// resourceTypeAsReported is the provider member under which a re-typed event
// records the resource type it arrived under. The pipeline owns it the way it
// owns sizeAsReported.
const resourceTypeAsReported = "resource_type_as_reported"

// stateDeleted is the state the projection row of a deleted resource holds.
const stateDeleted = "deleted"

// sizeType is the size member a re-typed event names its type under, which is
// what a price per type is selected by.
const sizeType = "type"

// pairKey is one (cloud, resource_type) pair whose stored rows a batch has
// loaded.
type pairKey struct {
	cloud        string
	resourceType string
}

// batchState is what screening one batch keeps from item to item. The rows of
// every pair the batch met are loaded once per pair: a batch is one cloud's
// events as a rule, so most batches send one query per table.
type batchState struct {
	// items is the batch as it was submitted.
	items []json.RawMessage
	// source is what the stored rows report, and scope is the pair the items are
	// checked against, nil for a caller that reports for every cloud.
	source event.Source
	scope  *Scope

	sizeNames map[pairKey][]sqlcgen.ListSizeNamesRow
	typeRules map[pairKey][]sqlcgen.ListTypeRulesRow
	// held is what the projection holds of the resources the batch names, for
	// every pair with a type rule and by resource id.
	held map[pairKey]map[string]heldResource
	// retyped is the resource type a resource's events were moved to in this
	// batch, where remember kept it. The type in the key is the one the
	// resource's events arrive under. The projection holds none of the batch's
	// own events until the batch is folded.
	retyped map[projection.Key]string
}

// heldResource is what the projection holds of one resource id whose events
// arrive under a type with rules.
type heldResource struct {
	// live says that the resource is alive under the type its events arrive under.
	live bool
	// becomes is the type a rule leads to that the resource is alive under, empty
	// for a resource alive under none.
	becomes string
	// ended is the last life the resource had under each type it was deleted
	// under.
	ended map[string]endedLife
}

// endedLife is the time a resource was held under one type. createdAt is nil for
// a history that lost its create.
type endedLife struct {
	createdAt *time.Time
	deletedAt time.Time
}

// endedUnder reports whether ts lies inside the life the resource had under
// resourceType, before its end. An event of that instant belongs to that life,
// whatever the resource became since.
func (h heldResource) endedUnder(resourceType string, ts time.Time) bool {
	life, ended := h.ended[resourceType]
	return ended && ts.Before(life.deletedAt) &&
		(life.createdAt == nil || !ts.Before(*life.createdAt))
}

// Scope is the platform and cloud an ingest credential may report for. A nil
// *Scope skips the check, which is how reconciliation ingests events for every
// cloud it syncs.
type Scope struct {
	Platform string
	Cloud    string
}

// Rejected names one refused item and why. Index is the item's position in the
// submitted batch, so a collector can map the reason back to what it sent even
// when the item carried no readable event id.
type Rejected struct {
	Index   int
	EventID string
	Reason  string
}

// Outcome is what one batch did: how many events it stored, how many the
// database already held, and which items it refused.
type Outcome struct {
	Accepted   int
	Duplicates int
	Rejected   []Rejected
}

// Hook runs once per newly stored event, after the batch was folded into the
// projection and inside the ingest transaction. An error it returns fails the
// whole batch, so what a hook writes lands together with the events it saw or
// not at all.
//
// A hook sees reconciliation-sourced events as well as collected ones, so a
// hook that is only about what a collector reported filters on e.Source.
type Hook interface {
	OnEvent(ctx context.Context, e event.Stored) error
}

// Pipeline ingests batches. Its zero value is not usable; New builds one. It is
// safe for concurrent use.
type Pipeline struct {
	registry          *registry.Registry
	requireSizeSchema bool
	hook              Hook
	metrics           *metrics.Metrics
}

// New returns a Pipeline that validates sizes through reg. requireSizeSchema is
// what an unregistered (platform, resource_type) means: false accepts the event
// unvalidated, so onboarding a resource type is not blocked on registering its
// schema first, and true refuses it, which is what a production deployment runs
// (decision D9).
//
// hook is called over the events a batch stores. A nil hook calls nothing,
// which is what Phase 1 ingests with.
//
// m counts what the batches did. A nil m records nothing.
func New(reg *registry.Registry, requireSizeSchema bool, hook Hook, m *metrics.Metrics) *Pipeline {
	return &Pipeline{registry: reg, requireSizeSchema: requireSizeSchema, hook: hook, metrics: m}
}

// Ingest runs the per-item pipeline over items, stores what survives it, and
// folds the stored events into the projection, all through tx. source is what
// the stored rows report regardless of what the items claim, and scope is the
// pair the items are checked against, nil for a caller that reports for every
// cloud.
//
// An error means the batch did not happen and the caller rolls tx back. What a
// single item does wrong is in the Outcome instead: a batch of nothing but
// refused items still commits, carrying the dead-letter and audit rows they
// left behind. An empty batch touches the database not at all.
func (p *Pipeline) Ingest(ctx context.Context, tx pgx.Tx, items []json.RawMessage, source event.Source, scope *Scope) (Outcome, error) {
	var out Outcome
	if len(items) == 0 {
		return out, nil
	}

	q := sqlcgen.New(tx)
	// What the counters at the success return are moved by. The batch collects
	// them as it runs, because the labels of an item are not readable from the
	// Outcome: a refusal carries no cloud, and a duplicate carries nothing at all.
	var (
		refusals         []refusal
		duplicateClouds  []string
		unvalidatedSizes []unvalidatedSize
	)
	// The cloud a refusal is counted under is the one the caller authenticated
	// for, never the one the refused item names. A refused item passed no
	// validation at all, so what it claims is bounded in neither length nor
	// number of distinct values, and every distinct value would be a child the
	// counter keeps for the life of the process.
	refusedCloud := ""
	if scope != nil {
		refusedCloud = scope.Cloud
	}

	batch := batchState{
		items:     items,
		source:    source,
		scope:     scope,
		sizeNames: map[pairKey][]sqlcgen.ListSizeNamesRow{},
		typeRules: map[pairKey][]sqlcgen.ListTypeRulesRow{},
		held:      map[pairKey]map[string]heldResource{},
		retyped:   map[projection.Key]string{},
	}

	screened := make([]event.Event, 0, len(items))
	for i, raw := range items {
		e, reason, unvalidated, err := p.screen(ctx, q, raw, &batch)
		if err != nil {
			return Outcome{}, err
		}
		if reason != "" {
			out.Rejected = append(out.Rejected, Rejected{Index: i, EventID: e.EventID, Reason: reason})
			refusals = append(refusals, refusal{cloud: refusedCloud, reason: reason})
			continue
		}
		if unvalidated {
			// Recorded as the item is screened rather than after its insert: an
			// item the database already holds passed its size through unvalidated
			// all the same.
			unvalidatedSizes = append(unvalidatedSizes, unvalidatedSize{platform: e.Platform, resourceType: e.ResourceType})
		}

		// Where an event came from is the caller's to state: what the body claims
		// never decides what the row says.
		e.Source = source
		screened = append(screened, e)
	}
	// Two batches that overlap must not insert the events they share in opposite
	// orders: the second inserter waits on the first transaction's row, so the
	// two would wait on each other.
	slices.SortFunc(screened, compareEvent)

	grouped := map[projection.Key][]event.Stored{}
	// What the hook is called over: the events this batch stored, in the order
	// they were inserted in. A duplicate is not one of them, and neither is a
	// refused item.
	var newlyStored []event.Stored
	for _, e := range screened {
		stored, inserted, err := insert(ctx, q, e)
		if err != nil {
			return Outcome{}, err
		}
		if !inserted {
			out.Duplicates++
			duplicateClouds = append(duplicateClouds, e.Cloud)
			continue
		}
		out.Accepted++
		newlyStored = append(newlyStored, stored)

		key := projection.Key{Cloud: e.Cloud, ResourceType: e.ResourceType, ResourceID: e.ResourceID}
		grouped[key] = append(grouped[key], stored)
	}

	for _, key := range slices.SortedFunc(maps.Keys(grouped), projection.CompareKey) {
		if err := projection.Apply(ctx, tx, key, grouped[key], p.metrics); err != nil {
			return Outcome{}, fmt.Errorf("folding the batch into the projection: %w", err)
		}
	}

	if p.hook != nil {
		for _, e := range newlyStored {
			if err := p.hook.OnEvent(ctx, e); err != nil {
				return Outcome{}, fmt.Errorf("running the post-ingest hook for event %s: %w", e.EventID, err)
			}
		}
	}

	// The batch counts here and nowhere else. A counter cannot be rolled back
	// with the transaction, and every return above is an error the caller rolls
	// tx back on, so a batch that fails counts nothing at all.
	for _, e := range newlyStored {
		p.metrics.EventIngested(e.Platform, e.Cloud, e.ResourceType, e.EventType, string(e.Source))
	}
	for _, cloud := range duplicateClouds {
		p.metrics.EventDeduplicated(cloud)
	}
	for _, r := range refusals {
		p.metrics.EventRejected(r.cloud, r.reason)
	}
	for _, u := range unvalidatedSizes {
		p.metrics.SizeUnvalidated(u.platform, u.resourceType)
	}
	return out, nil
}

// refusal is one refused item as the counters label it: the cloud the caller
// authenticated for, empty for a caller that reports for every cloud, and the
// reason the item was refused, in full. Reducing the reason to the check that
// refused the item is the metrics package's job.
type refusal struct {
	cloud  string
	reason string
}

// unvalidatedSize is one stored event as the size counter labels it. Only the
// two labels are kept: holding the whole event would keep a copy of every item
// of a batch whose types are unregistered, which in the default lax mode is
// every item a collector sends.
type unvalidatedSize struct {
	platform     string
	resourceType string
}

// screen runs the checks one item passes before it is stored: decode and
// validate, scope, size. Between the scope and the size it resolves the resource
// type and then the size names, so what the schema of the resolved type
// validates is the size that is stored and folded.
// It returns the event the item carries, the reason it was refused, which is
// empty for an item that survives, and whether its size was taken without a
// schema validating it.
//
// Refusing an item is not an error. What the refusal leaves behind, a
// dead-letter row or an audit row, is written here, and the error return is for
// what takes the whole batch down. A refused item is dead-lettered as it
// arrived, not as it was resolved.
func (p *Pipeline) screen(ctx context.Context, q *sqlcgen.Queries, raw json.RawMessage, batch *batchState,
) (event.Event, string, bool, error) {
	var e event.Event
	if carriesNUL(raw) {
		// The item never reaches the decoder: a NUL is refused here rather than
		// at the database, where it would take the whole batch down instead of
		// the one item carrying it.
		e.EventID = probeEventID(raw)
		return e, reasonNUL, false, deadLetter(ctx, q, reasonNUL, raw)
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		// Nothing decoded, so the only event id there is to report is whatever the
		// item spells at the top level.
		e.EventID = probeEventID(raw)
		reason := fmt.Sprintf("schema: %s", err)
		return e, reason, false, deadLetter(ctx, q, reason, raw)
	}
	if err := e.Validate(); err != nil {
		reason := fmt.Sprintf("schema: %s", err)
		return e, reason, false, deadLetter(ctx, q, reason, raw)
	}

	if scope := batch.scope; scope != nil && (e.Platform != scope.Platform || e.Cloud != scope.Cloud) {
		return e, reasonScope, false, auditScopeViolation(ctx, q, *scope, e)
	}

	reported := projection.Key{Cloud: e.Cloud, ResourceType: e.ResourceType, ResourceID: e.ResourceID}
	if err := resolveResourceType(ctx, q, batch, &e); err != nil {
		return e, "", false, err
	}

	// An event without a size reports that the size did not change, so there is
	// nothing to validate.
	if e.Payload.Size == nil {
		batch.remember(reported, e)
		return e, "", false, nil
	}
	if err := resolveSizeNames(ctx, q, batch.sizeNames, &e); err != nil {
		return e, "", false, err
	}
	reason, unvalidated, err := p.checkSize(ctx, q, e)
	if err != nil {
		return e, "", false, err
	}
	if reason == "" {
		batch.remember(reported, e)
		return e, "", unvalidated, nil
	}
	return e, reason, false, deadLetter(ctx, q, reason, raw)
}

// remember keeps the resource type an event was moved to for the events of the
// same resource that follow it in the batch. Only an event that passed its
// checks is remembered: a refused create stores no resource, so the power-off
// behind it has none to belong to. An event dated before the end of the life the
// resource had under that type is not remembered either: it says nothing about
// where the resource is after that end.
func (b *batchState) remember(reported projection.Key, e event.Event) {
	if e.ResourceType == reported.ResourceType {
		return
	}
	held := b.held[pairKey{cloud: reported.Cloud, resourceType: reported.ResourceType}][reported.ResourceID]
	if life, ended := held.ended[e.ResourceType]; ended && e.Timestamp.Before(life.deletedAt) {
		return
	}
	b.retyped[reported] = e.ResourceType
}

// resolveResourceType moves a collector's event to the resource type the stored
// rules of its cloud name for it, and records under
// provider.resource_type_as_reported the type it arrived under.
//
// A rule matches by size where the member it names holds its value as a string,
// and the first match in the stored order wins. An event no rule matches so
// follows its resource: it takes the type the resource is already known under,
// in the batch or alive in the projection, or the type of the ended life it is
// dated inside. That is what moves a delete or a power-off, which carry no size, a
// power-off that arrives after the delete, and a sized event of a resource whose
// value the platform no longer publishes. A size the event carries gets its type
// from the member the rule names.
//
// An event dated before a sync moved its resource stays under the type it arrived
// under, which is the one that held the resource then. So does an event of a
// resource that is alive under that type and that no rule's type held at the
// event's instant, whatever its size names: moving the resource is left to the
// sync, which ends the one row where it opens the other. Either event, moved,
// would open the other type's history at its own instant, and the time up to the
// move would be billed under both.
//
// An event of any other source is left alone. A reconciliation run observed the
// resource under its type, and re-typing the delete it corrects a resource with
// would hit the resource it just created.
func resolveResourceType(ctx context.Context, q *sqlcgen.Queries, batch *batchState, e *event.Event) error {
	if batch.source != event.SourceCollector {
		return nil
	}

	key := pairKey{cloud: e.Cloud, resourceType: e.ResourceType}
	rules, loaded := batch.typeRules[key]
	if !loaded {
		// A sync that moved a resource between this read and the fold would leave
		// the resource's event behind the end of the row the sync closed.
		if err := q.LockTypeMovesShared(ctx, e.Cloud); err != nil {
			return fmt.Errorf("locking the type moves of %s: %w", e.Cloud, err)
		}
		var err error
		rules, err = q.ListTypeRules(ctx, sqlcgen.ListTypeRulesParams{
			Cloud: e.Cloud, ResourceType: e.ResourceType,
		})
		if err != nil {
			return fmt.Errorf("loading the type rules of (%s, %s): %w", e.Cloud, e.ResourceType, err)
		}
		batch.typeRules[key] = rules
	}
	if len(rules) == 0 {
		return nil
	}

	reported := projection.Key{Cloud: e.Cloud, ResourceType: e.ResourceType, ResourceID: e.ResourceID}
	held, err := batch.heldResource(ctx, q, rules, reported)
	if err != nil {
		return err
	}
	if held.endedUnder(e.ResourceType, e.Timestamp) {
		return nil
	}

	// The projection holds none of the batch's own events, so the type an earlier
	// one of them was moved to comes first.
	known := cmp.Or(batch.retyped[reported], held.becomes)
	followed := slices.IndexFunc(rules, func(rule sqlcgen.ListTypeRulesRow) bool {
		return rule.Becomes == known || held.endedUnder(rule.Becomes, e.Timestamp)
	})
	if held.live && followed < 0 {
		return nil
	}

	matched := slices.IndexFunc(rules, func(rule sqlcgen.ListTypeRulesRow) bool {
		value, ok := e.Payload.Size[rule.Member].(string)
		return ok && value == rule.Value
	})
	if matched < 0 {
		matched = followed
	}
	if matched < 0 {
		return nil
	}

	rule := rules[matched]
	if value, ok := e.Payload.Size[rule.Member].(string); ok {
		e.Payload.Size[sizeType] = value
	}
	if e.Payload.Provider == nil {
		e.Payload.Provider = map[string]any{}
	}
	e.Payload.Provider[resourceTypeAsReported] = e.ResourceType
	e.ResourceType = rule.Becomes
	return nil
}

// heldResource is what the projection holds of the resource reported names, under
// the type its events arrive under and under the types rules lead to. The rows of
// every resource the batch names under that pair are read with the first one, so a
// batch sends one query per pair with rules.
func (b *batchState) heldResource(ctx context.Context, q *sqlcgen.Queries,
	rules []sqlcgen.ListTypeRulesRow, reported projection.Key,
) (heldResource, error) {
	key := pairKey{cloud: reported.Cloud, resourceType: reported.ResourceType}
	if held, loaded := b.held[key]; loaded {
		return held[reported.ResourceID], nil
	}

	types := []string{reported.ResourceType}
	for _, rule := range rules {
		types = append(types, rule.Becomes)
	}
	slices.Sort(types)
	rows, err := q.ListResourceLives(ctx, sqlcgen.ListResourceLivesParams{
		Cloud: reported.Cloud, ResourceTypes: slices.Compact(types), ResourceIds: b.resourceIDs(key),
	})
	if err != nil {
		return heldResource{}, fmt.Errorf("looking up the resource types %s lives under: %w", reported.ResourceID, err)
	}

	held := make(map[string]heldResource, len(rows))
	for _, row := range rows {
		resource := held[row.ResourceID]
		if row.State != stateDeleted {
			if row.ResourceType == reported.ResourceType {
				resource.live = true
			} else if resource.becomes == "" {
				resource.becomes = row.ResourceType
			}
		}
		if row.DeletedAt.Valid {
			life := endedLife{deletedAt: row.DeletedAt.Time}
			if row.CreatedAt.Valid {
				life.createdAt = &row.CreatedAt.Time
			}
			if resource.ended == nil {
				resource.ended = map[string]endedLife{}
			}
			resource.ended[row.ResourceType] = life
		}
		held[row.ResourceID] = resource
	}
	b.held[key] = held
	return held[reported.ResourceID], nil
}

// resourceIDs is every resource id the items of the batch name under key. An item
// that carries a NUL or does not decode is refused by screen and is left out here.
func (b *batchState) resourceIDs(key pairKey) []string {
	ids := make([]string, 0, len(b.items))
	for _, raw := range b.items {
		var item struct {
			Cloud        string `json:"cloud"`
			ResourceType string `json:"resource_type"`
			ResourceID   string `json:"resource_id"`
		}
		if carriesNUL(raw) || json.Unmarshal(raw, &item) != nil {
			continue
		}
		if item.Cloud == key.cloud && item.ResourceType == key.resourceType {
			ids = append(ids, item.ResourceID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// resolveSizeNames puts the stored name in place of every size member whose
// value a sync stored a name for, and records under provider.size_as_reported
// the value each replaced member arrived with. The rows of the event's (cloud,
// resource_type) are read once per batch and kept in names.
//
// The rows alone decide, whatever platform or source the event names. A member
// that is absent, is not a string, or matches no row stays as it is, and so
// does every member of an event whose pair has no rows. A member is replaced at
// most once, so a name that is also another row's value is not resolved again.
func resolveSizeNames(ctx context.Context, q *sqlcgen.Queries,
	names map[pairKey][]sqlcgen.ListSizeNamesRow, e *event.Event,
) error {
	key := pairKey{cloud: e.Cloud, resourceType: e.ResourceType}
	rows, loaded := names[key]
	if !loaded {
		var err error
		rows, err = q.ListSizeNames(ctx, sqlcgen.ListSizeNamesParams{
			Cloud: e.Cloud, ResourceType: e.ResourceType,
		})
		if err != nil {
			return fmt.Errorf("loading the size names of (%s, %s): %w", e.Cloud, e.ResourceType, err)
		}
		names[key] = rows
	}

	reported := map[string]any{}
	for _, row := range rows {
		if _, replaced := reported[row.Member]; replaced {
			continue
		}
		if value, ok := e.Payload.Size[row.Member].(string); ok && value == row.Value {
			reported[row.Member] = value
			e.Payload.Size[row.Member] = row.Name
		}
	}
	if len(reported) == 0 {
		return nil
	}
	if e.Payload.Provider == nil {
		e.Payload.Provider = map[string]any{}
	}
	e.Payload.Provider[sizeAsReported] = reported
	return nil
}

// checkSize validates the event's size object against the schema registered for
// its (platform, resource_type) and returns the reason to refuse the event,
// empty when there is none, together with whether the size was taken without a
// schema validating it. An unregistered pair is refused in strict mode and
// taken unvalidated in lax mode.
func (p *Pipeline) checkSize(ctx context.Context, q *sqlcgen.Queries, e event.Event) (string, bool, error) {
	schema, registered, err := p.registry.Validator(ctx, q, e.Platform, e.ResourceType)
	if err != nil {
		return "", false, fmt.Errorf("validating the size of event %s: %w", e.EventID, err)
	}
	if !registered {
		if !p.requireSizeSchema {
			return "", true, nil
		}
		return fmt.Sprintf("size_schema: no schema registered for (%s, %s)", e.Platform, e.ResourceType), false, nil
	}

	size, err := instance(e.Payload.Size)
	if err != nil {
		return "", false, fmt.Errorf("reading the size of event %s: %w", e.EventID, err)
	}
	if err := schema.Validate(size); err != nil {
		return fmt.Sprintf("size_schema: %s", err), false, nil
	}
	return "", false, nil
}

// insert stores e and pairs it with the received_at the database assigned. The
// second result reports whether the row is new: the insert does nothing when
// (event_id, timestamp) is already stored, which is what makes a replayed batch
// a batch of duplicates rather than a failure.
func insert(ctx context.Context, q *sqlcgen.Queries, e event.Event) (event.Stored, bool, error) {
	payload, err := json.Marshal(e.Payload)
	if err != nil {
		return event.Stored{}, false, fmt.Errorf("marshaling the payload of event %s: %w", e.EventID, err)
	}

	receivedAt, err := q.InsertEvent(ctx, sqlcgen.InsertEventParams{
		EventID:      e.EventID,
		Timestamp:    pgtype.Timestamptz{Time: e.Timestamp, Valid: true},
		EventType:    e.EventType,
		Platform:     e.Platform,
		Cloud:        e.Cloud,
		ResourceType: e.ResourceType,
		ResourceID:   e.ResourceID,
		ProjectID:    e.ProjectID,
		Source:       string(e.Source),
		Payload:      payload,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return event.Stored{}, false, nil
		}
		return event.Stored{}, false, fmt.Errorf("inserting event %s: %w", e.EventID, err)
	}
	return event.Stored{Event: e, ReceivedAt: receivedAt.Time}, true, nil
}

// deadLetter keeps the refused item together with the reason it was refused, so
// an operator can see what was dropped after the collector stopped holding on
// to it. The item is stored as it arrived, as far as the column can hold it.
func deadLetter(ctx context.Context, q *sqlcgen.Queries, reason string, raw json.RawMessage) error {
	if err := q.InsertRejectedEvent(ctx, sqlcgen.InsertRejectedEventParams{
		Reason: reason,
		Raw:    storable(raw),
	}); err != nil {
		return fmt.Errorf("dead-lettering a refused item: %w", err)
	}
	return nil
}

// maxDeadLetterBytes is how much of a refused item is kept. Past it the reason
// is what an operator works from: nothing rate-limits how much a credential may
// have refused, and rejected_events is a plain table on the volume the events
// themselves live on.
const maxDeadLetterBytes = 64 << 10

// storable is what the jsonb column can hold of a refused item. An item that is
// too large, that carries a NUL, or that is not a JSON document at all is
// replaced by a note naming its size, because a dead-letter row the database
// refuses fails the batch that the dead letter exists to keep alive.
func storable(raw json.RawMessage) json.RawMessage {
	if len(raw) <= maxDeadLetterBytes && !carriesNUL(raw) && json.Valid(raw) {
		return raw
	}
	return json.RawMessage(fmt.Sprintf(`{"not_stored":{"bytes":%d}}`, len(raw)))
}

// reasonNUL is what an item carrying a NUL character is refused with.
const reasonNUL = "schema: the item carries a NUL character, which cannot be stored"

// nulEscape is how a NUL reaches this pipeline: JSON has to escape control
// characters, and encoding/json decodes the escape into a real NUL without
// complaint. PostgreSQL holds one in neither a text column nor a jsonb
// document.
const nulEscape = `u0000`

// carriesNUL reports whether the item spells a NUL character anywhere. An odd
// number of backslashes in front of the escape is what makes it one rather than
// the literal six characters, and a raw NUL byte is one as well: it is not
// valid JSON, but it still reaches the dead-letter insert.
func carriesNUL(raw json.RawMessage) bool {
	if bytes.IndexByte(raw, 0) >= 0 {
		return true
	}
	for i := 0; ; {
		found := bytes.Index(raw[i:], []byte(nulEscape))
		if found < 0 {
			return false
		}
		at := i + found
		backslashes := 0
		for b := at - 1; b >= 0 && raw[b] == '\\'; b-- {
			backslashes++
		}
		if backslashes%2 == 1 {
			return true
		}
		i = at + len(nulEscape)
	}
}

// auditScopeViolation records that a credential reported an event for a
// platform or cloud it may not report for. The row names both sides, because
// the item itself is not kept anywhere (decision D5).
func auditScopeViolation(ctx context.Context, q *sqlcgen.Queries, scope Scope, e event.Event) error {
	actor := audit.ActorInternal
	if principal, ok := auth.IngestFromContext(ctx); ok {
		actor = principal.CredentialID.String()
	}

	if err := audit.Log(ctx, q, audit.Entry{
		Actor:      actor,
		Action:     actionScopeViolation,
		ObjectType: auditObjectType,
		ObjectID:   e.EventID,
		Details: map[string]any{
			"credential_platform": scope.Platform,
			"credential_cloud":    scope.Cloud,
			"event_platform":      e.Platform,
			"event_cloud":         e.Cloud,
		},
	}); err != nil {
		return fmt.Errorf("auditing the scope violation of event %s: %w", e.EventID, err)
	}
	return nil
}

// instance renders a size object the way the validator takes it. jsonschema
// works on documents its own UnmarshalJSON decoded, which reads numbers as
// json.Number, so a size reporting "vcpus": 4 meets an integer keyword as the
// integer it was written as rather than as a float64.
func instance(size map[string]any) (any, error) {
	raw, err := json.Marshal(size)
	if err != nil {
		return nil, fmt.Errorf("marshaling the size: %w", err)
	}
	return jsonschema.UnmarshalJSON(bytes.NewReader(raw))
}

// probeEventID reads the event id out of an item that did not decode, so the
// per-item outcome can still name what the collector sent. An item that spells
// none is reported without one.
func probeEventID(raw json.RawMessage) string {
	var probe struct {
		EventID string `json:"event_id"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return ""
	}
	return probe.EventID
}

// compareEvent orders two events by the key the events table is unique over,
// which is the order the rows of one batch are inserted in.
func compareEvent(a, b event.Event) int {
	return cmp.Or(
		strings.Compare(a.EventID, b.EventID),
		a.Timestamp.Compare(b.Timestamp),
	)
}
