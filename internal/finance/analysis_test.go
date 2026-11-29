package finance

import (
	"testing"
	"time"
)

func TestLoanScheduleAmortizesAndBounds(t *testing.T) {
	rows, truncated := loanSchedule(600_000, 50_000, 1200)
	if len(rows) == 0 || rows[0].Interest != 6_000 || rows[0].Principal != 44_000 ||
		rows[0].Closing != 556_000 {
		t.Fatalf("first row = %+v", rows)
	}
	if rows[len(rows)-1].Closing != 0 || truncated {
		t.Fatalf("schedule does not amortize (truncated=%v): %+v", truncated, rows[len(rows)-1])
	}
	if got, cut := loanSchedule(0, 10_000, 1200); len(got) != 0 || cut {
		t.Fatalf("zero balance schedule = %+v truncated=%v", got, cut)
	}
	// Payment 0 means nothing is due: no schedule at all.
	if got, cut := loanSchedule(100_000, 0, 1200); len(got) != 0 || cut {
		t.Fatalf("zero payment schedule = %+v truncated=%v", got, cut)
	}
}

// TestLoanScheduleInterestOnlyAndNegativeAmortization pins the honest
// interest-only row: the payment is compared to the TRUE monthly interest,
// and when it falls short the closing balance grows by the shortfall.
func TestLoanScheduleInterestOnlyAndNegativeAmortization(t *testing.T) {
	interestOnly, truncated := loanSchedule(100_000, 1_000, 1200)
	if truncated || len(interestOnly) != 1 {
		t.Fatalf("interest-only = %+v truncated=%v", interestOnly, truncated)
	}
	row := interestOnly[0]
	if row.Interest != 1_000 || row.Principal != 0 || row.Closing != 100_000 || row.Payment != 1_000 {
		t.Fatalf("interest-only row = %+v", row)
	}

	negative, truncated := loanSchedule(100_000, 500, 1200)
	if truncated || len(negative) != 1 {
		t.Fatalf("negative amortization = %+v truncated=%v", negative, truncated)
	}
	row = negative[0]
	if row.Interest != 1_000 || row.Principal != -500 || row.Payment != 500 ||
		row.Closing != 100_500 || row.Opening+row.Interest-row.Payment != row.Closing {
		t.Fatalf("negative amortization row = %+v", row)
	}
}

func TestLoanScheduleTruncatesAtCap(t *testing.T) {
	rows, truncated := loanSchedule(100_000_000, 10_000, 0)
	if len(rows) != 600 || !truncated {
		t.Fatalf("cap schedule rows=%d truncated=%v", len(rows), truncated)
	}
	if rows[len(rows)-1].Closing != 94_000_000 {
		t.Fatalf("cap closing = %d, want 94000000", rows[len(rows)-1].Closing)
	}
}

// TestLoanPaymentNeverNegative pins the overpaid-loan and over-commitment
// edges: the resolved payment is capped at the outstanding balance and an
// overpaid loan (negative outstanding) owes nothing.
func TestLoanPaymentNeverNegative(t *testing.T) {
	cases := []struct {
		name        string
		outstanding int64
		planned     int64
		want        int64
	}{
		{"outstanding fallback", 500_000, 500_000, 500_000},
		{"commitment above debt", 500_000, 600_000, 500_000},
		{"present zero line", 500_000, 0, 0},
		{"overpaid with zero line", -250_000, 0, 0},
		{"overpaid with positive line", -250_000, 50_000, 0},
		{"overpaid with absent line", -250_000, -250_000, 0},
	}
	for _, testCase := range cases {
		if got := loanPayment(testCase.outstanding, testCase.planned); got != testCase.want {
			t.Errorf("%s: loanPayment(%d, %d) = %d, want %d", testCase.name,
				testCase.outstanding, testCase.planned, got, testCase.want)
		}
	}
}

// TestLoanScheduleCappedPaymentPaysOff pins the schedule shape when the
// commitment is capped: two rows, the second one closing the balance.
func TestLoanScheduleCappedPaymentPaysOff(t *testing.T) {
	rows, truncated := loanSchedule(500_000, loanPayment(500_000, 600_000), 1200)
	if truncated || len(rows) != 2 {
		t.Fatalf("capped schedule = %+v truncated=%v", rows, truncated)
	}
	if rows[0].Interest != 5_000 || rows[0].Principal != 495_000 || rows[0].Closing != 5_000 {
		t.Fatalf("first capped row = %+v", rows[0])
	}
	if rows[1].Interest != 50 || rows[1].Principal != 5_000 ||
		rows[1].Payment != 5_050 || rows[1].Closing != 0 {
		t.Fatalf("payoff row = %+v", rows[1])
	}
}

func TestSortedCategoriesTopsSpendWithinGroups(t *testing.T) {
	rows := sortedCategories([]CategoryAnalysis{
		{CategoryID: "a", Name: "A-budget-small", BudgetMinor: 100_000, SpentMinor: 10_000},
		{CategoryID: "b", Name: "B-budget-big", BudgetMinor: 100_000, SpentMinor: 90_000},
		{CategoryID: "c", Name: "C-unbudgeted", SpentMinor: 25_000, Unbudgeted: true},
		{CategoryID: "d", Name: "D-unbudgeted-big", SpentMinor: 40_000, Unbudgeted: true},
	})
	want := []string{"B-budget-big", "A-budget-small", "D-unbudgeted-big", "C-unbudgeted"}
	var total int64
	for i, row := range rows {
		if row.Name != want[i] {
			t.Fatalf("order[%d] = %q, want %q (all %+v)", i, row.Name, want[i], rows)
		}
		total += row.SpentMinor
	}
	if total != 165_000 {
		t.Fatalf("category rows sum to %d, want 165000", total)
	}
}

func TestPaceAndSavingsBounds(t *testing.T) {
	period := Period{
		StartsOn: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		EndsOn:   time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
	}
	pace := paceAnalysis(period, time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC), 1_000, 400)
	if pace.DaysInPeriod != 10 || pace.DayOfPeriod != 5 || pace.ExpectedSpent != 500 ||
		pace.Variance != -100 {
		t.Fatalf("pace = %+v", pace)
	}
	if savings := savingsAnalysis(120, 100); savings.ProgressPercent != 100 {
		t.Fatalf("savings cap = %+v", savings)
	}
	if savings := savingsAnalysis(25, 100); savings.ProgressPercent != 25 {
		t.Fatalf("savings = %+v", savings)
	}
	if savings := savingsAnalysis(0, 0); savings.ProgressPercent != 0 {
		t.Fatalf("savings without an expectation = %+v", savings)
	}
}
