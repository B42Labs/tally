// Package reconciliation is the loop that keeps the projection honest. It asks
// a platform what it currently holds, diffs that observed reality against the
// projection, and feeds the difference back as ordinary events through the
// ingest pipeline. The difference gets no special path: the synthetic events
// take the same deduplication, storage, and projection route a collector's
// events take, so a resource the sync corrected ends up with the same kind of
// history as one that was never missed.
//
// A platform API that stops answering must read as "no information", never as
// "everything was deleted". An adapter that cannot enumerate a resource type
// says so with an EnumerationError and carries on with its remaining types, and
// the missed-delete pass then runs only over the types that finished without
// one. A type that legitimately holds nothing is still a type that finished, so
// the pass needs the positive set of attempted types rather than the set of
// failures, which is what ResourceTypes reports. An adapter whose platform can
// end a listing early without an error implements AbsenceChecker, and a run then
// books no missed delete of a type whose absences it could not confirm.
//
// A run compares the platform at the instant it looks with the events the
// collector delivered up to then, and the notification of a change the
// platform is still making, or has only just made, may still be on its way. A
// run therefore books no correction for a resource the platform reports as in
// transition, or one that changed inside the settle window before the run: the
// collector books that change, and the next run books the correction if the
// difference is still there. A deferred correction is counted, by why it
// waited, in the run's stats.
//
// A resource the platform reports under another type than the projection holds
// it under moves between the types once: the run ends the row of the one type
// and opens the row of the other at one instant, so no stretch of time is held
// under both and none under neither. The rules an adapter that implements
// Retyper lists are stored for the ingest pipeline, which moves the collector's
// events of such a resource to the type the run booked it under.
//
// A run abandoned by a process crash keeps status='running' in sync_runs
// forever, because nothing is left to rewrite the row. The advisory lock that
// guards the cloud is session-scoped, so the database drops it when the
// connection dies and the next run of that cloud proceeds; the stale row is a
// signal for an operator, not a gate. A sync writes no audit row for its
// corrections by design: sync_runs is the operational record, and the same run
// kept in two places would only drift apart. That is a deliberate deviation
// from the rebuild handler in internal/reporting/httpapi/rebuild.go, which does
// audit, because a rebuild is an operator's manual act on the projection while
// a sync is the service's own schedule. The registry rows a run's project step
// writes are audited all the same, under the actor internal, like every write
// to the registry.
//
// The normative specification is roadmap/01-phase-1-core-platform-openstack.md,
// WP 1.10.
package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/b42labs/tally/internal/reporting/network"
)

// ErrUnknownCloud is what a sync of a cloud the configuration does not name
// returns. An operator who misspells a cloud learns that instead of getting a
// successful run that reconciled nothing.
var ErrUnknownCloud = errors.New("the configuration names no such cloud")

// ErrAlreadyRunning is what a sync of a cloud whose lock another session holds
// returns. Two syncs of one cloud would diff the same projection rows against
// two overlapping observations, so the second one steps aside rather than
// queuing behind the first: the cron job that asked for it comes back anyway.
var ErrAlreadyRunning = errors.New("a sync of this cloud is already running")

// ErrProjectNotFound is what ProjectLister.Project wraps for an id the platform
// does not hold as a project.
var ErrProjectNotFound = errors.New("the cloud holds no such project")

// ErrNotRegistering is what a refresh of one project returns for a cloud whose
// entry does not set register_projects, or whose adapter lists no projects.
var ErrNotRegistering = errors.New("the configuration does not register the projects of this cloud")

