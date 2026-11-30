package finance

import (
	"fmt"
	"time"
)

// Plan is a budgeting schedule. Recurring plans generate periods from an
// anchor; fixed plans have exactly one period with an explicit end date.
// Categories, periods and budget lines hang off a plan, never the workspace
// directly (the plan is the category namespace).
type Plan struct {
	ID              string
	WorkspaceID     string
	Name            string
	ScheduleType    string
	Recurrence      string
	StartsOn        time.Time
	EndsOn          *time.Time
	Currency        string
	BudgetCopyMode  string
	Status          string
	Version         int
	CreatedAt       time.Time
	CurrentPeriodID *string
	TargetMinor     *int64
	TargetDate      *time.Time
}

// Period is one budget window. Status (past|current|upcoming) is computed
// from the workspace's today, never stored.
type Period struct {
	ID                 string
	PlanID             string
	StartsOn           time.Time
	EndsOn             time.Time
	PlannedIncomeMinor int64
	Version            int
	Status             string
}

// Category belongs to exactly one plan; `recurring` is the copy flag.
type Category struct {
	ID        string
	PlanID    string
	Name      string
	Icon      string
	Color     string
	Recurring bool
	SortOrder int
	Version   int
	Archived  bool
}

// BudgetLine is one allocation in a period: an expense category or a
// debt/card commitment. Lines are independent versioned resources.
type BudgetLine struct {
	ID          string
	PeriodID    string
	Kind        string
	CategoryID  *string
	AccountID   *string
	AmountMinor int64
	Recurring   bool
	Version     int
	Category    *Category
	SubItems    []BudgetSubItem
}

// CategorySubItem is a reusable plan-level detail name under a category.
type CategorySubItem struct {
	ID         string
	CategoryID string
	Name       string
	SortOrder  int
	Archived   bool
}

// BudgetSubItem is one period/category allocation. When present, the parent
// budget line amount is the sum of these rows.
type BudgetSubItem struct {
	ID             string
	PeriodID       string
	CategoryID     string
	CategoryItemID string
	Name           string
	AmountMinor    int64
	SortOrder      int
	Version        int
}

// Budget is the period's read model: planned income plus lines and the
// arithmetic the budget table renders.
type Budget struct {
	Period               Period
	Lines                []BudgetLine
	PlannedIncome        int64
	Allocated            int64
	Unallocated          int64
	SpentMinor           int64 // actual expense-item spend in this period
	PlannedSavingsMinor  int64 // planned+confirmed contributions sourced by this period
	FundedMinor          int64 // confirmed contributions targeting this period
	SavingsExpectedMinor int64 // planned+confirmed contributions targeting this period
}

// PlanPatch is a PATCH's presence: nil leaves the field.
type PlanPatch struct {
	Name           *string
	Currency       *string
	BudgetCopyMode *string
	TargetMinor    *int64
	TargetDate     *string
}

// The plan vocabulary (Tech Spec §3.5).
const (
	ScheduleRecurring = "recurring"
	ScheduleFixed     = "fixed"

	RecurWeekly     = "weekly"
	RecurMonthly    = "monthly"
	RecurQuarterly  = "quarterly"
	RecurSemiannual = "semiannual"
	RecurYearly     = "yearly"

	CopyNone          = "none"
	CopyAll           = "all"
	CopyRecurringOnly = "recurring_only"

	PlanActive   = "active"
	PlanArchived = "archived"

	PeriodPast     = "past"
	PeriodCurrent  = "current"
	PeriodUpcoming = "upcoming"

	LineExpense     = "expense"
	LineDebtPayment = "debt_payment"
	LineCardReserve = "card_reserve"
)

func validRecurrence(recurrence string) bool {
	switch recurrence {
	case RecurWeekly, RecurMonthly, RecurQuarterly, RecurSemiannual, RecurYearly:
		return true
	default:
		return false
	}
}

func validCopyMode(mode string) bool {
	return mode == CopyNone || mode == CopyAll || mode == CopyRecurringOnly
}

// addMonths adds calendar months to a date, clamping the day to the target
// month's length (Jan 31 + 1 month = Feb 28/29, never Mar 3). The anchor is
// applied once per n; iterating would drift after February.
func addMonths(anchor time.Time, months int) time.Time {
	year, month, day := anchor.Date()
	target := time.Date(year, month+time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	lastDay := time.Date(target.Year(), target.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if day > lastDay {
		day = lastDay
	}
	return time.Date(target.Year(), target.Month(), day, 0, 0, 0, 0, time.UTC)
}

// PeriodStart computes the n-th period start from the plan anchor. n=0 is
// the anchor itself.
func PeriodStart(anchor time.Time, recurrence string, n int) (time.Time, error) {
	anchor = dateOnly(anchor)
	switch recurrence {
	case RecurWeekly:
		return anchor.AddDate(0, 0, 7*n), nil
	case RecurMonthly:
		return addMonths(anchor, n), nil
	case RecurQuarterly:
		return addMonths(anchor, 3*n), nil
	case RecurSemiannual:
		return addMonths(anchor, 6*n), nil
	case RecurYearly:
		return addMonths(anchor, 12*n), nil
	default:
		return time.Time{}, fmt.Errorf("%w: unknown recurrence %q", ErrInvalid, recurrence)
	}
}

// PeriodEnd is the day before the next start, or the plan end when it comes
// first (a recurring plan may stop mid-period).
func PeriodEnd(start time.Time, recurrence string, planEnd *time.Time) (time.Time, error) {
	next, err := PeriodStart(start, recurrence, 1)
	if err != nil {
		return time.Time{}, err
	}
	end := next.AddDate(0, 0, -1)
	if planEnd != nil && planEnd.Before(end) {
		end = dateOnly(*planEnd)
	}
	if end.Before(start) {
		return time.Time{}, fmt.Errorf("%w: period end before start", ErrInvalid)
	}
	return end, nil
}

// PeriodStatus is computed from the workspace's local today, never stored.
func PeriodStatus(start, end, today time.Time) string {
	today = dateOnly(today)
	switch {
	case end.Before(today):
		return PeriodPast
	case start.After(today):
		return PeriodUpcoming
	default:
		return PeriodCurrent
	}
}

func dateOnly(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// TodayIn returns the calendar date in the workspace's timezone.
func TodayIn(timezone string, now time.Time) time.Time {
	location, err := time.LoadLocation(timezone)
	if err != nil {
		location = time.UTC
	}
	local := now.In(location)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
}

// ErrDuplicateBudgetLine is the 409 duplicate-line story: it carries the
// existing row so the UI can refetch exactly that line. Unwrap keeps the
// generic ErrConflict contract for callers that only need the class.
type ErrDuplicateBudgetLine struct {
	Line BudgetLine
}

func (e ErrDuplicateBudgetLine) Error() string { return "duplicate budget line" }
func (e ErrDuplicateBudgetLine) Unwrap() error { return ErrConflict }
