package simulator

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"
)

// billableDigest is the SHA-256 over the billable transitions of seed 1 over
// July 2026 on testCloud, one line per transition in schedule order. It was
// taken from the generator as it stood before the volume snapshots and the
// volume backups joined the month.
const billableDigest = "84657152d3bdaff0d08567410d117d0e91737b3316b70474c67c0b48f4fead01"

// TestCopiesLeaveTheRestOfTheMonthAsItWas is the guard on the two streams the
// copies draw from. Every instant, resource id, and message id the collector
// books for the rest of the month is the one it booked before the copies
// existed, so a deployment that replays a month it already ingested gets the
// same events and deduplicates them.
func TestCopiesLeaveTheRestOfTheMonthAsItWas(t *testing.T) {
	month, err := GenerateMonth(1, july2026, july2026.AddDate(0, 1, 0), testCloud, Faults{})
	if err != nil {
		t.Fatalf("GenerateMonth() error = %v, want nil", err)
	}

	digest := sha256.New()
	for _, transition := range month.Schedule.Billable() {
		_, _ = fmt.Fprintf(digest, "%s %s %s %s\n", transition.At.UTC().Format(time.RFC3339),
			transition.EventType, transition.ResourceID, transition.MessageID)
	}

	if got := hex.EncodeToString(digest.Sum(nil)); got != billableDigest {
		t.Errorf("the billable month of seed 1 hashes to %s, want %s: an instant, a resource id, or "+
			"a message id the collector books moved", got, billableDigest)
	}
}
