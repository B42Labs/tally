// Package unattached reports the OpenStack volumes nobody uses: every volume
// whose state is not the attached one and has held for longer than a
// threshold, with its size, the instant its current state began, and what the
// engine rated of it since. It joins the projection of the reporting database
// with the rated cost of the engine database, and it is the one place that
// knows the three names the report is built on. The projection's fold and the
// schema stay free of them: state_since is generic, and the fold never reads a
// provider's state.
//
// The report reads and does not act. Deleting or archiving a volume stays with
// the project that owns it.
package unattached

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// The platform, resource type and state the report is about. in-use is
// cinder's word for an attached volume, and no other platform has stated which
// of its states means attached.
const (
	Platform      = "openstack"
	ResourceType  = "volume"
	AttachedState = "in-use"
)

// pageSize is how many volumes one read of Projects lists, and how many one
// call of costs.StateRunCosts prices.
const pageSize = 1000

// ErrTooManyVolumes is what Projects returns once it has read more volumes
// than its bound.
var ErrTooManyVolumes = errors.New("more unattached volumes than one sum reads")

// Report reads the unattached volumes.
type Report struct {
	q      *sqlcgen.Queries
	engine *costs.Store
}

// New builds the report over the reporting database q reads. engine is nil
// without an engine database, and every cost is then empty.
func New(q *sqlcgen.Queries, engine *costs.Store) *Report {
	return &Report{q: q, engine: engine}
}

// Filter selects the volumes of the report. A nil Cloud or ProjectID filters
// nothing. A volume is in the report when its state has held since Now minus
// MinDays days or earlier.
type Filter struct {
	Cloud, ProjectID *string
	MinDays          int
	Now              time.Time
}

// Key is the last volume of the page before, which the next page starts after.
type Key struct{ Cloud, ResourceID string }

// Volume is one unattached volume.
type Volume struct {
	Cloud, ProjectID, ResourceID, State string
	// StateSince is the instant the volume's current state began.
	StateSince time.Time
	// SizeGB and VolumeType are the size_gb and type members of the size the
	// volume last reported, nil where the member is missing or not a number
	// and not a string respectively.
	SizeGB     *decimal.Decimal
	VolumeType *string
	// Cost is what the engine rated of the volume since StateSince.
	Cost costs.StateRunCost
}

// ProjectSum is what the unattached volumes of one project add up to.
type ProjectSum struct {
	Cloud, ProjectID string
	Volumes          int
	// SizeGB is the sum of the sizes of the volumes that carry one.
	SizeGB decimal.Decimal
	// Costs holds one sum per currency, ordered by currency, and is never nil.
	Costs []costs.Amount
}

// Volumes returns at most limit volumes of the report after the key, ordered
// by cloud and resource id, each priced.
func (r *Report) Volumes(ctx context.Context, f Filter, after *Key, limit int32) ([]Volume, error) {
	volumes, err := r.page(ctx, f, after, limit)
	if err != nil {
		return nil, err
	}
	if err := r.price(ctx, volumes, f.Now); err != nil {
		return nil, err
	}
	return volumes, nil
}