// ObservedResource is one resource as the platform reported it. The adapter has
// already normalized it, so State and Size speak Tally's vocabulary and the
// diff can compare the resource against a projection row without knowing which
// platform it came from.
type ObservedResource struct {
	ResourceType string
	ResourceID   string
	ProjectID    string
	State        string // normalized tally state
	Size         map[string]any
	CreatedAt    *time.Time // real creation time if the API exposes it
	DeletedAt    *time.Time // set only for resources reported as deleted
	// Application is the value the resource carries under the metadata key
	// configured for its cloud. Nil means the adapter did not observe it, which
	// never corrects a row, and the empty string means the resource carries no
	// such tag.
	Application *string
	// Transitional reports that the platform is in the middle of changing the
	// resource. The framework books no correction for it in this run.
	Transitional bool
	// ChangedAt is the instant the platform last changed the resource, if the
	// API exposes one. The framework defers a correction of a resource that
	// changed inside the settle window.
	ChangedAt *time.Time
	// Unannounced names the size members of this resource that no platform event
	// carries, which leaves a sync their only source. A correction whose whole
	// difference lies in them is counted as refreshed rather than updated: it is no
	// sign of a lost event. It is nil on a resource whose size the events report.
	Unannounced []string
	// Introduced names the size members of this resource that the platform's
	// events carry, but that the events of an older collector did not, so a
	// projection row built from those lacks them. A correction whose whole
	// difference lies in Unannounced members and in Introduced members the row
	// does not hold is counted as refreshed too: the sync delivers the member for
	// the first time rather than making up for a lost event. An Introduced member
	// the row holds, with another value or without the observation holding it,
	// still differs. It is nil on a resource whose collector always booked every
	// member.
	Introduced []string
	// DailySize reports that the size is a measurement that moves by itself, such
	// as the volume stored in a bucket. The framework books no refresh of such a
	// resource on a UTC day that already holds an event of it, and counts one it
	// leaves out nowhere, so a day has at most one refresh: the first a run sees.
	// Only a refresh is left out, so an adapter that sets DailySize names the
	// measured members in Unannounced. A state or an owner that differs is booked
	// at once, with the size of that instant.
	DailySize bool
	// TypeRule is the rule that moves the platform's events of this resource to
	// its type. It is nil on a resource the events name under the type it is
	// observed as. The run stores it beside the rules the adapter lists, so a
	// resource whose value the platform no longer lists keeps its events.
	TypeRule *TypeRule
}

// Adapter is the platform-specific half of a sync, and the only half. What the
// framework does with an adapter's answer (the diff, the synthetic events, the
// run bookkeeping) is identical for every platform, which is what keeps a new
// provider down to one implementation of this interface.
type Adapter interface {
	// Platform is the platform the adapter speaks for. LoadConfig checks it
	// against each configured cloud, so a cloud cannot be wired to an adapter
	// that observes a different platform.
	Platform() string
	// ResourceTypes is the set of resource types this adapter enumerates under
	// cfg. The missed-delete pass runs only over types in this set that
	// finished without an EnumerationError.
	ResourceTypes(cfg map[string]any) ([]string, error)
	// ListResources streams the full live inventory; it MAY also yield
	// recently deleted resources (DeletedAt set) when the platform exposes
	// them. since bounds only that optional deleted listing, never the live
	// one: the diff treats the live stream as complete. It is the start of the
	// last completed run of the cloud less the settle window, so a deletion the
	// last run deferred is listed again, and nil for a cloud that never
	// completed one.
	//
	// at is the instant the run is at. The framework passes the run-local now
	// it dates everything else by, so at is never zero, and how far back the
	// deleted listing reaches is measured from it rather than from a clock the
	// adapter reads for itself.
	ListResources(ctx context.Context, cfg map[string]any, since *time.Time, at time.Time,
	) iter.Seq2[ObservedResource, error]
}

// SizeValue identifies one value a size member carries on the event path.
type SizeValue struct {
	ResourceType string
	Member       string
	Value        string
}

// SizeNamer is the optional part of an adapter, for a platform whose events
// carry a size member under an id while its listing reports the name. The
// framework detects it with a type assertion, so an adapter that has nothing to
// name implements Adapter alone.
type SizeNamer interface {
	// SizeNames lists every such id of cfg's cloud with the name the listing
	// reports for it. The framework calls it after ListResources finished
	// without ending the run, so the account's scope is already proven.
	SizeNames(ctx context.Context, cfg map[string]any) (map[SizeValue]string, error)
}

