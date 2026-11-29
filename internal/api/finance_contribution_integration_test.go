package api_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
	"github.com/kanatabi/lumen/internal/store"
)

func contributionToday() string {
	return finance.TodayIn("Asia/Jakarta", time.Now()).Format("2006-01-02")
}

func TestFinanceContributionLifecycle(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financecontribution")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const (
		aliceID = "11111111-1111-1111-1111-111111111111"
		bobID   = "22222222-2222-2222-2222-222222222222"
	)
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := finance.Principal{ID: aliceID, Scopes: []string{
		scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinancePlanWrite,
		scopes.FinanceBudgetWrite, scopes.FinanceContributionWrite,
	}}
	bob := finance.Principal{ID: bobID, Scopes: []string{
		scopes.FinanceRead, scopes.FinanceContributionRead, scopes.FinanceContributionWrite,
	}}
	today := contributionToday()
	todayDate := finance.TodayIn("Asia/Jakarta", time.Now())
	anchor := todayDate.AddDate(0, -2, 0).Format("2006-01-02")

	personal, err := svc.CreateWorkspace(ctx, alice, "Personal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	personalPlan, err := svc.CreatePlan(ctx, alice, personal.ID, finance.PlanInput{
		Name: "Personal Monthly", ScheduleType: finance.ScheduleRecurring,
		Recurrence: finance.RecurMonthly, StartsOn: anchor,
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
	familyPlan, err := svc.CreatePlan(ctx, alice, family.ID, finance.PlanInput{
		Name: "Family Vacation", ScheduleType: finance.ScheduleFixed,
		StartsOn: anchor, EndsOn: todayDate.AddDate(1, 0, 0).Format("2006-01-02"),
	})
	if err != nil {
		t.Fatal(err)
	}
	familySavings, err := svc.CreateAccount(ctx, alice, family.ID, finance.AccountInput{
		Name: "Family savings", Type: finance.AccountBank, Currency: "IDR",
	})
	if err != nil {
		t.Fatal(err)
	}
	familyBank, err := svc.CreateAccount(ctx, alice, family.ID, finance.AccountInput{
		Name: "Family operating", Type: finance.AccountBank, Currency: "IDR",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Plan funding: personal plan → family plan, transfer, one instalment today.
	link, err := svc.CreateLink(ctx, alice, personalPlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: familyPlan.ID,
		SourceAccountID: personalBank.ID, TargetAccountID: familySavings.ID,
		AmountMinor: 100_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkTransfer,
		StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	if link.Status != finance.LinkActive || link.SourcePlanName != "Personal Monthly" ||
		link.TargetPlanName == nil || *link.TargetPlanName != "Family Vacation" {
		t.Fatalf("link = %+v", link)
	}
	page, err := svc.ListContributions(ctx, alice, personal.ID, personalPlan.ID, link.ID, "", "", "", "", "", "", 0)
	if err != nil || len(page.Contributions) != 1 {
		t.Fatalf("planned contributions = %+v, %v", page, err)
	}
	planned := page.Contributions[0]
	if planned.Status != finance.ContributionPlanned || planned.AmountMinor != 100_000 ||
		planned.DueOn.Format("2006-01-02") != today || !planned.SourceAccess {
		t.Fatalf("planned = %+v", planned)
	}
	personalBudget, err := svc.GetBudget(ctx, alice, planned.SourcePeriodID)
	if err != nil {
		t.Fatal(err)
	}
	if personalBudget.PlannedSavingsMinor != 100_000 {
		t.Fatalf("source reserve = %d", personalBudget.PlannedSavingsMinor)
	}
	confirmed, err := svc.ConfirmContribution(ctx, alice, planned.ID)
	if err != nil {
		t.Fatal(err)
	}
	if confirmed.Status != finance.ContributionConfirmed || confirmed.SourceEntryID == nil ||
		confirmed.TargetEntryID == nil {
		t.Fatalf("confirmed = %+v", confirmed)
	}
	personalBank, _ = svc.GetAccount(ctx, alice, personalBank.ID)
	familySavings, _ = svc.GetAccount(ctx, alice, familySavings.ID)
	if personalBank.BalanceMinor != 900_000 || familySavings.BalanceMinor != 100_000 {
		t.Fatalf("balances = %d / %d", personalBank.BalanceMinor, familySavings.BalanceMinor)
	}
	personalBudget, _ = svc.GetBudget(ctx, alice, planned.SourcePeriodID)
	if personalBudget.PlannedSavingsMinor != 100_000 {
		t.Fatalf("confirmed source reserve = %d", personalBudget.PlannedSavingsMinor)
	}
	if confirmed.TargetPeriodID == nil {
		t.Fatal("target period not resolved")
	}
	targetBudget, err := svc.GetBudget(ctx, alice, *confirmed.TargetPeriodID)
	if err != nil {
		t.Fatal(err)
	}
	if targetBudget.FundedMinor != 100_000 || targetBudget.SavingsExpectedMinor != 100_000 {
		t.Fatalf("target funded = %d expected = %d", targetBudget.FundedMinor, targetBudget.SavingsExpectedMinor)
	}
	ledger, err := svc.ListLedger(ctx, alice, personal.ID, "", finance.LedgerTransfer, "", "", "", 0)
	if err != nil || len(ledger.Entries) != 1 || ledger.Entries[0].ContributionID == nil {
		t.Fatalf("source ledger = %+v, %v", ledger, err)
	}
	if _, err := svc.Unlink(ctx, alice, link.ID); err != nil {
		t.Fatal(err)
	}
	// Confirmed history survives unlink.
	page, _ = svc.ListContributions(ctx, alice, personal.ID, "", link.ID, "", "", "", "", "", "", 0)
	if len(page.Contributions) != 1 || page.Contributions[0].Status != finance.ContributionConfirmed {
		t.Fatalf("history after unlink = %+v", page.Contributions)
	}

	// Envelope plan funding moves no money.
	envelope, err := svc.CreateLink(ctx, alice, personalPlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: familyPlan.ID,
		AmountMinor: 50_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkEnvelope,
		StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	envelopePage, _ := svc.ListContributions(ctx, alice, personal.ID, "", envelope.ID, "", "", "", "", "", "", 0)
	if len(envelopePage.Contributions) != 1 {
		t.Fatalf("envelope planned = %+v", envelopePage.Contributions)
	}
	beforePersonal, _ := svc.GetAccount(ctx, alice, personalBank.ID)
	envConfirmed, err := svc.ConfirmContribution(ctx, alice, envelopePage.Contributions[0].ID)
	if err != nil || envConfirmed.SourceEntryID != nil {
		t.Fatalf("envelope confirm = %+v, %v", envConfirmed, err)
	}
	afterPersonal, _ := svc.GetAccount(ctx, alice, personalBank.ID)
	if afterPersonal.BalanceMinor != beforePersonal.BalanceMinor {
		t.Fatalf("envelope moved balance %d → %d", beforePersonal.BalanceMinor, afterPersonal.BalanceMinor)
	}

	// Workspace contribution: family overview expected/actual; skip releases.
	workspaceLink, err := svc.CreateLink(ctx, alice, personalPlan.ID, finance.LinkInput{
		Purpose: finance.LinkWorkspaceContribution, TargetWorkspace: family.ID,
		SourceAccountID: personalBank.ID, TargetAccountID: familyBank.ID,
		AmountMinor: 20_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkTransfer,
		StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	familyPage, _ := svc.ListContributions(ctx, alice, family.ID, "", workspaceLink.ID, "", "", "", "", "", "", 0)
	if len(familyPage.Contributions) != 1 {
		t.Fatalf("workspace contribution = %+v", familyPage.Contributions)
	}
	// Anonymous hides the contributor from a target-only member.
	anonymous, err := svc.CreateLink(ctx, alice, personalPlan.ID, finance.LinkInput{
		Purpose: finance.LinkWorkspaceContribution, TargetWorkspace: family.ID,
		SourceAccountID: personalBank.ID, TargetAccountID: familyBank.ID,
		AmountMinor: 10_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkTransfer,
		StartsOn: today, Anonymous: true,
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
	bobPage, err := svc.ListContributions(ctx, bob, family.ID, "", "", "", "", "", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range bobPage.Contributions {
		if row.Anonymous && row.CreatedBy != nil {
			t.Fatalf("anonymous contributor leaked: %+v", row)
		}
	}
	alicePage, _ := svc.ListContributions(ctx, alice, family.ID, "", anonymous.ID, "", "", "", "", "", "", 0)
	if len(alicePage.Contributions) != 1 || alicePage.Contributions[0].CreatedBy == nil {
		t.Fatalf("source view lost the contributor: %+v", alicePage.Contributions)
	}
	overview, err := svc.WorkspaceOverview(ctx, alice, family.ID)
	if err != nil || overview.ExpectedMinor != 30_000 || overview.ActualMinor != 0 || overview.ActiveLinks != 2 {
		t.Fatalf("overview before confirm = %+v, %v", overview, err)
	}
	if _, err := svc.ConfirmContribution(ctx, alice, familyPage.Contributions[0].ID); err != nil {
		t.Fatal(err)
	}
	overview, _ = svc.WorkspaceOverview(ctx, alice, family.ID)
	if overview.ExpectedMinor != 30_000 || overview.ActualMinor != 20_000 {
		t.Fatalf("overview after confirm = %+v", overview)
	}
	// Skip releases the other workspace contribution.
	anonymousPage, _ := svc.ListContributions(ctx, alice, family.ID, "", anonymous.ID, "", "", "", "", "", "", 0)
	if _, err := svc.SkipContribution(ctx, alice, anonymousPage.Contributions[0].ID); err != nil {
		t.Fatal(err)
	}
	overview, _ = svc.WorkspaceOverview(ctx, alice, family.ID)
	if overview.ExpectedMinor != 20_000 || overview.ActualMinor != 20_000 {
		t.Fatalf("overview after skip = %+v", overview)
	}

	// Auto-confirm: due auto link confirms once; a second tick is a no-op.
	auto, err := svc.CreateLink(ctx, alice, personalPlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: familyPlan.ID,
		SourceAccountID: personalBank.ID, TargetAccountID: familySavings.ID,
		AmountMinor: 3_000, Cadence: finance.CadenceMonthly, Mode: finance.LinkTransfer,
		StartsOn: today, AutoConfirm: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	autoConfirmed := func() int {
		page, err := svc.ListContributions(ctx, alice, personal.ID, "", auto.ID, "", "", "", "", "", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, row := range page.Contributions {
			if row.DueOn.Format("2006-01-02") == today {
				if row.Status != finance.ContributionConfirmed {
					t.Fatalf("due auto row = %+v", row)
				}
				count++
			}
		}
		return count
	}
	if got := autoConfirmed(); got != 1 {
		t.Fatalf("auto confirmed today = %d", got)
	}
	if _, err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := autoConfirmed(); got != 1 {
		t.Fatalf("auto re-ran = %d", got)
	}

	// Pause deletes FUTURE planned rows only; a row due today stays.
	pausedLink, err := svc.CreateLink(ctx, alice, personalPlan.ID, finance.LinkInput{
		Purpose: finance.LinkPlanFunding, TargetPlanID: familyPlan.ID,
		SourceAccountID: personalBank.ID, TargetAccountID: familySavings.ID,
		AmountMinor: 4_000, Cadence: finance.CadenceWeekly, Mode: finance.LinkTransfer,
		StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	paused := finance.LinkPaused
	if _, err := svc.UpdateLink(ctx, alice, pausedLink.ID, finance.LinkPatch{Status: &paused}, pausedLink.Version); err != nil {
		t.Fatal(err)
	}
	pausedPage, _ := svc.ListContributions(ctx, alice, personal.ID, "", pausedLink.ID, "", "", "", "", "", "", 0)
	if len(pausedPage.Contributions) != 1 || pausedPage.Contributions[0].DueOn.After(todayDate) {
		t.Fatalf("pause kept only past-due rows? %+v", pausedPage.Contributions)
	}

	// A workspace contribution cannot be an envelope.
	if _, err := svc.CreateLink(ctx, alice, personalPlan.ID, finance.LinkInput{
		Purpose: finance.LinkWorkspaceContribution, TargetWorkspace: family.ID,
		AmountMinor: 1_000, Cadence: finance.CadenceOneOff, Mode: finance.LinkEnvelope,
		StartsOn: today,
	}); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("workspace envelope = %v", err)
	}

	// Losing target access pauses the link and denies confirmation.
	lost, err := svc.CreateLink(ctx, alice, personalPlan.ID, finance.LinkInput{
		Purpose: finance.LinkWorkspaceContribution, TargetWorkspace: family.ID,
		SourceAccountID: personalBank.ID, TargetAccountID: familyBank.ID,
		AmountMinor: 5_000, Cadence: finance.CadenceQuarterly, Mode: finance.LinkTransfer,
		StartsOn: today,
	})
	if err != nil {
		t.Fatal(err)
	}
	adminRole := "admin"
	if _, err := svc.SetMemberRole(ctx, alice, family.ID, bobID, adminRole); err != nil {
		t.Fatal(err)
	}
	if err := svc.RemoveMember(ctx, alice, family.ID, aliceID); err != nil {
		t.Fatal(err)
	}
	lostPage, _ := svc.ListContributions(ctx, alice, personal.ID, "", lost.ID, "", "", "", "", "", "", 0)
	if len(lostPage.Contributions) != 1 {
		t.Fatalf("lost link planned = %+v", lostPage.Contributions)
	}
	if _, err := svc.ConfirmContribution(ctx, alice, lostPage.Contributions[0].ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("lost-access confirm = %v", err)
	}
	lostLink, err := svc.ListLinks(ctx, alice, personalPlan.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundPaused := false
	for _, row := range lostLink {
		if row.ID == lost.ID {
			foundPaused = row.Status == finance.LinkPaused
		}
	}
	if !foundPaused {
		t.Fatalf("lost link not paused: %+v", lostLink)
	}
}
