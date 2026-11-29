package finance

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kanatabi/lumen/internal/scopes"
)

// The plan/period/category/budget service: schedule validation, period math,
// copy policy, budget arithmetic, and the daily tick. The store owns SQL and
// the membership joins.

// PlanInput is the create wire's validated shape.
type PlanInput struct {
	Name           string
	ScheduleType   string
	Recurrence     string
	StartsOn       string
	EndsOn         string
	BudgetCopyMode string
	TargetMinor    *int64
	TargetDate     string
}

// ListPlans returns the workspace's live plans.
func (s *Service) ListPlans(ctx context.Context, principal Principal, workspaceID string) ([]Plan, error) {
	if err := s.storeReady(); err != nil {
		return nil, err
	}
	if _, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID); err != nil {
		return nil, err
	}
	return s.store.ListPlans(ctx, workspaceID, principal.ID)
}

// CreatePlan validates the schedule and creates the plan; the first period
// is generated immediately (a future plan still has an upcoming envelope).
func (s *Service) CreatePlan(ctx context.Context, principal Principal, workspaceID string, input PlanInput) (Plan, error) {
	if err := s.storeReady(); err != nil {
		return Plan{}, err
	}
	if err := s.requirePlanWrite(principal); err != nil {
		return Plan{}, err
	}
	workspace, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID)
	if err != nil {
		return Plan{}, err
	}
	name, schedule, recurrence, start, end, copyMode, err := validatePlanInput(input)
	if err != nil {
		return Plan{}, err
	}
	targetMinor, targetDate, err := normalizePlanTarget(input.TargetMinor, input.TargetDate)
	if err != nil {
		return Plan{}, err
	}
	plan, err := s.store.CreatePlan(ctx, workspaceID, principal.ID, name, schedule, recurrence, start, end,
		copyMode, targetMinor, targetDate)
	if err != nil {
		return Plan{}, err
	}
	today := TodayIn(workspace.Timezone, time.Now())
	if _, err := s.store.EnsurePeriods(ctx, plan.ID, today); err != nil {
		// Compensation: a plan without its first period is an orphan the UI
		// cannot archive. The insert is rolled back by deleting it.
		_ = s.store.DeletePlan(ctx, plan.ID)
		return Plan{}, err
	}
	return plan, nil
}

