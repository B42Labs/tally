package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/engine/export"
	"github.com/b42labs/tally/internal/engine/source"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// rollupRefusedDetail answers a rollup export.BuildRollup refuses with
// export.ErrRollupRefused: a group whose members were billed in two currencies,
// or a target that owns resources of its own. The engine's message names which,
// and goes to the log.
const rollupRefusedDetail = "the registry relates the projects of this run in a way no rollup sums"

// GetRunRollup answers what a run billed under the virtual projects of one
// relation type. It is the one read over both databases: the statement totals
// come from the engine database, and the projects and relations they are grouped
// by from the registry, read when the request runs. That is the rule
// export.LoadRollup follows, and the reason two answers for one finalized run
// can differ where a relation was created or closed retroactively in between.
func (s *server) GetRunRollup(w http.ResponseWriter, r *http.Request, runID RunID, params GetRunRollupParams) {
	if !s.servesRatedCost(w) {
		return
	}
	ctx := r.Context()
	relationType := string(params.RelationType)

	run, err := s.costs.StatementTotals(ctx, runID)
	if err != nil {
		writeCostError(ctx, w, "reading the statement totals of a run", err)
		return
	}

	projects, relations, known, err := s.rollupRegistry(ctx, run, relationType, params.TargetId)
	if err != nil {
		writeInternal(ctx, w, "reading the registry of a rollup", err, ratedCostDetail)
		return
	}
	if !known {
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound, "Not found", unknownProjectDetail)
		return
	}

	rollup, err := export.BuildRollup(run, relationType, projects, relations)
	if errors.Is(err, export.ErrRollupRefused) {
		Logger(ctx).Warn("refusing a rollup", "run", runID, "relation_type", relationType, "error", err)
		problem.Write(w, http.StatusUnprocessableEntity, problem.TypeRollupRefused,
			"Rollup refused", rollupRefusedDetail)
		return
	}
	if err != nil {
		writeInternal(ctx, w, "building the rollup of a run", err, ratedCostDetail)
		return
	}

	groups := make([]RollupGroup, len(rollup.Groups))
	for i, group := range rollup.Groups {
		members := make([]RollupMember, len(group.Members))
		for j, member := range group.Members {
			members[j] = RollupMember{
				Cloud:     member.Cloud,
				ProjectId: member.ProjectID,
				Total:     money.NewAmount(member.Total),
				Currency:  member.Currency,
			}
		}
		groups[i] = RollupGroup{
			Cloud:     group.Cloud,
			ProjectId: group.ProjectID,
			Platform:  RollupGroupPlatform(group.Platform),
			Members:   members,
			Total:     money.NewAmount(group.Total),
			Currency:  group.Currency,
		}
	}
	writeJSON(w, Rollup{RelationType: RollupRelationType(rollup.RelationType), Groups: groups})
}

// rollupRegistry reads what a rollup groups a run by: the registry whole, and
// the relations of one type whose validity overlaps the run's period, the
// predicates of the engine's own two queries. Both come from one REPEATABLE
// READ, read-only transaction, so a relation and the projects it names belong
// to one instant.
//
// With a target, known reports whether the registry holds it, and only the
// relations that reach it are kept, so a group the request did not ask for
// neither appears nor refuses the answer.
func (s *server) rollupRegistry(ctx context.Context, run export.Run, relationType string, target *uuid.UUID) (
	projects []source.Project, relations []source.Relation, known bool, err error,
) {
	tx, err := s.store.Pool().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, nil, false, fmt.Errorf("opening the registry snapshot: %w", err)
	}
	// A failed rollback of a read-only transaction changes nothing, so its
	// error is dropped. The context is one no cancellation reaches, so a request
	// that ends early still returns the connection clean.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := sqlcgen.New(tx)

	if target != nil {
		if _, err := q.GetProject(ctx, *target); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, false, nil
			}
			return nil, nil, false, fmt.Errorf("reading the target %s: %w", *target, err)
		}
	}

	projectRows, err := q.ListRegistryProjects(ctx)
	if err != nil {
		return nil, nil, false, fmt.Errorf("listing the projects: %w", err)
	}
	projects = make([]source.Project, len(projectRows))
	for i, row := range projectRows {
		projects[i] = source.Project{
			ID:         row.ID,
			Platform:   row.Platform,
			Cloud:      row.Cloud,
			ExternalID: row.ExternalID,
		}
	}

	relationRows, err := q.ListRelationsOverlapping(ctx, sqlcgen.ListRelationsOverlappingParams{
		RelationType: relationType,
		PeriodFrom:   pgtype.Timestamptz{Time: run.PeriodFrom, Valid: true},
		PeriodTo:     pgtype.Timestamptz{Time: run.PeriodTo, Valid: true},
	})
	if err != nil {
		return nil, nil, false, fmt.Errorf("listing the %s relations over [%s, %s): %w",
			relationType, run.PeriodFrom.Format(time.RFC3339), run.PeriodTo.Format(time.RFC3339), err)
	}
	relations = make([]source.Relation, 0, len(relationRows))
	for _, row := range relationRows {
		if target != nil && row.TargetID != *target {
			continue
		}
		relation := source.Relation{
			ID:           row.ID,
			SourceID:     row.SourceID,
			TargetID:     row.TargetID,
			RelationType: row.RelationType,
			ValidFrom:    row.ValidFrom.Time,
		}
		if row.ValidTo.Valid {
			validTo := row.ValidTo.Time
			relation.ValidTo = &validTo
		}
		relations = append(relations, relation)
	}
	return projects, relations, true, nil
}
