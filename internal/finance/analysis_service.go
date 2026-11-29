package finance

import (
	"context"
	"fmt"
	"time"

	"github.com/kanatabi/lumen/internal/scopes"
)

// PlanAnalysis composes accrual, cash, savings and loan schedules for one
// period. The period defaults to the workspace-local current period.
func (s *Service) PlanAnalysis(ctx context.Context, principal Principal, planID, periodID string) (PlanAnalysis, error) {
	if err := s.storeReady(); err != nil {
		return PlanAnalysis{}, err
	}
	if err := requireAnalysisRead(principal); err != nil {
		return PlanAnalysis{}, err
	}
	plan, err := s.store.GetPlan(ctx, planID, principal.ID)
	if err != nil {
		return PlanAnalysis{}, err
	}
	workspace, err := s.store.GetWorkspace(ctx, plan.WorkspaceID, principal.ID)
	if err != nil {
		return PlanAnalysis{}, err
	}
	today := TodayIn(workspace.Timezone, time.Now())
	if _, err := s.store.EnsurePeriods(ctx, plan.ID, today); err != nil {
		return PlanAnalysis{}, err
	}
	periods, err := s.store.ListPeriods(ctx, plan.ID, principal.ID)
	if err != nil {
		return PlanAnalysis{}, err
	}
	period, err := chooseAnalysisPeriod(periods, periodID, today)
	if err != nil {
		return PlanAnalysis{}, err
	}
	period.Status = PeriodStatus(period.StartsOn, period.EndsOn, today)
	return s.store.PlanAnalysis(ctx, plan, period, principal.ID, today)
}

// WorkspaceAnalysis is the M6 rollup: current-month cash/income plus each
// active plan's current-period accrual/savings summary.
func (s *Service) WorkspaceAnalysis(ctx context.Context, principal Principal, workspaceID string) (WorkspaceAnalysis, error) {
	if err := s.storeReady(); err != nil {
		return WorkspaceAnalysis{}, err
	}
	if err := requireAnalysisRead(principal); err != nil {
		return WorkspaceAnalysis{}, err
	}
	workspace, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID)
	if err != nil {
		return WorkspaceAnalysis{}, err
	}
	today := TodayIn(workspace.Timezone, time.Now())
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	monthEnd := monthStart.AddDate(0, 1, -1)
	out := WorkspaceAnalysis{
		WorkspaceID: workspace.ID, WorkspaceName: workspace.Name,
		Currency: workspace.DefaultCurrency, Month: monthStart.Format("2006-01"),
		Plans: []WorkspacePlanAnalysis{},
	}
	// The lazy period trigger stays per plan (cheap and idempotent), but the
	// rollup itself is a fixed number of aggregate reads, not a full
	// PlanAnalysis per plan: that loop recomputed workspace cash/income,
	// previous periods and loan schedules N times for values it threw away.
	plans, err := s.store.ListPlans(ctx, workspaceID, principal.ID)
	if err != nil {
		return WorkspaceAnalysis{}, err
	}
	for _, plan := range plans {
		if _, err := s.store.EnsurePeriods(ctx, plan.ID, today); err != nil {
			return WorkspaceAnalysis{}, err
		}
	}
	// One window rule for workspace cash: sum every active plan's current
	// period debt_payment commitments by account, then let workspaceCash
	// resolve absent accounts to their outstanding balance.
	payments, err := s.store.workspaceDebtPayments(ctx, workspaceID, today)
	if err != nil {
		return WorkspaceAnalysis{}, err
	}
	out.Cash, err = s.store.workspaceCash(ctx, workspaceID, payments)
	if err != nil {
		return WorkspaceAnalysis{}, err
	}
	out.Income, err = s.store.workspaceIncome(ctx, workspaceID, monthStart, monthEnd)
	if err != nil {
		return WorkspaceAnalysis{}, err
	}
	overview, err := s.store.WorkspaceOverview(ctx, workspaceID, principal.ID)
	if err != nil {
		return WorkspaceAnalysis{}, err
	}
	out.WorkspaceExpected = overview.ExpectedMinor
	out.WorkspaceActual = overview.ActualMinor
	summaries, err := s.store.workspacePlanSummaries(ctx, workspaceID, today)
	if err != nil {
		return WorkspaceAnalysis{}, err
	}
	var funded, expected int64
	for _, row := range summaries {
		funded += row.Funded
		expected += row.SavingsExpected
	}
	out.Plans = summaries
	out.Savings = savingsAnalysis(funded, expected)
	return out, nil
}

func chooseAnalysisPeriod(periods []Period, requested string, today time.Time) (Period, error) {
	if len(periods) == 0 {
		return Period{}, fmt.Errorf("%w: the plan has no periods", ErrNotFound)
	}
	if requested != "" {
		for _, period := range periods {
			if period.ID == requested {
				return period, nil
			}
		}
		return Period{}, ErrNotFound
	}
	for _, period := range periods {
		if PeriodStatus(period.StartsOn, period.EndsOn, today) == PeriodCurrent {
			return period, nil
		}
	}
	return periods[len(periods)-1], nil
}

func requireAnalysisRead(principal Principal) error {
	if !principal.HasScope(scopes.FinanceRead) && !principal.HasScope(scopes.FinanceAnalysisRead) {
		return ErrForbidden
	}
	return nil
}