// GetPlan resolves one plan and runs the LAZY period trigger: opening a
// plan after a missed tick still creates the current envelope.
func (s *Service) GetPlan(ctx context.Context, principal Principal, planID string) (Plan, error) {
	if err := s.storeReady(); err != nil {
		return Plan{}, err
	}
	plan, err := s.store.GetPlan(ctx, planID, principal.ID)
	if err != nil {
		return Plan{}, err
	}
	if err := s.ensureForPlan(ctx, principal, plan); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// ensureForPlan is the lazy half of the period trigger (the daily tick is
// the other): create missing periods through today in the workspace zone.
func (s *Service) ensureForPlan(ctx context.Context, principal Principal, plan Plan) error {
	workspace, err := s.store.GetWorkspace(ctx, plan.WorkspaceID, principal.ID)
	if err != nil {
		return err
	}
	today := TodayIn(workspace.Timezone, time.Now())
	_, err = s.store.EnsurePeriods(ctx, plan.ID, today)
	return err
}

// UpdatePlan applies a validated PATCH with optimistic concurrency.
func (s *Service) UpdatePlan(ctx context.Context, principal Principal, planID string, patch PlanPatch, expectedVersion int) (Plan, error) {
	if err := s.storeReady(); err != nil {
		return Plan{}, err
	}
	if err := s.requirePlanWrite(principal); err != nil {
		return Plan{}, err
	}
	if expectedVersion <= 0 {
		return Plan{}, fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	current, err := s.store.GetPlan(ctx, planID, principal.ID)
	if err != nil {
		return Plan{}, err
	}
	name, currency, copyMode := current.Name, current.Currency, current.BudgetCopyMode
	if patch.Name != nil {
		name, err = normalizePlanName(*patch.Name)
		if err != nil {
			return Plan{}, err
		}
	}
	if patch.Currency != nil {
		currency, err = normalizeCurrency(*patch.Currency, current.Currency)
		if err != nil {
			return Plan{}, err
		}
	}
	if patch.BudgetCopyMode != nil {
		if !validCopyMode(*patch.BudgetCopyMode) {
			return Plan{}, fmt.Errorf("%w: unknown copy mode %q", ErrInvalid, *patch.BudgetCopyMode)
		}
		copyMode = *patch.BudgetCopyMode
	}
	targetMinor, targetDate := current.TargetMinor, current.TargetDate
	if patch.TargetMinor != nil || patch.TargetDate != nil {
		minorInput := targetMinor
		dateInput := ""
		if targetDate != nil {
			dateInput = targetDate.Format("2006-01-02")
		}
		if patch.TargetMinor != nil {
			minorInput = patch.TargetMinor
		}
		if patch.TargetDate != nil {
			dateInput = *patch.TargetDate
		}
		targetMinor, targetDate, err = normalizePlanTarget(minorInput, dateInput)
		if err != nil {
			return Plan{}, err
		}
	}
	return s.store.UpdatePlan(ctx, planID, principal.ID, name, currency, copyMode,
		targetMinor, targetDate, expectedVersion)
}

// BudgetSubItemInput is the budget-flow create wire.
type BudgetSubItemInput struct {
	Name        string
	AmountMinor int64
	SortOrder   int
}

func (s *Service) CreateBudgetSubItem(ctx context.Context, principal Principal, periodID, lineID string, input BudgetSubItemInput) (BudgetSubItem, error) {
	if err := s.storeReady(); err != nil {
		return BudgetSubItem{}, err
	}
	if err := s.requireBudgetWrite(principal); err != nil {
		return BudgetSubItem{}, err
	}
	return s.store.CreateBudgetSubItem(ctx, periodID, lineID, principal.ID,
		input.Name, input.AmountMinor, input.SortOrder)
}

func (s *Service) UpdateBudgetSubItem(ctx context.Context, principal Principal, id string, amount int64, expectedVersion int) (BudgetSubItem, error) {
	if err := s.storeReady(); err != nil {
		return BudgetSubItem{}, err
	}
	if err := s.requireBudgetWrite(principal); err != nil {
		return BudgetSubItem{}, err
	}
	if expectedVersion <= 0 {
		return BudgetSubItem{}, fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	return s.store.UpdateBudgetSubItem(ctx, id, principal.ID, amount, expectedVersion)
}

func (s *Service) DeleteBudgetSubItem(ctx context.Context, principal Principal, id string, expectedVersion int) error {
	if err := s.storeReady(); err != nil {
		return err
	}
	if err := s.requireBudgetWrite(principal); err != nil {
		return err
	}
	if expectedVersion <= 0 {
		return fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	return s.store.DeleteBudgetSubItem(ctx, id, principal.ID, expectedVersion)
}

// ArchivePlan hides the plan from live reads.
func (s *Service) ArchivePlan(ctx context.Context, principal Principal, planID string) error {
	if err := s.storeReady(); err != nil {
		return err
	}
	if err := s.requirePlanWrite(principal); err != nil {
		return err
	}
	return s.store.ArchivePlan(ctx, planID, principal.ID)
}

// ListPeriods returns the plan's periods with computed status.
func (s *Service) ListPeriods(ctx context.Context, principal Principal, planID string) ([]Period, error) {
	if err := s.storeReady(); err != nil {
		return nil, err
	}
	plan, err := s.store.GetPlan(ctx, planID, principal.ID)
	if err != nil {
		return nil, err
	}
	workspace, err := s.store.GetWorkspace(ctx, plan.WorkspaceID, principal.ID)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.EnsurePeriods(ctx, planID, TodayIn(workspace.Timezone, time.Now())); err != nil {
		return nil, err
	}
	periods, err := s.store.ListPeriods(ctx, planID, principal.ID)
	if err != nil {
		return nil, err
	}
	today := TodayIn(workspace.Timezone, time.Now())
	for i := range periods {
		periods[i].Status = PeriodStatus(periods[i].StartsOn, periods[i].EndsOn, today)
	}
	return periods, nil
}

// EnsurePeriods generates missing periods through `through` (YYYY-MM-DD;
// empty means today in the workspace zone).
func (s *Service) EnsurePeriods(ctx context.Context, principal Principal, planID, through string) (int, error) {
	if err := s.storeReady(); err != nil {
		return 0, err
	}
	plan, err := s.store.GetPlan(ctx, planID, principal.ID)
	if err != nil {
		return 0, err
	}
	workspace, err := s.store.GetWorkspace(ctx, plan.WorkspaceID, principal.ID)
	if err != nil {
		return 0, err
	}
	today := TodayIn(workspace.Timezone, time.Now())
	target := today
	if strings.TrimSpace(through) != "" {
		target, err = parsePlanDate(through)
		if err != nil {
			return 0, err
		}
	}
	// Bound the horizon: a generated period is a real budget envelope, and
	// a typo (or a hostile `through`) must not insert years of rows.
	if target.After(today.AddDate(5, 0, 0)) {
		return 0, fmt.Errorf("%w: through is more than five years ahead", ErrInvalid)
	}
	return s.store.EnsurePeriods(ctx, planID, target)
}

// GetBudget returns the period's lines and arithmetic.
func (s *Service) GetBudget(ctx context.Context, principal Principal, periodID string) (Budget, error) {
	if err := s.storeReady(); err != nil {
		return Budget{}, err
	}
	period, timezone, err := s.store.GetPeriod(ctx, periodID, principal.ID)
	if err != nil {
		return Budget{}, err
	}
	plan, err := s.store.GetPlan(ctx, period.PlanID, principal.ID)
	if err != nil {
		return Budget{}, err
	}
	if _, err := s.store.EnsurePeriods(ctx, plan.ID, TodayIn(timezone, time.Now())); err != nil {
		return Budget{}, err
	}
	budget, err := s.store.GetBudget(ctx, periodID, principal.ID)
	if err != nil {
		return Budget{}, err
	}
	budget.Period.Status = PeriodStatus(period.StartsOn, period.EndsOn, TodayIn(timezone, time.Now()))
	return budget, nil
}

// UpdatePlannedIncome writes the period's planned income (period version).
func (s *Service) UpdatePlannedIncome(ctx context.Context, principal Principal, periodID string, amount int64, expectedVersion int) (Period, error) {
	if err := s.storeReady(); err != nil {
		return Period{}, err
	}
	if err := s.requireBudgetWrite(principal); err != nil {
		return Period{}, err
	}
	if amount < 0 {
		return Period{}, fmt.Errorf("%w: planned income cannot be negative", ErrInvalid)
	}
	if expectedVersion <= 0 {
		return Period{}, fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	updated, err := s.store.UpdatePlannedIncome(ctx, periodID, principal.ID, amount, expectedVersion)
	if err != nil {
		return Period{}, err
	}
	_, timezone, err := s.store.GetPeriod(ctx, periodID, principal.ID)
	if err != nil {
		return Period{}, err
	}
	updated.Status = PeriodStatus(updated.StartsOn, updated.EndsOn, TodayIn(timezone, time.Now()))
	return updated, nil
}

// ---- categories ----

func (s *Service) ListCategories(ctx context.Context, principal Principal, planID string) ([]Category, error) {
	if err := s.storeReady(); err != nil {
		return nil, err
	}
	if _, err := s.store.GetPlan(ctx, planID, principal.ID); err != nil {
		return nil, err
	}
	return s.store.ListCategories(ctx, planID, principal.ID)
}

func (s *Service) CreateCategory(ctx context.Context, principal Principal, planID string, input CategoryInput) (Category, error) {
	if err := s.storeReady(); err != nil {
		return Category{}, err
	}
	if err := s.requirePlanWrite(principal); err != nil {
		return Category{}, err
	}
	if _, err := s.store.GetPlan(ctx, planID, principal.ID); err != nil {
		return Category{}, err
	}
	name, err := normalizeCategoryName(input.Name)
	if err != nil {
		return Category{}, err
	}
	return s.store.CreateCategory(ctx, planID, principal.ID, name, input.Icon, input.Color, input.Recurring, input.SortOrder)
}

func (s *Service) UpdateCategory(ctx context.Context, principal Principal, categoryID string, input CategoryInput, expectedVersion int) (Category, error) {
	if err := s.storeReady(); err != nil {
		return Category{}, err
	}
	if err := s.requirePlanWrite(principal); err != nil {
		return Category{}, err
	}
	name, err := normalizeCategoryName(input.Name)
	if err != nil {
		return Category{}, err
	}
	if expectedVersion <= 0 {
		return Category{}, fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	return s.store.UpdateCategory(ctx, categoryID, principal.ID, name, input.Icon, input.Color, input.Recurring, input.SortOrder, expectedVersion)
}

func (s *Service) ArchiveCategory(ctx context.Context, principal Principal, categoryID string) error {
	if err := s.storeReady(); err != nil {
		return err
	}
	if err := s.requirePlanWrite(principal); err != nil {
		return err
	}
	return s.store.ArchiveCategory(ctx, categoryID, principal.ID)
}

// ---- budget lines ----

func (s *Service) CreateBudgetLine(ctx context.Context, principal Principal, periodID string, input BudgetLineInput) (BudgetLine, error) {
	if err := s.storeReady(); err != nil {
		return BudgetLine{}, err
	}
	if err := s.requireBudgetWrite(principal); err != nil {
		return BudgetLine{}, err
	}
	kind := input.Kind
	if kind != LineExpense && kind != LineDebtPayment && kind != LineCardReserve {
		return BudgetLine{}, fmt.Errorf("%w: unknown budget line kind %q", ErrInvalid, kind)
	}
	if kind == LineExpense {
		if input.CategoryID == nil || input.AccountID != nil {
			return BudgetLine{}, fmt.Errorf("%w: an expense line takes a category and no account", ErrInvalid)
		}
	} else if input.AccountID == nil || input.CategoryID != nil {
		return BudgetLine{}, fmt.Errorf("%w: a debt/card line takes an account and no category", ErrInvalid)
	}
	if input.AmountMinor < 0 {
		return BudgetLine{}, fmt.Errorf("%w: amount cannot be negative", ErrInvalid)
	}
	recurring := true
	if input.Recurring != nil {
		recurring = *input.Recurring
	}
	return s.store.CreateBudgetLine(ctx, periodID, principal.ID, kind, input.CategoryID, input.AccountID, input.AmountMinor, recurring)
}

func (s *Service) UpdateBudgetLine(ctx context.Context, principal Principal, lineID string, amount int64, recurring *bool, expectedVersion int) (BudgetLine, error) {
	if err := s.storeReady(); err != nil {
		return BudgetLine{}, err
	}
	if err := s.requireBudgetWrite(principal); err != nil {
		return BudgetLine{}, err
	}
	if amount < 0 {
		return BudgetLine{}, fmt.Errorf("%w: amount cannot be negative", ErrInvalid)
	}
	if expectedVersion <= 0 {
		return BudgetLine{}, fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	return s.store.UpdateBudgetLine(ctx, lineID, principal.ID, amount, recurring, expectedVersion)
}

func (s *Service) DeleteBudgetLine(ctx context.Context, principal Principal, lineID string, expectedVersion int) error {
	if err := s.storeReady(); err != nil {
		return err
	}
	if err := s.requireBudgetWrite(principal); err != nil {
		return err
	}
	if expectedVersion <= 0 {
		return fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	return s.store.DeleteBudgetLine(ctx, lineID, principal.ID, expectedVersion)
}

// CopyLastPeriod merges the previous period's missing lines into this one.
func (s *Service) CopyLastPeriod(ctx context.Context, principal Principal, periodID string) (int, int, error) {
	if err := s.storeReady(); err != nil {
		return 0, 0, err
	}
	if err := s.requireBudgetWrite(principal); err != nil {
		return 0, 0, err
	}
	return s.store.CopyBudget(ctx, periodID, principal.ID)
}

// Tick is the daily job: ensure a 7-day lookahead for every active recurring
// plan in its workspace's timezone. Idempotent by the plan row lock.
func (s *Service) Tick(ctx context.Context) (int, error) {
	if err := s.storeReady(); err != nil {
		return 0, err
	}
	plans, err := s.store.ListTickPlans(ctx)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, plan := range plans {
		through := TodayIn(plan.Timezone, time.Now()).AddDate(0, 0, 7)
		created, err := s.store.EnsurePeriods(ctx, plan.PlanID, through)
		if err != nil {
			return total, err
		}
		total += created
	}
	if _, err := s.store.AutoConfirmDue(ctx); err != nil {
		return total, err
	}
	return total, nil
}

// ---- validation ----

func (s *Service) requirePlanWrite(principal Principal) error {
	if !principal.HasScope(scopes.FinancePlanWrite) {
		return ErrForbidden
	}
	return nil
}

func (s *Service) requireBudgetWrite(principal Principal) error {
	if !principal.HasScope(scopes.FinanceBudgetWrite) {
		return ErrForbidden
	}
	return nil
}

// CategoryInput is the category create/update wire.
type CategoryInput struct {
	Name      string
	Icon      string
	Color     string
	Recurring bool
	SortOrder int
}

// BudgetLineInput is the budget-line create wire.
type BudgetLineInput struct {
	Kind        string
	CategoryID  *string
	AccountID   *string
	AmountMinor int64
	Recurring   *bool
}

const maxCategoryNameRunes = 60

func normalizePlanName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("%w: plan name is required", ErrInvalid)
	}
	if len([]rune(name)) > 80 {
		return "", fmt.Errorf("%w: plan name must be at most 80 characters", ErrInvalid)
	}
	return name, nil
}

func normalizeCategoryName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("%w: category name is required", ErrInvalid)
	}
	if len([]rune(name)) > maxCategoryNameRunes {
		return "", fmt.Errorf("%w: category name must be at most %d characters", ErrInvalid, maxCategoryNameRunes)
	}
	return name, nil
}

func parsePlanDate(raw string) (time.Time, error) {
	date, err := time.Parse("2006-01-02", strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: dates must be YYYY-MM-DD", ErrInvalid)
	}
	return date, nil
}

func validatePlanInput(input PlanInput) (name, schedule, recurrence string, start time.Time, end *time.Time, copyMode string, err error) {
	name, err = normalizePlanName(input.Name)
	if err != nil {
		return
	}
	schedule = strings.TrimSpace(input.ScheduleType)
	if schedule != ScheduleRecurring && schedule != ScheduleFixed {
		err = fmt.Errorf("%w: schedule type must be recurring or fixed", ErrInvalid)
		return
	}
	start, err = parsePlanDate(input.StartsOn)
	if err != nil {
		return
	}
	if start.Before(time.Now().UTC().AddDate(-5, 0, 0)) {
		err = fmt.Errorf("%w: plans cannot start more than five years in the past", ErrInvalid)
		return
	}
	if strings.TrimSpace(input.EndsOn) != "" {
		parsed, parseErr := parsePlanDate(input.EndsOn)
		if parseErr != nil {
			err = parseErr
			return
		}
		end = &parsed
		if end.Before(start) {
			err = fmt.Errorf("%w: end date must be on or after the start", ErrInvalid)
			return
		}
	}
	copyMode = strings.TrimSpace(input.BudgetCopyMode)
	if copyMode == "" {
		copyMode = CopyNone
	}
	if !validCopyMode(copyMode) {
		err = fmt.Errorf("%w: unknown copy mode %q", ErrInvalid, copyMode)
		return
	}
	if schedule == ScheduleFixed {
		if end == nil {
			err = fmt.Errorf("%w: a fixed plan needs an end date", ErrInvalid)
			return
		}
		recurrence = ""
		return
	}
	recurrence = strings.TrimSpace(input.Recurrence)
	if !validRecurrence(recurrence) {
		err = fmt.Errorf("%w: recurrence must be weekly, monthly, quarterly, semiannual or yearly", ErrInvalid)
		return
	}
	return
}

func normalizePlanTarget(minor *int64, date string) (*int64, *time.Time, error) {
	if minor != nil && *minor < 0 {
		return nil, nil, fmt.Errorf("%w: target amount cannot be negative", ErrInvalid)
	}
	value := minor
	if value != nil && *value == 0 {
		value = nil
	}
	var parsed *time.Time
	if strings.TrimSpace(date) != "" {
		d, err := parsePlanDate(date)
		if err != nil {
			return nil, nil, err
		}
		parsed = &d
	}
	return value, parsed, nil
}