// Projects sums every volume of the report per cloud and project: how many
// there are, their size and their cost per currency. The result is ordered by
// cloud and project id.
//
// The volumes are read a page at a time. With a maxVolumes above zero they are
// held and priced once every one is read, and ErrTooManyVolumes ends the read
// once more than maxVolumes volumes are read, before the engine database is
// read at all. A maxVolumes of zero or below reads every one, and prices and
// sums each page as it is read, so the read holds one page at a time.
func (r *Report) Projects(ctx context.Context, f Filter, maxVolumes int) ([]ProjectSum, error) {
	type project struct{ cloud, id string }
	sums := map[project]*ProjectSum{}
	amounts := map[project]map[string]decimal.Decimal{}
	// fold prices volumes and adds them to the sums of their projects.
	fold := func(volumes []Volume) error {
		if err := r.price(ctx, volumes, f.Now); err != nil {
			return err
		}
		for _, v := range volumes {
			key := project{v.Cloud, v.ProjectID}
			sum, ok := sums[key]
			if !ok {
				sum = &ProjectSum{Cloud: v.Cloud, ProjectID: v.ProjectID}
				sums[key] = sum
				amounts[key] = map[string]decimal.Decimal{}
			}
			sum.Volumes++
			if v.SizeGB != nil {
				sum.SizeGB = sum.SizeGB.Add(*v.SizeGB)
			}
			for _, a := range v.Cost.Amounts {
				amounts[key][a.Currency] = amounts[key][a.Currency].Add(a.Amount)
			}
		}
		return nil
	}

	var held []Volume
	var after *Key
	for {
		page, err := r.page(ctx, f, after, pageSize)
		if err != nil {
			return nil, err
		}
		if maxVolumes > 0 {
			held = append(held, page...)
			if len(held) > maxVolumes {
				return nil, ErrTooManyVolumes
			}
		} else if err := fold(page); err != nil {
			return nil, err
		}
		if len(page) < pageSize {
			break
		}
		last := page[len(page)-1]
		after = &Key{Cloud: last.Cloud, ResourceID: last.ResourceID}
	}
	if err := fold(held); err != nil {
		return nil, err
	}

	result := make([]ProjectSum, 0, len(sums))
	for key, sum := range sums {
		sum.Costs = costs.SortedAmounts(amounts[key])
		result = append(result, *sum)
	}
	slices.SortFunc(result, func(a, b ProjectSum) int {
		return cmp.Or(strings.Compare(a.Cloud, b.Cloud), strings.Compare(a.ProjectID, b.ProjectID))
	})
	return result, nil
}

// page lists at most limit volumes of the report after the key.
func (r *Report) page(ctx context.Context, f Filter, after *Key, limit int32) ([]Volume, error) {
	params := sqlcgen.ListUnattachedVolumesParams{
		Platform:         Platform,
		ResourceType:     ResourceType,
		AttachedState:    AttachedState,
		UnattachedBefore: pgtype.Timestamptz{Time: f.Now.AddDate(0, 0, -f.MinDays), Valid: true},
		Cloud:            optional(f.Cloud),
		ProjectID:        optional(f.ProjectID),
		PageSize:         limit,
	}
	if after != nil {
		params.CursorCloud = pgtype.Text{String: after.Cloud, Valid: true}
		params.CursorResourceID = pgtype.Text{String: after.ResourceID, Valid: true}
	}
	rows, err := r.q.ListUnattachedVolumes(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("listing the unattached volumes: %w", err)
	}

	volumes := make([]Volume, len(rows))
	for i, row := range rows {
		sizeGB, volumeType := decodeSize(row.Size)
		volumes[i] = Volume{
			Cloud:      row.Cloud,
			ProjectID:  row.ProjectID,
			ResourceID: row.ResourceID,
			State:      row.State,
			StateSince: row.StateSince.Time,
			SizeGB:     sizeGB,
			VolumeType: volumeType,
			Cost:       costs.StateRunCost{Amounts: []costs.Amount{}},
		}
	}
	return volumes, nil
}

// price sets the cost of every volume, pageSize state runs a call. Without an
// engine database every cost stays empty and nothing is read.
func (r *Report) price(ctx context.Context, volumes []Volume, now time.Time) error {
	if r.engine == nil {
		return nil
	}
	for chunk := range slices.Chunk(volumes, pageSize) {
		runs := make([]costs.StateRun, len(chunk))
		for i, v := range chunk {
			runs[i] = costs.StateRun{Cloud: v.Cloud, ResourceID: v.ResourceID, State: v.State, Since: v.StateSince}
		}
		priced, err := r.engine.StateRunCosts(ctx, ResourceType, runs, now)
		if err != nil {
			return fmt.Errorf("pricing the unattached volumes: %w", err)
		}
		for i := range chunk {
			chunk[i].Cost = priced[i]
		}
	}
	return nil
}

// decodeSize reads the size_gb and type members of a volume's size. The size
// is decoded as a JSON number into a decimal, never through a float.
func decodeSize(raw []byte) (*decimal.Decimal, *string) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var size map[string]any
	if err := decoder.Decode(&size); err != nil {
		return nil, nil
	}

	var sizeGB *decimal.Decimal
	if number, ok := size["size_gb"].(json.Number); ok {
		if gb, err := decimal.NewFromString(number.String()); err == nil {
			sizeGB = &gb
		}
	}
	var volumeType *string
	if name, ok := size["type"].(string); ok {
		volumeType = &name
	}
	return sizeGB, volumeType
}

// optional maps a filter to the query parameter: nil is NULL, which the query
// reads as every value.
func optional(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}
