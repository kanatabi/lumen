// finance_contribution_review_integration_test.go — the M5 review witnesses.
// Each test pins one independent-review blocker or should-fix against real
// Postgres. Fixture dates are relative to today so they never rot.
package api_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
	"github.com/kanatabi/lumen/internal/store"
)

const (
	reviewAliceID = "11111111-1111-1111-1111-111111111111"
	reviewBobID   = "22222222-2222-2222-2222-222222222222"
	reviewCarolID = "33333333-3333-3333-3333-333333333333"
)

func reviewPrincipal(id string) finance.Principal {
	return finance.Principal{ID: id, Scopes: []string{
		scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinancePlanWrite,
		scopes.FinanceBudgetWrite, scopes.FinanceExpenseWrite, scopes.FinanceContributionWrite,
	}}
}

func reviewServicePool(t *testing.T, tag string) (*finance.Service, *pgxpool.Pool, context.Context) {
	t.Helper()
	base := integrationDB(t)
	pool := freshSchema(t, base, tag)
	if _, err := store.MigrateForRole(context.Background(), pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	return finance.NewService(finance.NewStore(pool), newFinanceDirectory()), pool, context.Background()
}

func reviewService(t *testing.T, tag string) (*finance.Service, context.Context) {
	t.Helper()
	svc, _, ctx := reviewServicePool(t, tag)
	return svc, ctx
}

func reviewPlanProgress(t *testing.T, overview finance.WorkspaceOverview, planID string) finance.PlanProgress {
	t.Helper()
	for _, progress := range overview.Plans {
		if progress.PlanID == planID {
			return progress
		}
	}
	t.Fatalf("plan %s missing from overview %+v", planID, overview.Plans)
	return finance.PlanProgress{}
}

// Blocker 1: an anonymous link must not leak the confirming member through
// the TARGET workspace's ledger, while the source ledger keeps the actor.
func TestFinanceAnonymousTargetLedgerRedaction(t *testing.T) {
	svc, ctx := reviewService(t, "financeanonledger")
	alice, bob := reviewPrincipal(reviewAliceID), reviewPrincipal(reviewBobID)
	today := contributionToday()

	personal, err := svc.CreateWorkspace(ctx, alice, "Personal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	personalPlan, err := svc.CreatePlan(ctx, alice, personal.ID, finance.PlanInput{
		Name: "Personal", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	personalBank, err := svc.CreateAccount(ctx, alice, personal.ID, finance.AccountInput{
		Name: "Personal bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	family, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	familyBank, err := svc.CreateAccount(ctx, alice, family.ID, finance.AccountInput{
		Name: "Family operating", Type: finance.AccountBank, Currency: "IDR",
	})
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := svc.CreateInvite(ctx, alice, family.ID, "bob", "member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcceptInvite(ctx, bob, invite.ID); err != nil {
		t.Fatal(err)
	}

	link, err := svc.CreateLink(ctx, alice, personalPlan.ID, finance.LinkInput{
		Purpose: finance.LinkWorkspaceContribution, TargetWorkspace: family.ID,
		SourceAccountID: personalBank.ID, TargetAccountID: familyBank.ID,
		AmountMinor: 10_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkTransfer,
		StartsOn: today, Anonymous: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.ListContributions(ctx, alice, personal.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil || len(page.Contributions) != 1 {
		t.Fatalf("planned = %+v, %v", page.Contributions, err)
	}
	planned := page.Contributions[0]
	if _, err := svc.ConfirmContribution(ctx, alice, planned.ID); err != nil {
		t.Fatal(err)
	}

	bobLedger, err := svc.ListLedger(ctx, bob, family.ID, "", finance.LedgerTransfer, "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	foundTarget := false
	for _, entry := range bobLedger.Entries {
		if entry.ContributionID != nil && *entry.ContributionID == planned.ID {
			foundTarget = true
			if entry.CreatedBy != nil {
				t.Fatalf("anonymous target ledger leaked the actor: %+v", entry)
			}
		}
	}
	if !foundTarget {
		t.Fatalf("target ledger entry missing: %+v", bobLedger.Entries)
	}

	aliceLedger, err := svc.ListLedger(ctx, alice, personal.ID, "", finance.LedgerTransfer, "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	foundSource := false
	for _, entry := range aliceLedger.Entries {
		if entry.ContributionID != nil && *entry.ContributionID == planned.ID {
			foundSource = true
			if entry.CreatedBy == nil || *entry.CreatedBy != reviewAliceID {
				t.Fatalf("source ledger lost the actor: %+v", entry)
			}
		}
	}
	if !foundSource {
		t.Fatalf("source ledger entry missing: %+v", aliceLedger.Entries)
	}
}

// Blocker 2: planned savings sourced by the period are allocated money.
func TestFinanceBudgetCountsPlannedSavings(t *testing.T) {
	svc, ctx := reviewService(t, "financebudgetsavings")
	alice := reviewPrincipal(reviewAliceID)
	today := contributionToday()

	workspace, err := svc.CreateWorkspace(ctx, alice, "Household", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Monthly", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Savings", ScheduleType: finance.ScheduleFixed,
		StartsOn: today, EndsOn: finance.TodayIn("Asia/Jakarta", time.Now()).AddDate(1, 0, 0).Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	periods, err := svc.ListPeriods(ctx, alice, sourcePlan.ID)
	if err != nil || len(periods) == 0 {
		t.Fatalf("periods = %+v, %v", periods, err)
	}
	period := periods[len(periods)-1]
	if _, err := svc.UpdatePlannedIncome(ctx, alice, period.ID, 1_000_000, period.Version); err != nil {
		t.Fatal(err)
	}
	category, err := svc.CreateCategory(ctx, alice, sourcePlan.ID, finance.CategoryInput{Name: "Living"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateBudgetLine(ctx, alice, period.ID, finance.BudgetLineInput{
		Kind: finance.LineExpense, CategoryID: &category.ID, AmountMinor: 400_000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		AmountMinor: 100_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkEnvelope,
		StartsOn: today,
	}); err != nil {
		t.Fatal(err)
	}

	budget, err := svc.GetBudget(ctx, alice, period.ID)
	if err != nil {
		t.Fatal(err)
	}
	if budget.PlannedSavingsMinor != 100_000 {
		t.Fatalf("planned savings = %d", budget.PlannedSavingsMinor)
	}
	if budget.Allocated != 500_000 || budget.Unallocated != 500_000 {
		t.Fatalf("allocated/unallocated = %d/%d, want 500000/500000", budget.Allocated, budget.Unallocated)
	}
}

// Blocker 3: a contribution generated before the target plan had periods is
// backfilled when the target is eventually ensured.
func TestFinanceTargetPeriodBackfill(t *testing.T) {
	svc, ctx := reviewService(t, "financebackfill")
	alice := reviewPrincipal(reviewAliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	sourceStart := today.AddDate(0, 0, -60)
	sourceEnd := today.AddDate(0, 6, 0)

	personal, err := svc.CreateWorkspace(ctx, alice, "Personal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	family, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, personal.ID, finance.PlanInput{
		Name: "Source fixed", ScheduleType: finance.ScheduleFixed,
		StartsOn: sourceStart.Format("2006-01-02"), EndsOn: sourceEnd.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, family.ID, finance.PlanInput{
		Name: "Target recurring", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: sourceStart.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		AmountMinor: 100_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkEnvelope,
		StartsOn: sourceStart.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}

	page, err := svc.ListContributions(ctx, alice, personal.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	nullFuture := 0
	for _, row := range page.Contributions {
		if row.DueOn.After(today) && row.TargetPeriodID == nil {
			nullFuture++
		}
	}
	if nullFuture == 0 {
		t.Fatalf("precondition failed: no future row with a NULL target period: %+v", page.Contributions)
	}

	if _, err := svc.EnsurePeriods(ctx, alice, targetPlan.ID, sourceEnd.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	page, err = svc.ListContributions(ctx, alice, personal.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var lastRow *finance.Contribution
	for i := range page.Contributions {
		row := &page.Contributions[i]
		if row.DueOn.Before(sourceStart) || row.DueOn.After(sourceEnd) {
			continue
		}
		if row.TargetPeriodID == nil {
			t.Fatalf("backfill missed %s: %+v", row.DueOn.Format("2006-01-02"), row)
		}
		lastRow = row
	}
	if lastRow == nil {
		t.Fatal("no contributions in the source plan range")
	}

	before, err := svc.GetBudget(ctx, alice, *lastRow.TargetPeriodID)
	if err != nil {
		t.Fatal(err)
	}
	if before.SavingsExpectedMinor != 100_000 {
		t.Fatalf("target expected = %d, want 100000", before.SavingsExpectedMinor)
	}
	if _, err := svc.ConfirmContribution(ctx, alice, lastRow.ID); err != nil {
		t.Fatal(err)
	}
	after, err := svc.GetBudget(ctx, alice, *lastRow.TargetPeriodID)
	if err != nil {
		t.Fatal(err)
	}
	if after.FundedMinor != 100_000 {
		t.Fatalf("target funded = %d, want 100000", after.FundedMinor)
	}
}

// Blocker 4: pause/unlink cancel only future planned rows; a past-due row
// stays confirmable and a future row on a non-active link is rejected.
func TestFinancePauseKeepsPastDueRows(t *testing.T) {
	svc, pool, ctx := reviewServicePool(t, "financepause")
	alice := reviewPrincipal(reviewAliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	start := today.AddDate(0, 0, -60)

	workspace, err := svc.CreateWorkspace(ctx, alice, "Household", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Target", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnsurePeriods(ctx, alice, sourcePlan.ID, today.AddDate(0, 2, 0).Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		AmountMinor: 10_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkEnvelope,
		StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := svc.ListContributions(ctx, alice, workspace.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var pastRow, futureRow *finance.Contribution
	for i := range before.Contributions {
		row := &before.Contributions[i]
		if row.DueOn.After(today) {
			futureRow = row
		} else {
			pastRow = row
		}
	}
	if pastRow == nil || futureRow == nil {
		t.Fatalf("precondition: need past and future rows, got %+v", before.Contributions)
	}
	futureDue := futureRow.DueOn
	paused := finance.LinkPaused
	pausedLink, err := svc.UpdateLink(ctx, alice, link.ID, finance.LinkPatch{Status: &paused}, link.Version)
	if err != nil {
		t.Fatal(err)
	}
	if pausedLink.Version != link.Version+1 {
		t.Fatalf("pause version = %d, want %d", pausedLink.Version, link.Version+1)
	}

	after, err := svc.ListContributions(ctx, alice, workspace.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	keptPast := false
	for _, row := range after.Contributions {
		if row.DueOn.After(today) {
			t.Fatalf("pause kept a future row: %+v", row)
		}
		if row.ID == pastRow.ID {
			keptPast = true
		}
	}
	if !keptPast {
		t.Fatalf("pause deleted the past-due row: %+v", after.Contributions)
	}
	confirmed, err := svc.ConfirmContribution(ctx, alice, pastRow.ID)
	if err != nil {
		t.Fatalf("past-due confirm on a paused link = %v", err)
	}
	if confirmed.Status != finance.ContributionConfirmed {
		t.Fatalf("past-due row = %+v", confirmed)
	}

	// Reinsert a future planned row directly: a non-active link must reject it.
	var sourcePeriod string
	if err := pool.QueryRow(ctx, `SELECT id FROM finance_plan_periods
		WHERE plan_id = $1::uuid AND starts_on > $2 ORDER BY starts_on LIMIT 1`,
		sourcePlan.ID, today).Scan(&sourcePeriod); err != nil {
		t.Fatal(err)
	}
	var futureID string
	if err := pool.QueryRow(ctx, `INSERT INTO finance_contributions
		(link_id, source_period_id, due_on, amount_minor, currency)
		VALUES ($1::uuid, $2::uuid, $3, 10000, 'IDR') RETURNING id`,
		link.ID, sourcePeriod, futureDue).Scan(&futureID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ConfirmContribution(ctx, alice, futureID); !errors.Is(err, finance.ErrConflict) {
		t.Fatalf("future confirm on a paused link = %v, want ErrConflict", err)
	}

	// Unlink is the same rule: future rows go, past rows stay.
	unlinkedLink, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		AmountMinor: 20_000, Cadence: finance.CadenceWeekly, Mode: finance.LinkEnvelope,
		StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Unlink(ctx, alice, unlinkedLink.ID); err != nil {
		t.Fatal(err)
	}
	unlinkedPage, err := svc.ListContributions(ctx, alice, workspace.ID, "", unlinkedLink.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	sawPast := false
	for _, row := range unlinkedPage.Contributions {
		if row.DueOn.After(today) {
			t.Fatalf("unlink kept a future row: %+v", row)
		}
		sawPast = true
	}
	if !sawPast {
		t.Fatalf("unlink deleted every row: %+v", unlinkedPage.Contributions)
	}
}

// Blocker 5: per-plan funded/expected keep confirmed history after unlink.
func TestFinanceOverviewKeepsUnlinkedHistory(t *testing.T) {
	svc, ctx := reviewService(t, "financeoverviewunlink")
	alice := reviewPrincipal(reviewAliceID)
	today := contributionToday()

	personal, err := svc.CreateWorkspace(ctx, alice, "Personal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	family, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, personal.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, family.ID, finance.PlanInput{
		Name: "Target", ScheduleType: finance.ScheduleFixed,
		StartsOn: today, EndsOn: finance.TodayIn("Asia/Jakarta", time.Now()).AddDate(1, 0, 0).Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	sourceBank, err := svc.CreateAccount(ctx, alice, personal.ID, finance.AccountInput{
		Name: "Personal bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	targetBank, err := svc.CreateAccount(ctx, alice, family.ID, finance.AccountInput{
		Name: "Family bank", Type: finance.AccountBank, Currency: "IDR",
	})
	if err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		SourceAccountID: sourceBank.ID, TargetAccountID: targetBank.ID,
		AmountMinor: 100_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkTransfer,
		StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.ListContributions(ctx, alice, personal.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil || len(page.Contributions) != 1 {
		t.Fatalf("planned = %+v, %v", page.Contributions, err)
	}
	if _, err := svc.ConfirmContribution(ctx, alice, page.Contributions[0].ID); err != nil {
		t.Fatal(err)
	}
	before, err := svc.WorkspaceOverview(ctx, alice, family.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := reviewPlanProgress(t, before, targetPlan.ID).FundedMinor; got != 100_000 {
		t.Fatalf("funded before unlink = %d", got)
	}
	if _, err := svc.Unlink(ctx, alice, link.ID); err != nil {
		t.Fatal(err)
	}
	after, err := svc.WorkspaceOverview(ctx, alice, family.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := reviewPlanProgress(t, after, targetPlan.ID).FundedMinor; got != 100_000 {
		t.Fatalf("funded after unlink = %d, want 100000", got)
	}
}

// Should-fix 6: a non-member gets 404 even when the row is already settled.
func TestFinanceConfirmNonMemberHidesSettledState(t *testing.T) {
	svc, pool, ctx := reviewServicePool(t, "financeconfirmnonmember")
	financeStore := finance.NewStore(pool)
	alice, bob, carol := reviewPrincipal(reviewAliceID), reviewPrincipal(reviewBobID), reviewPrincipal(reviewCarolID)
	today := contributionToday()

	personal, err := svc.CreateWorkspace(ctx, alice, "Personal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	family, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, personal.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	sourceBank, err := svc.CreateAccount(ctx, alice, personal.ID, finance.AccountInput{
		Name: "Personal bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	familyBank, err := svc.CreateAccount(ctx, alice, family.ID, finance.AccountInput{
		Name: "Family bank", Type: finance.AccountBank, Currency: "IDR",
	})
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := svc.CreateInvite(ctx, alice, family.ID, "bob", "member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcceptInvite(ctx, bob, invite.ID); err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkWorkspaceContribution, TargetWorkspace: family.ID,
		SourceAccountID: sourceBank.ID, TargetAccountID: familyBank.ID,
		AmountMinor: 10_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkTransfer,
		StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.ListContributions(ctx, alice, personal.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil || len(page.Contributions) != 1 {
		t.Fatalf("planned = %+v, %v", page.Contributions, err)
	}
	settled, err := svc.ConfirmContribution(ctx, alice, page.Contributions[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	// Bob is a target-only member; Carol is not a member of either workspace.
	for name, principal := range map[string]finance.Principal{"bob": bob, "carol": carol} {
		if _, err := svc.ConfirmContribution(ctx, principal, settled.ID); !errors.Is(err, finance.ErrNotFound) {
			t.Fatalf("%s settle = %v, want ErrNotFound (never the settled-state conflict)", name, err)
		}
	}
	// Direct reads are gated by live source-or-target membership too.
	if _, err := financeStore.GetContribution(ctx, settled.ID, reviewBobID); err != nil {
		t.Fatalf("target-only member read = %v", err)
	}
	if _, err := financeStore.GetContribution(ctx, settled.ID, reviewCarolID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member read = %v, want ErrNotFound", err)
	}
	// Archiving the target workspace removes target-side visibility.
	if err := svc.ArchiveWorkspace(ctx, alice, family.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := financeStore.GetContribution(ctx, settled.ID, reviewBobID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("target read after workspace archive = %v, want ErrNotFound", err)
	}
}

// Should-fix 3 + 7: auto-confirm pauses a link whose creator lost source
// access, cancels future rows, and bumps the version so stale CAS cannot
// reactivate it.
func TestFinanceAutoConfirmPausesLostSourceAccess(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financeautopause")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := reviewPrincipal(reviewAliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())

	personal, err := svc.CreateWorkspace(ctx, alice, "Personal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	family, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, personal.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, family.ID, finance.PlanInput{
		Name: "Target", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	sourceBank, err := svc.CreateAccount(ctx, alice, personal.ID, finance.AccountInput{
		Name: "Personal bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	targetBank, err := svc.CreateAccount(ctx, alice, family.ID, finance.AccountInput{
		Name: "Family bank", Type: finance.AccountBank, Currency: "IDR",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnsurePeriods(ctx, alice, sourcePlan.ID, today.AddDate(0, 2, 0).Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		SourceAccountID: sourceBank.ID, TargetAccountID: targetBank.ID,
		AmountMinor: 5_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkTransfer,
		StartsOn: today.Format("2006-01-02"), AutoConfirm: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The creator leaves the source workspace (a deleted membership, not a
	// removed identity — exactly what the auto scanner must detect).
	if _, err := pool.Exec(ctx,
		`DELETE FROM finance_workspace_members WHERE workspace_id = $1::uuid AND user_id = $2::uuid`,
		personal.ID, reviewAliceID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	var status string
	var version int
	if err := pool.QueryRow(ctx,
		`SELECT status, version FROM finance_plan_links WHERE id = $1::uuid`, link.ID).
		Scan(&status, &version); err != nil {
		t.Fatal(err)
	}
	if status != finance.LinkPaused {
		t.Fatalf("link status = %s, want paused", status)
	}
	if version != link.Version+1 {
		t.Fatalf("auto-pause version = %d, want %d", version, link.Version+1)
	}
	var futurePlanned int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM finance_contributions c
		  JOIN finance_plan_links l ON l.id = c.link_id
		  JOIN finance_plans p ON p.id = l.source_plan_id
		  JOIN finance_workspaces w ON w.id = p.workspace_id
		 WHERE c.link_id = $1::uuid AND c.status = 'planned'
		   AND c.due_on > (now() AT TIME ZONE w.timezone)::date`, link.ID).Scan(&futurePlanned); err != nil {
		t.Fatal(err)
	}
	if futurePlanned != 0 {
		t.Fatalf("auto-pause left %d future planned rows", futurePlanned)
	}
}

// Should-fix 4: the link insert and its first generation share one store
// transaction. A generation range that exceeds the due-date bound rolls the
// link row back instead of stranding an active link with no rows.
func TestFinanceCreateLinkIsAtomicOnGenerationFailure(t *testing.T) {
	svc, pool, ctx := reviewServicePool(t, "financelinkatomic")
	alice := reviewPrincipal(reviewAliceID)

	workspace, err := svc.CreateWorkspace(ctx, alice, "Household", "", "")
	if err != nil {
		t.Fatal(err)
	}
	const (
		sourcePlanID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		targetPlanID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	)
	if _, err := pool.Exec(ctx, `
		INSERT INTO finance_plans (id, workspace_id, name, schedule_type, starts_on, ends_on, currency)
		VALUES ($1::uuid, $2::uuid, 'Long source', 'fixed', '2000-01-01', '2200-01-01', 'IDR'),
		       ($3::uuid, $2::uuid, 'Long target', 'fixed', '2000-01-01', '2200-01-01', 'IDR')`,
		sourcePlanID, workspace.ID, targetPlanID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO finance_plan_periods (plan_id, starts_on, ends_on)
		VALUES ($1::uuid, '2000-01-01', '2200-01-01')`, sourcePlanID); err != nil {
		t.Fatal(err)
	}
	_, err = finance.NewStore(pool).CreateLink(ctx, reviewAliceID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, SourcePlanID: sourcePlanID,
		TargetPlanID: targetPlanID, TargetWorkspace: workspace.ID,
		AmountMinor: 1_000, Cadence: finance.CadenceWeekly, Mode: finance.LinkEnvelope,
		StartsOn: "2000-01-01",
	}, "IDR")
	if !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("oversized generation = %v, want ErrInvalid", err)
	}
	var links, rows int
	if err := pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM finance_plan_links WHERE source_plan_id = $1::uuid),
		       (SELECT count(*) FROM finance_contributions)`, sourcePlanID).Scan(&links, &rows); err != nil {
		t.Fatal(err)
	}
	if links != 0 || rows != 0 {
		t.Fatalf("failed generation left link=%d rows=%d, want 0/0", links, rows)
	}
}

// Should-fix 5: the generator takes the link row lock before inserting, so a
// concurrent pause/unlink serializes instead of leaving planned rows behind.
func TestFinanceGeneratorLocksLinkBeforeInserting(t *testing.T) {
	svc, pool, ctx := reviewServicePool(t, "financelinklock")
	alice := reviewPrincipal(reviewAliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())

	workspace, err := svc.CreateWorkspace(ctx, alice, "Household", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Target", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		AmountMinor: 10_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkEnvelope,
		StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}

	locker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Rollback(ctx)
	if _, err := locker.Exec(ctx,
		`SELECT id FROM finance_plan_links WHERE id = $1::uuid FOR UPDATE`, link.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, ensureErr := svc.EnsurePeriods(ctx, alice, sourcePlan.ID,
			today.AddDate(0, 2, 0).Format("2006-01-02"))
		done <- ensureErr
	}()
	select {
	case err := <-done:
		t.Fatalf("generator completed while the link row was locked: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := locker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("generator did not resume after the link lock released")
	}
}

// Blocker: archiving a target plan pauses incoming links immediately — no
// tick is needed. This pins the auto-confirm variant; the manual variant and
// the confirm-time guard live in TestFinanceArchiveTargetPlanPausesManualLink.
func TestFinanceAutoConfirmPausesArchivedTargetPlan(t *testing.T) {
	svc, ctx := reviewService(t, "financearchiveautopause")
	alice := reviewPrincipal(reviewAliceID)
	today := contributionToday()

	personal, err := svc.CreateWorkspace(ctx, alice, "Personal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	family, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, personal.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, family.ID, finance.PlanInput{
		Name: "Target", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	sourceBank, err := svc.CreateAccount(ctx, alice, personal.ID, finance.AccountInput{
		Name: "Personal bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	targetBank, err := svc.CreateAccount(ctx, alice, family.ID, finance.AccountInput{
		Name: "Family bank", Type: finance.AccountBank, Currency: "IDR",
	})
	if err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		SourceAccountID: sourceBank.ID, TargetAccountID: targetBank.ID,
		AmountMinor: 5_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkTransfer,
		StartsOn: today, AutoConfirm: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ArchivePlan(ctx, alice, targetPlan.ID); err != nil {
		t.Fatal(err)
	}
	// No Tick: ArchivePlan pauses the incoming link in its own transaction.
	links, err := svc.ListLinks(ctx, alice, sourcePlan.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundPaused := false
	for _, row := range links {
		if row.ID == link.ID {
			foundPaused = row.Status == finance.LinkPaused && row.Version == link.Version+1
		}
	}
	if !foundPaused {
		t.Fatalf("link targeting the archived plan not paused immediately: %+v", links)
	}
}

// Should-fix 2: archiving a source plan pauses its links and cancels future
// rows in the same transaction.
func TestFinanceArchivePlanPausesSourcedLinks(t *testing.T) {
	svc, pool, ctx := reviewServicePool(t, "financearchiveplan")
	alice := reviewPrincipal(reviewAliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())

	workspace, err := svc.CreateWorkspace(ctx, alice, "Household", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Target", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnsurePeriods(ctx, alice, sourcePlan.ID, today.AddDate(0, 2, 0).Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		AmountMinor: 10_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkEnvelope,
		StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ArchivePlan(ctx, alice, sourcePlan.ID); err != nil {
		t.Fatal(err)
	}
	// ListLinks re-resolves the source plan and refuses an archived plan, so
	// assert the lifecycle rows directly.
	var archivedStatus string
	var archivedVersion int
	if err := pool.QueryRow(ctx,
		`SELECT status, version FROM finance_plan_links WHERE id = $1::uuid`, link.ID).
		Scan(&archivedStatus, &archivedVersion); err != nil {
		t.Fatal(err)
	}
	if archivedStatus != finance.LinkPaused {
		t.Fatalf("archived plan link status = %s, want paused", archivedStatus)
	}
	if archivedVersion != link.Version+1 {
		t.Fatalf("archived plan link version = %d, want %d", archivedVersion, link.Version+1)
	}
	page, err := svc.ListContributions(ctx, alice, workspace.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range page.Contributions {
		if row.DueOn.After(today) {
			t.Fatalf("archive kept a future planned row: %+v", row)
		}
	}
}

// Should-fix 2: archiving a workspace pauses links targeting it and cancels
// their future rows.
func TestFinanceArchiveTargetWorkspacePausesLinks(t *testing.T) {
	svc, pool, ctx := reviewServicePool(t, "financearchiveworkspace")
	alice := reviewPrincipal(reviewAliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())

	personal, err := svc.CreateWorkspace(ctx, alice, "Personal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	family, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, personal.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, family.ID, finance.PlanInput{
		Name: "Target", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnsurePeriods(ctx, alice, sourcePlan.ID, today.AddDate(0, 2, 0).Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		AmountMinor: 10_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkEnvelope,
		StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// The same workspace as SOURCE must pause too.
	familySourcePlan, err := svc.CreatePlan(ctx, alice, family.ID, finance.PlanInput{
		Name: "Family source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	personalTargetPlan, err := svc.CreatePlan(ctx, alice, personal.ID, finance.PlanInput{
		Name: "Personal target", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnsurePeriods(ctx, alice, familySourcePlan.ID, today.AddDate(0, 2, 0).Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	sourcedLink, err := svc.CreateLink(ctx, alice, familySourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: personalTargetPlan.ID,
		AmountMinor: 30_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkEnvelope,
		StartsOn: today.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ArchiveWorkspace(ctx, alice, family.ID); err != nil {
		t.Fatal(err)
	}
	links, err := svc.ListLinks(ctx, alice, sourcePlan.ID)
	if err != nil {
		t.Fatal(err)
	}
	var archivedLink *finance.PlanLink
	for i := range links {
		if links[i].ID == link.ID {
			archivedLink = &links[i]
		}
	}
	if archivedLink == nil {
		t.Fatal("link missing after workspace archive")
	}
	if archivedLink.Status != finance.LinkPaused {
		t.Fatalf("archived workspace link status = %s, want paused", archivedLink.Status)
	}
	if archivedLink.Version != link.Version+1 {
		t.Fatalf("archived workspace link version = %d, want %d", archivedLink.Version, link.Version+1)
	}
	page, err := svc.ListContributions(ctx, alice, personal.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range page.Contributions {
		if row.DueOn.After(today) {
			t.Fatalf("workspace archive kept a future planned row: %+v", row)
		}
	}
	var sourcedStatus string
	var sourcedVersion int
	if err := pool.QueryRow(ctx,
		`SELECT status, version FROM finance_plan_links WHERE id = $1::uuid`, sourcedLink.ID).
		Scan(&sourcedStatus, &sourcedVersion); err != nil {
		t.Fatal(err)
	}
	if sourcedStatus != finance.LinkPaused || sourcedVersion != sourcedLink.Version+1 {
		t.Fatalf("source-side link = %s v%d, want paused v%d",
			sourcedStatus, sourcedVersion, sourcedLink.Version+1)
	}
	var sourcedFuture int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM finance_contributions
		 WHERE link_id = $1::uuid AND status = 'planned' AND due_on > $2::date`,
		sourcedLink.ID, today).Scan(&sourcedFuture); err != nil {
		t.Fatal(err)
	}
	if sourcedFuture != 0 {
		t.Fatalf("source-side archive kept %d future rows", sourcedFuture)
	}
}

// Blocker regression: a MANUAL (non-auto) link targeting a plan is paused by
// the target plan's archive itself, with no tick. Neither its future row nor a
// manually reinserted one may settle into the archived envelope.
func TestFinanceArchiveTargetPlanPausesManualLink(t *testing.T) {
	svc, pool, ctx := reviewServicePool(t, "financetargetarchivemanual")
	alice := reviewPrincipal(reviewAliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	start := today.AddDate(0, 0, -60)

	personal, err := svc.CreateWorkspace(ctx, alice, "Personal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	family, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, personal.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, family.ID, finance.PlanInput{
		Name: "Target", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	sourceBank, err := svc.CreateAccount(ctx, alice, personal.ID, finance.AccountInput{
		Name: "Personal bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	targetBank, err := svc.CreateAccount(ctx, alice, family.ID, finance.AccountInput{
		Name: "Family bank", Type: finance.AccountBank, Currency: "IDR",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnsurePeriods(ctx, alice, sourcePlan.ID,
		today.AddDate(0, 2, 0).Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		SourceAccountID: sourceBank.ID, TargetAccountID: targetBank.ID,
		AmountMinor: 10_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkTransfer,
		StartsOn: start.Format("2006-01-02"), AutoConfirm: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.ListContributions(ctx, alice, personal.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var pastRow, futureRow *finance.Contribution
	for i := range page.Contributions {
		row := &page.Contributions[i]
		if row.DueOn.After(today) {
			if futureRow == nil {
				futureRow = row
			}
		} else if pastRow == nil {
			pastRow = row
		}
	}
	if pastRow == nil || futureRow == nil {
		t.Fatalf("precondition: need past and future rows, got %+v", page.Contributions)
	}
	sourceBefore, err := svc.GetAccount(ctx, alice, sourceBank.ID)
	if err != nil {
		t.Fatal(err)
	}
	targetBefore, err := svc.GetAccount(ctx, alice, targetBank.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := svc.ArchivePlan(ctx, alice, targetPlan.ID); err != nil {
		t.Fatal(err)
	}
	// No Tick: target-side archiving pauses incoming links immediately.
	var status string
	var version int
	if err := pool.QueryRow(ctx,
		`SELECT status, version FROM finance_plan_links WHERE id = $1::uuid`, link.ID).
		Scan(&status, &version); err != nil {
		t.Fatal(err)
	}
	if status != finance.LinkPaused || version != link.Version+1 {
		t.Fatalf("incoming manual link = %s v%d, want paused v%d", status, version, link.Version+1)
	}
	var futurePlanned int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM finance_contributions
		 WHERE link_id = $1::uuid AND status = 'planned' AND due_on > $2::date`,
		link.ID, today).Scan(&futurePlanned); err != nil {
		t.Fatal(err)
	}
	if futurePlanned != 0 {
		t.Fatalf("target-plan archive kept %d future planned rows", futurePlanned)
	}
	// Reactivation cannot reopen an archived target endpoint.
	active := finance.LinkActive
	if _, err := svc.UpdateLink(ctx, alice, link.ID,
		finance.LinkPatch{Status: &active}, version); !errors.Is(err, finance.ErrConflict) {
		t.Fatalf("reactivating a link to an archived target = %v, want ErrConflict", err)
	}
	if _, err := svc.ConfirmContribution(ctx, alice, futureRow.ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("confirm of the deleted future row = %v, want ErrNotFound", err)
	}
	// A past-due row survives the pause, but still may not settle into the
	// archived target envelope.
	if _, err := svc.ConfirmContribution(ctx, alice, pastRow.ID); !errors.Is(err, finance.ErrConflict) {
		t.Fatalf("past-due confirm into an archived target = %v, want ErrConflict", err)
	}

	// Defense in depth: a future row manually reinserted after the archive is
	// rejected even though the plan/period ids are otherwise valid.
	var manualID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO finance_contributions
		       (link_id, source_period_id, due_on, amount_minor, currency)
		VALUES ($1::uuid, $2::uuid, $3, $4, 'IDR')
		RETURNING id`, link.ID, futureRow.SourcePeriodID, futureRow.DueOn, link.AmountMinor).
		Scan(&manualID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ConfirmContribution(ctx, alice, manualID); !errors.Is(err, finance.ErrConflict) {
		t.Fatalf("manual future row into an archived target = %v, want ErrConflict", err)
	}

	sourceAfter, err := svc.GetAccount(ctx, alice, sourceBank.ID)
	if err != nil {
		t.Fatal(err)
	}
	targetAfter, err := svc.GetAccount(ctx, alice, targetBank.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sourceAfter.BalanceMinor != sourceBefore.BalanceMinor ||
		targetAfter.BalanceMinor != targetBefore.BalanceMinor {
		t.Fatalf("rejected confirms moved money: source %d→%d, target %d→%d",
			sourceBefore.BalanceMinor, sourceAfter.BalanceMinor,
			targetBefore.BalanceMinor, targetAfter.BalanceMinor)
	}
}

// Blocker regression: a future-start AUTO link has no due row to drive the
// scanner, so the target plan's archive must pause it directly (no tick).
func TestFinanceArchiveTargetPlanPausesFutureAutoLink(t *testing.T) {
	svc, pool, ctx := reviewServicePool(t, "financetargetarchiveauto")
	alice := reviewPrincipal(reviewAliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	start := today.AddDate(0, 0, -30)
	futureStart := today.AddDate(0, 0, 15)

	workspace, err := svc.CreateWorkspace(ctx, alice, "Household", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Target", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		AmountMinor: 5_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkEnvelope,
		StartsOn: futureStart.Format("2006-01-02"), AutoConfirm: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.ListContributions(ctx, alice, workspace.ID, "", link.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Contributions) != 1 || !page.Contributions[0].DueOn.After(today) {
		t.Fatalf("precondition: future auto link rows = %+v", page.Contributions)
	}

	if err := svc.ArchivePlan(ctx, alice, targetPlan.ID); err != nil {
		t.Fatal(err)
	}
	var status string
	var version int
	if err := pool.QueryRow(ctx,
		`SELECT status, version FROM finance_plan_links WHERE id = $1::uuid`, link.ID).
		Scan(&status, &version); err != nil {
		t.Fatal(err)
	}
	if status != finance.LinkPaused || version != link.Version+1 {
		t.Fatalf("future auto link = %s v%d, want paused v%d", status, version, link.Version+1)
	}
	var planned int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM finance_contributions
		 WHERE link_id = $1::uuid AND status = 'planned'`, link.ID).Scan(&planned); err != nil {
		t.Fatal(err)
	}
	if planned != 0 {
		t.Fatalf("future auto link kept %d planned rows", planned)
	}
}

// Past-due unsettled rows stay confirmable after the link is completed or
// unlinked: only FUTURE rows are cancelled.
func TestFinancePastDueConfirmOnCompletedAndUnlinked(t *testing.T) {
	svc, ctx := reviewService(t, "financepastdue")
	alice := reviewPrincipal(reviewAliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	start := today.AddDate(0, 0, -40)

	workspace, err := svc.CreateWorkspace(ctx, alice, "Household", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	targetPlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Target", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnsurePeriods(ctx, alice, sourcePlan.ID,
		today.AddDate(0, 1, 0).Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}

	completedLink, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		AmountMinor: 10_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkEnvelope,
		StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	completedPage, err := svc.ListContributions(ctx, alice, workspace.ID, "", completedLink.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var completedPast *finance.Contribution
	for i := range completedPage.Contributions {
		if !completedPage.Contributions[i].DueOn.After(today) {
			completedPast = &completedPage.Contributions[i]
			break
		}
	}
	if completedPast == nil {
		t.Fatalf("precondition: no past-due row on the completed link: %+v", completedPage.Contributions)
	}
	completed := finance.LinkCompleted
	if _, err := svc.UpdateLink(ctx, alice, completedLink.ID,
		finance.LinkPatch{Status: &completed}, completedLink.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ConfirmContribution(ctx, alice, completedPast.ID); err != nil {
		t.Fatalf("past-due confirm on a completed link = %v", err)
	}

	unlinkedLink, err := svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
		AmountMinor: 20_000, Cadence: finance.CadenceWeekly, Mode: finance.LinkEnvelope,
		StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	unlinkedPage, err := svc.ListContributions(ctx, alice, workspace.ID, "", unlinkedLink.ID, "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var unlinkedPast *finance.Contribution
	for i := range unlinkedPage.Contributions {
		if !unlinkedPage.Contributions[i].DueOn.After(today) {
			unlinkedPast = &unlinkedPage.Contributions[i]
			break
		}
	}
	if unlinkedPast == nil {
		t.Fatalf("precondition: no past-due row on the unlinked link: %+v", unlinkedPage.Contributions)
	}
	if _, err := svc.Unlink(ctx, alice, unlinkedLink.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ConfirmContribution(ctx, alice, unlinkedPast.ID); err != nil {
		t.Fatalf("past-due confirm on an unlinked link = %v", err)
	}
}

// Create/archive race: either the create sees the archived target plan and
// fails, or it wins and the archive's pause sweep catches the new link. There
// must never be an active link or a future planned row into the archived plan.
func TestFinanceCreateLinkArchiveTargetPlanRace(t *testing.T) {
	svc, pool, ctx := reviewServicePool(t, "financetargetarchiverace")
	alice := reviewPrincipal(reviewAliceID)
	today := finance.TodayIn("Asia/Jakarta", time.Now())
	start := today.AddDate(0, 0, -60)

	workspace, err := svc.CreateWorkspace(ctx, alice, "Household", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sourcePlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
		Name: "Source", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: start.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnsurePeriods(ctx, alice, sourcePlan.ID,
		today.AddDate(0, 2, 0).Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}

	for iteration := 0; iteration < 6; iteration++ {
		targetPlan, err := svc.CreatePlan(ctx, alice, workspace.ID, finance.PlanInput{
			Name: fmt.Sprintf("Target %d", iteration), ScheduleType: finance.ScheduleRecurring,
			Recurrence: finance.RecurMonthly, StartsOn: start.Format("2006-01-02"),
		})
		if err != nil {
			t.Fatal(err)
		}

		gate := make(chan struct{})
		var wait sync.WaitGroup
		var link finance.PlanLink
		var createErr, archiveErr error
		wait.Add(2)
		go func() {
			defer wait.Done()
			<-gate
			link, createErr = svc.CreateLink(ctx, alice, sourcePlan.ID, finance.LinkInput{
				Purpose: finance.LinkPlanFunding, TargetPlanID: targetPlan.ID,
				AmountMinor: 7_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkEnvelope,
				StartsOn: start.Format("2006-01-02"),
			})
		}()
		go func() {
			defer wait.Done()
			<-gate
			archiveErr = svc.ArchivePlan(ctx, alice, targetPlan.ID)
		}()
		close(gate)
		wait.Wait()

		if archiveErr != nil {
			t.Fatalf("iteration %d: archive = %v", iteration, archiveErr)
		}
		if createErr != nil {
			if !errors.Is(createErr, finance.ErrNotFound) &&
				!errors.Is(createErr, finance.ErrConflict) &&
				!errors.Is(createErr, finance.ErrInvalid) {
				t.Fatalf("iteration %d: create = %v", iteration, createErr)
			}
		} else {
			var status string
			var version int
			if err := pool.QueryRow(ctx,
				`SELECT status, version FROM finance_plan_links WHERE id = $1::uuid`, link.ID).
				Scan(&status, &version); err != nil {
				t.Fatal(err)
			}
			if status != finance.LinkPaused || version != link.Version+1 {
				t.Fatalf("iteration %d: racing create link = %s v%d, want paused v%d",
					iteration, status, version, link.Version+1)
			}
		}
		var active int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM finance_plan_links
			 WHERE target_plan_id = $1::uuid AND status = 'active'`,
			targetPlan.ID).Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active != 0 {
			t.Fatalf("iteration %d: archived target plan kept %d active incoming links", iteration, active)
		}
		var futurePlanned int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM finance_contributions c
			  JOIN finance_plan_links l ON l.id = c.link_id
			 WHERE l.target_plan_id = $1::uuid AND c.status = 'planned'
			   AND c.due_on > $2::date`, targetPlan.ID, today).Scan(&futurePlanned); err != nil {
			t.Fatal(err)
		}
		if futurePlanned != 0 {
			t.Fatalf("iteration %d: archived target plan kept %d future planned rows", iteration, futurePlanned)
		}
	}
}
