package finance

import (
	"errors"
	"testing"
	"time"
)

func TestDueDatesCadenceAndCaps(t *testing.T) {
	start := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	through := time.Date(2026, 4, 30, 0, 0, 0, 0, time.UTC)
	dates, err := dueDates(start, CadenceMonthly, nil, through)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"2026-01-31", "2026-02-28", "2026-03-31", "2026-04-30"}
	if len(dates) != len(want) {
		t.Fatalf("monthly dates = %v", dates)
	}
	for i, date := range dates {
		if date.Format("2006-01-02") != want[i] {
			t.Fatalf("date %d = %s, want %s", i, date, want[i])
		}
	}
	end := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	capped, err := dueDates(start, CadenceMonthly, &end, through)
	if err != nil || len(capped) != 2 || capped[1].Format("2006-01-02") != "2026-02-28" {
		t.Fatalf("capped = %v, %v", capped, err)
	}
	if one, err := dueDates(start, CadenceOneOff, nil, through); err != nil ||
		len(one) != 1 || !one[0].Equal(start) {
		t.Fatalf("one-off = %v, %v", one, err)
	}
	weekly, err := dueDates(start, CadenceWeekly, nil, start.AddDate(0, 0, 14))
	if err != nil || len(weekly) != 3 {
		t.Fatalf("weekly = %v, %v", weekly, err)
	}
	// A range that would exceed the bound is an error, not a truncation.
	far := start.AddDate(200, 0, 0)
	if _, err := dueDates(start, CadenceWeekly, nil, far); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bound = %v, want ErrInvalid", err)
	}
	if _, err := dueDates(start, "fortnightly", nil, through); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown cadence = %v, want ErrInvalid", err)
	}
}

func TestLinkVocabulary(t *testing.T) {
	if !validLinkPurpose(LinkPlanFunding) || !validLinkPurpose(LinkWorkspaceContribution) {
		t.Fatal("both purposes must be valid")
	}
	if validLinkPurpose("other") {
		t.Fatal("unknown purpose accepted")
	}
	for _, cadence := range []string{CadenceOneOff, CadenceWeekly, CadenceMonthly,
		CadenceQuarterly, CadenceSemiannual, CadenceYearly} {
		if !validLinkCadence(cadence) {
			t.Fatalf("cadence %q rejected", cadence)
		}
	}
	if validLinkMode("cash") {
		t.Fatal("unknown mode accepted")
	}
	if _, err := normalizeLinkAmount(0); err == nil {
		t.Fatal("zero amount accepted")
	}
}
