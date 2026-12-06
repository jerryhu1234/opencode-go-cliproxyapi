package predictor

import (
	"testing"
	"time"
)

// TestReceiverWindowsClassifyAsPct pins the window-name deviation: the
// receiver's opencode surface feeds rolling/weekly/monthly percent windows,
// and all three must classify as PCT — the fleet's USD aggregation surfaces
// (donor-parity inert under PCT-only input) stay zero while per-account
// first depletion stays live.
func TestReceiverWindowsClassifyAsPct(t *testing.T) {
	now := time.Now().UTC()
	s := NewStore(24 * time.Hour)
	seedPctLinear(s, "a", now)
	seedPctLinear(s, "b", now)

	view := BuildFleetView(s, []string{"a", "b"}, FleetOptions{
		Now: now, Horizon: 48 * time.Hour, StaleAfter: 3 * time.Hour, Src: SamplingRateSource{},
	}, nil)

	if view.TotalAccounts != 2 || view.ActiveAccounts != 2 {
		t.Fatalf("account tallies = %+v", view)
	}
	if view.RemainingUSD != 0 || view.CapUSD != 0 || view.RatePerHour != 0 {
		t.Fatalf("usd fleet surfaces = %+v, want zero under pct-only input", view)
	}
	if view.FirstDepletion <= 0 {
		t.Fatalf("first depletion = %v, want a live pct-window eta", view.FirstDepletion)
	}
}

func seedPctLinear(s *Store, id string, base time.Time) {
	pct := func(remaining float64) AccountSnapshot {
		return AccountSnapshot{KeyID: id, Label: "cred " + id, PurchasedUSD: -1,
			At: base,
			Rolling: &PctWindow{RemainingPercent: remaining, ResetsAt: base.Add(4 * time.Hour)},
			Weekly:  &PctWindow{RemainingPercent: remaining, ResetsAt: base.Add(72 * time.Hour)},
			Monthly: &PctWindow{RemainingPercent: remaining, ResetsAt: base.Add(30 * 24 * time.Hour)},
		}
	}
	past := pct(50)
	past.At = base.Add(-1 * time.Hour)
	s.Apply(past)
	s.Apply(pct(40))
}
