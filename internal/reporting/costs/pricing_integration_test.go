// This file pins how the Reporting API reads the pricing model of a billing
// period from a real engine database as tally_reporting: the version a period
// selects, the period no version prices, a stored document the schema refuses,
// and the error of an engine database below migration 8. The reads run under
// the grant of engine migration 8; the imports write as the owner.
package costs_test

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/b42labs/tally/internal/engine/pricing"
	enginestore "github.com/b42labs/tally/internal/engine/store"
	enginesqlcgen "github.com/b42labs/tally/internal/engine/store/sqlcgen"
	"github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/costs"
)

// laterModel is a second version that becomes valid in the middle of April,
// so it prices May and leaves April to the version before it.
const laterModel = `version: "2026-04-15"
valid_from: "2026-04-15T00:00:00Z"
currency: "EUR"
pricing:
  openstack:
    floating_ip:
      dimensions:
        - metric: "count"
          type: "time_gauge"
          price_per_unit_hour: "0.006"
`

func TestPricingModel(t *testing.T) {
	f := newEngineFixture(t)
	first := func(month time.Month) time.Time { return time.Date(2026, month, 1, 0, 0, 0, 0, time.UTC) }

	document, err := os.ReadFile("../../../pricing/2026-03.yaml")
	if err != nil {
		t.Fatalf("reading the shipped pricing model: %v", err)
	}
	shipped := f.importModel(t, document)

	t.Run("the period of a version reads that version", func(t *testing.T) {
		got, err := f.store.PricingModel(t.Context(), first(time.March))
		if err != nil {
			t.Fatalf("PricingModel() error = %v, want nil", err)
		}
		if got.Version != "2026-03" || !got.Equal(shipped) {
			t.Errorf("PricingModel() = version %q, want the imported 2026-03", got.Version)
		}
	})

	t.Run("a period before every version is priced by none", func(t *testing.T) {
		got, err := f.store.PricingModel(t.Context(), first(time.February))
		if !errors.Is(err, pricing.ErrNoModel) {
			t.Fatalf("PricingModel() = %q, %v, want pricing.ErrNoModel", got.Version, err)
		}
		if !strings.Contains(err.Error(), "2026-02-01T00:00:00Z") {
			t.Errorf("PricingModel() error = %q, want it to name the period", err)
		}
	})

	later := f.importModel(t, []byte(laterModel))

	t.Run("a version valid from inside a month prices the next one", func(t *testing.T) {
		for _, tc := range []struct {
			from time.Time
			want string
		}{
			{first(time.April), "2026-03"},
			{first(time.May), later.Version},
		} {
			got, err := f.store.PricingModel(t.Context(), tc.from)
			if err != nil {
				t.Fatalf("PricingModel(%s) error = %v, want nil", tc.from, err)
			}
			if got.Version != tc.want {
				t.Errorf("PricingModel(%s) = %q, want %q", tc.from, got.Version, tc.want)
			}
		}
	})

	t.Run("a stored document the schema refuses names its version", func(t *testing.T) {
		f.exec(t, `UPDATE pricing_models SET document = '{}' WHERE version = $1`, later.Version)

		got, err := f.store.PricingModel(t.Context(), first(time.May))
		if want := "reading the stored pricing model 2026-04-15"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("PricingModel() = %q, %v, want an error containing %q", got.Version, err, want)
		}
	})
}

func TestPricingModelBelowMigration8(t *testing.T) {
	db := storetest.NewDB(t)
	if _, err := db.Store.EnsureReportingRole(t.Context(), reportingPassword); err != nil {
		t.Fatalf("creating the Reporting API's login role: %v", err)
	}
	sibling := db.NewSiblingDB(t, "below_pricing_grant")
	if _, err := enginestore.Migrate(t.Context(), sibling); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	if _, err := enginestore.MigrateDownTo(t.Context(), sibling, 7); err != nil {
		t.Fatalf("MigrateDownTo(7) error = %v", err)
	}
	s, err := costs.New(t.Context(),
		storetest.URLAs(t, sibling, enginestore.ReportingRole, reportingPassword), 1)
	if err != nil {
		t.Fatalf("costs.New() error = %v, want nil", err)
	}
	t.Cleanup(s.Close)

	_, err = s.PricingModel(t.Context(), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	const prefix = "selecting the pricing model for the period beginning 2026-03-01T00:00:00Z: "
	if err == nil || !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("PricingModel() error = %v, want one starting with %q", err, prefix)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Errorf("PricingModel() error = %v, want the PgError 42501 of a missing grant", err)
	}
}

// importModel parses a pricing model and imports it as the owner, the way
// tally-engine pricing import does, and returns the parsed model.
func (f fixture) importModel(t *testing.T, document []byte) pricing.Model {
	t.Helper()

	model, doc, err := pricing.Parse(document)
	if err != nil {
		t.Fatalf("parsing the pricing model: %v", err)
	}
	if _, err := pricing.Import(t.Context(), enginesqlcgen.New(f.db.Store.Pool()), model, doc); err != nil {
		t.Fatalf("importing the pricing model %s: %v", model.Version, err)
	}
	return model
}