// TypeRule says that an event of ResourceType is one of Becomes when its size
// member Member holds Value.
type TypeRule struct {
	ResourceType string
	Member       string
	Value        string
	Becomes      string
}

// Retyper is the optional part of an adapter, for a platform whose listing tells
// two kinds of a resource apart while its events do not. The framework detects
// it with a type assertion, the way it detects SizeNamer.
type Retyper interface {
	// TypeRules lists every rule of cfg's cloud. The framework calls it after
	// ListResources finished without ending the run, so the account's scope is
	// already proven. No rule and no error is an answer: the stored rules of the
	// cloud are deleted for it, but for the ones an observed resource carries as
	// its TypeRule. Where none does either, the rules leading to a type stay until
	// no resource is live under it.
	TypeRules(ctx context.Context, cfg map[string]any) ([]TypeRule, error)
}

// AbsenceChecker is the optional part of an adapter, for a platform whose
// listing can end early and still read as complete. The framework detects it
// with a type assertion, the way it detects SizeNamer.
type AbsenceChecker interface {
	// CheckAbsent asks cfg's cloud for each of ids, the resources of
	// resourceType the projection holds live and ListResources did not name, in
	// ascending order. Nil says that the platform holds none of them. An error
	// says that it still holds one, or that it could not be asked, and the run
	// then books no missed delete of resourceType and does not finish clean.
	//
	// The framework calls it once per type the run reached the end of, after
	// the listing, and not at all for a type that misses nothing. The
	// corrections of every type are booked after it, so an implementation leaves
	// them a part of the time ctx has.
	CheckAbsent(ctx context.Context, cfg map[string]any, resourceType string, ids []string) error
}

// ObservedProject is one project as the platform's identity service reports it.
type ObservedProject struct {
	ExternalID string         // the project as the platform names it
	Name       string         // what the platform calls it
	Facts      map[string]any // stored under the member ProjectFactsMember names
}

// ProjectLister is the optional part of an adapter that reads the projects of
// its platform, which is what a cloud whose entry sets register_projects
// registers. The framework detects it with a type assertion, the way it detects
// SizeNamer.
type ProjectLister interface {
	// ProjectFactsMember is the metadata member of a registry row the facts of
	// an observed project are stored under.
	ProjectFactsMember() string
	// ListProjects lists every project of cfg's cloud.
	ListProjects(ctx context.Context, cfg map[string]any) ([]ObservedProject, error)
	// Project reads one project of cfg's cloud. It returns an error wrapping
	// ErrProjectNotFound for an id the platform does not hold as a project.
	Project(ctx context.Context, cfg map[string]any, externalID string) (ObservedProject, error)
}

// NetworkLister is the optional part of an adapter that lists the floating IPs
// and routers of its platform with the instances behind each, which is what a
// cloud whose entry sets observe_network stores. The framework detects it with
// a type assertion, the way it detects SizeNamer.
type NetworkLister interface {
	// ListNetwork lists every floating IP and router of cfg's cloud. The
	// framework calls it as the last step of a run, once the corrections are
	// stored, so the account's scope is already proven.
	ListNetwork(ctx context.Context, cfg map[string]any) ([]network.Resource, error)
}

// EnumerationError reports that one resource type could not be fully
// enumerated. An adapter yields it through the error side of the stream and
// continues with its remaining types; any other error aborts the run.
type EnumerationError struct {
	ResourceType string
	Err          error
}

// Error names the resource type that stayed incomplete, because that is what
// decides which rows the run leaves alone.
func (e *EnumerationError) Error() string {
	return fmt.Sprintf("enumerating %s: %v", e.ResourceType, e.Err)
}

// Unwrap exposes the platform's own error, so a caller can still match it with
// errors.Is or errors.As.
func (e *EnumerationError) Unwrap() error {
	return e.Err
}
