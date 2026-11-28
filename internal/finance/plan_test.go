package finance

import (
	"strings"
	"testing"
	"time"
)

func date(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func TestPeriodStartClampsTheAnchorDay(t *testing.T) {
	anchor := date(2027, time.January, 31)
	cases := []struct {
		n    int
		want time.Time
	}{
		{0, date(2027, time.January, 31)},
		{1, date(2027, time.February, 28)},
		{2, date(2027, time.March, 31)}, // anchor + 2 months, not Feb 28 + 1
		{3, date(2027, time.April, 30)},
	}
	for _, c := range cases {
		got, err := PeriodStart(anchor, RecurMonthly, c.n)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Equal(c.want) {
			t.Fatalf("n=%d: %s, want %s", c.n, got.Format("2006-01-02"), c.want.Format("2006-01-02"))
		}
	}
}

func TestPeriodStartLeapYear(t *testing.T) {
	got, err := PeriodStart(date(2028, time.January, 31), RecurMonthly, 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := date(2028, time.February, 29); !got.Equal(want) {
		t.Fatalf("leap February = %s, want %s", got.Format("2006-01-02"), want.Format("2006-01-02"))
	}
	// A Feb 29 yearly anniversary clamps to Feb 28 in a non-leap year.
	got, err = PeriodStart(date(2028, time.February, 29), RecurYearly, 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := date(2029, time.February, 28); !got.Equal(want) {
		t.Fatalf("yearly leap clamp = %s, want %s", got.Format("2006-01-02"), want.Format("2006-01-02"))
	}
}

func TestPeriodStartAllRecurrences(t *testing.T) {
	anchor := date(2027, time.January, 25)
	cases := []struct {
		recurrence string
		want       time.Time
	}{
		{RecurWeekly, date(2027, time.February, 1)},
		{RecurMonthly, date(2027, time.February, 25)},
		{RecurQuarterly, date(2027, time.April, 25)},
		{RecurSemiannual, date(2027, time.July, 25)},
		{RecurYearly, date(2028, time.January, 25)},
	}
	for _, c := range cases {
		got, err := PeriodStart(anchor, c.recurrence, 1)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Equal(c.want) {
			t.Fatalf("%s = %s, want %s", c.recurrence, got.Format("2006-01-02"), c.want.Format("2006-01-02"))
		}
	}
}

func TestPeriodEndHonoursThePlanEnd(t *testing.T) {
	planEnd := date(2027, time.March, 10)
	got, err := PeriodEnd(date(2027, time.February, 25), RecurMonthly, &planEnd)
	if err != nil {
		t.Fatal(err)
	}
	if want := date(2027, time.March, 10); !got.Equal(want) {
		t.Fatalf("clamped end = %s, want %s", got.Format("2006-01-02"), want.Format("2006-01-02"))
	}
}

func TestPeriodStatus(t *testing.T) {
	start, end := date(2027, time.January, 1), date(2027, time.January, 31)
	if got := PeriodStatus(start, end, date(2026, time.December, 31)); got != PeriodUpcoming {
		t.Fatalf("before = %s", got)
	}
	if got := PeriodStatus(start, end, date(2027, time.January, 15)); got != PeriodCurrent {
		t.Fatalf("inside = %s", got)
	}
	if got := PeriodStatus(start, end, date(2027, time.February, 1)); got != PeriodPast {
		t.Fatalf("after = %s", got)
	}
}

func TestValidatePlanInput(t *testing.T) {
	cases := []struct {
		name  string
		input PlanInput
		ok    bool
	}{
		{"recurring valid", PlanInput{Name: "Family", ScheduleType: ScheduleRecurring,
			Recurrence: RecurMonthly, StartsOn: "2027-01-25"}, true},
		{"fixed valid", PlanInput{Name: "Trip", ScheduleType: ScheduleFixed,
			StartsOn: "2027-01-01", EndsOn: "2027-01-31"}, true},
		{"fixed without end", PlanInput{Name: "Trip", ScheduleType: ScheduleFixed,
			StartsOn: "2027-01-01"}, false},
		{"recurring without recurrence", PlanInput{Name: "Family", ScheduleType: ScheduleRecurring,
			StartsOn: "2027-01-01"}, false},
		{"end before start", PlanInput{Name: "Trip", ScheduleType: ScheduleFixed,
			StartsOn: "2027-02-01", EndsOn: "2027-01-31"}, false},
		{"bad copy mode", PlanInput{Name: "Family", ScheduleType: ScheduleRecurring,
			Recurrence: RecurMonthly, StartsOn: "2027-01-01", BudgetCopyMode: "sometimes"}, false},
		{"bad schedule", PlanInput{Name: "Family", ScheduleType: "weekly",
			StartsOn: "2027-01-01"}, false},
		{"empty name", PlanInput{Name: "  ", ScheduleType: ScheduleRecurring,
			Recurrence: RecurMonthly, StartsOn: "2027-01-01"}, false},
		{"too old", PlanInput{Name: "Old", ScheduleType: ScheduleRecurring,
			Recurrence: RecurMonthly, StartsOn: "2000-01-01"}, false},
	}
	for _, c := range cases {
		_, _, _, _, _, _, err := validatePlanInput(c.input)
		if c.ok && err != nil {
			t.Fatalf("%s: unexpected error %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Fatalf("%s: accepted an invalid input", c.name)
		}
	}
}

func TestCategoryNameLimit(t *testing.T) {
	if _, err := normalizeCategoryName(strings.Repeat("x", 61)); err == nil {
		t.Fatal("61-rune category name accepted")
	}
}
