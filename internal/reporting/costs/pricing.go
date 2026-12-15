package costs

import (
	"context"
	"time"

	"github.com/b42labs/tally/internal/engine/pricing"
	enginesqlcgen "github.com/b42labs/tally/internal/engine/store/sqlcgen"
)

// PricingModel returns the model that rates the billing period beginning at
// periodFrom: the newest stored version whose valid_from is at or before that
// instant, the rule pricing.ForPeriod applies for a run. The document is read
// through pricing.ParseDocument, so the model is the one a run would rate with.
//
// A period that begins before every stored version yields an error wrapping
// pricing.ErrNoModel. A stored document the schema refuses yields an error
// naming its version. Every other error is wrapped as selecting the pricing
// model, and an engine database below migration 8, where tally_reporting may
// not read the table, wraps the *pgconn.PgError of that.
//
// Nothing is cached: a later import can change which version rates a period,
// and the read is one row behind the unique index over valid_from.
func (s *Store) PricingModel(ctx context.Context, periodFrom time.Time) (pricing.Model, error) {
	return pricing.ForPeriod(ctx, enginesqlcgen.New(s.pool), periodFrom)
}
