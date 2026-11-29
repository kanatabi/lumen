package finance

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// The expenses service: basket validation, plan/period derivation, totals,
// and the ledger/balance transaction seam. Plan and period are immutable on
// an existing expense; a date change may move it within the same plan.

func (s *Service) ListExpenses(ctx context.Context, principal Principal, workspaceID, planID, periodID, categoryID, accountID, query, from, to, cursor string, limit int) ([]Expense, string, error) {
	if err := s.storeReady(); err != nil {
		return nil, "", err
	}
	if _, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID); err != nil {
		return nil, "", err
	}
	if from != "" {
		if _, err := parsePlanDate(from); err != nil {
			return nil, "", err
		}
	}
	if to != "" {
		if _, err := parsePlanDate(to); err != nil {
			return nil, "", err
		}
	}
	return s.store.ListExpenses(ctx, workspaceID, principal.ID, planID, periodID, categoryID,
		accountID, query, from, to, cursor, limit)
}

// ListPeriodExpenses is the plan-period slice of the ledger list.
func (s *Service) ListPeriodExpenses(ctx context.Context, principal Principal, periodID, query, cursor string, limit int) ([]Expense, string, error) {
	if err := s.storeReady(); err != nil {
		return nil, "", err
	}
	period, _, err := s.store.GetPeriod(ctx, periodID, principal.ID)
	if err != nil {
		return nil, "", err
	}
	plan, err := s.store.GetPlan(ctx, period.PlanID, principal.ID)
	if err != nil {
		return nil, "", err
	}
	return s.ListExpenses(ctx, principal, plan.WorkspaceID, period.PlanID, period.ID, "", "", query, "", "", cursor, limit)
}

func (s *Service) GetExpense(ctx context.Context, principal Principal, expenseID string) (Expense, error) {
	if err := s.storeReady(); err != nil {
		return Expense{}, err
	}
	return s.store.GetExpenseByID(ctx, principal.ID, expenseID)
}

// CreateExpense validates the basket, ensures the plan period exists, and
// writes expense/items/ledger/balance atomically.
func (s *Service) CreateExpense(ctx context.Context, principal Principal, input ExpenseInput) (Expense, bool, error) {
	if err := s.storeReady(); err != nil {
		return Expense{}, false, err
	}
	if err := s.requireMoneyWrite(principal); err != nil {
		return Expense{}, false, err
	}
	if err := validClientID(input.ClientID); err != nil {
		return Expense{}, false, err
	}
	if len(input.Items) == 0 {
		return Expense{}, false, fmt.Errorf("%w: an expense needs at least one item", ErrInvalid)
	}
	plan, err := s.store.GetPlan(ctx, input.PlanID, principal.ID)
	if err != nil {
		return Expense{}, false, err
	}
	workspaceID := plan.WorkspaceID
	account, err := s.store.GetAccount(ctx, input.AccountID, principal.ID)
	if err != nil {
		return Expense{}, false, err
	}
	if account.WorkspaceID != workspaceID {
		return Expense{}, false, ErrNotFound
	}
	occurred, err := s.expenseDate(ctx, principal, workspaceID, input.OccurredOn)
	if err != nil {
		return Expense{}, false, err
	}
	workspace, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID)
	if err != nil {
		return Expense{}, false, err
	}
	through := TodayIn(workspace.Timezone, time.Now())
	if occurred.After(through) {
		through = occurred
	}
	if _, err := s.store.EnsurePeriods(ctx, plan.ID, through); err != nil {
		return Expense{}, false, err
	}
	periodID, err := s.store.PeriodForDate(ctx, plan.ID, occurred)
	if err != nil {
		return Expense{}, false, fmt.Errorf("%w: the date is outside the plan", ErrInvalid)
	}
	input.OccurredOn = occurred.Format("2006-01-02")
	return s.store.CreateExpense(ctx, workspaceID, principal.ID, input, input.Items, periodID)
}

// UpdateExpense edits an existing basket; the plan is immutable, the period
// may move when the date does.
func (s *Service) UpdateExpense(ctx context.Context, principal Principal, expenseID string, patch ExpensePatch, expectedVersion int) (Expense, error) {
	if err := s.storeReady(); err != nil {
		return Expense{}, err
	}
	if err := s.requireMoneyWrite(principal); err != nil {
		return Expense{}, err
	}
	if expectedVersion <= 0 {
		return Expense{}, fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	current, err := s.store.GetExpenseByID(ctx, principal.ID, expenseID)
	if err != nil {
		return Expense{}, err
	}
	workspaceID := current.WorkspaceID
	description := current.Description
	if patch.Description != nil {
		description, err = normalizeExpenseDescription(*patch.Description)
		if err != nil {
			return Expense{}, err
		}
	}
	accountID := current.AccountID
	if patch.AccountID != nil {
		accountID = *patch.AccountID
	}
	var account Account
	if patch.AccountID != nil {
		account, err = s.store.GetAccount(ctx, accountID, principal.ID)
	} else {
		account, err = s.store.GetAccountIncludingArchived(ctx, accountID, principal.ID)
	}
	if err != nil {
		return Expense{}, err
	}
	if account.WorkspaceID != workspaceID {
		return Expense{}, ErrNotFound
	}
	occurred := current.OccurredOn
	if patch.OccurredOn != nil {
		occurred, err = parsePlanDate(*patch.OccurredOn)
		if err != nil {
			return Expense{}, err
		}
	}
	var items []ExpenseItemInput
	if patch.Items != nil {
		// An explicit items patch replaces the basket and is strict: never
		// inherit the historical-link allowance from a caller-supplied flag.
		items = make([]ExpenseItemInput, len(*patch.Items))
		copy(items, *patch.Items)
		for i := range items {
			items[i].AllowHistoricalSubItem = false
		}
	} else {
		items = make([]ExpenseItemInput, len(current.Items))
		for i, item := range current.Items {
			barcode := ""
			if item.Barcode != nil {
				barcode = *item.Barcode
			}
			subItemID := ""
			if item.SubItemID != nil {
				subItemID = *item.SubItemID
			}
			items[i] = ExpenseItemInput{CategoryID: item.CategoryID, SubItemID: subItemID,
				Name: item.Name, Barcode: barcode, Quantity: item.Quantity,
				UnitPriceMinor: item.UnitPriceMinor, AllowHistoricalSubItem: true}
		}
	}
	if len(items) == 0 {
		return Expense{}, fmt.Errorf("%w: an expense needs at least one item", ErrInvalid)
	}
	if _, err := s.store.EnsurePeriods(ctx, current.PlanID, occurred); err != nil {
		return Expense{}, err
	}
	periodID, err := s.store.PeriodForDate(ctx, current.PlanID, occurred)
	if err != nil {
		return Expense{}, fmt.Errorf("%w: the date is outside the plan", ErrInvalid)
	}
	return s.store.UpdateExpense(ctx, workspaceID, principal.ID, expenseID, periodID,
		expectedVersion, items, occurred, description, account)
}

func (s *Service) DeleteExpense(ctx context.Context, principal Principal, expenseID string, expectedVersion int) error {
	if err := s.storeReady(); err != nil {
		return err
	}
	if err := s.requireMoneyWrite(principal); err != nil {
		return err
	}
	if expectedVersion <= 0 {
		return fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	current, err := s.store.GetExpenseByID(ctx, principal.ID, expenseID)
	if err != nil {
		return err
	}
	return s.store.DeleteExpense(ctx, current.WorkspaceID, principal.ID, expenseID, expectedVersion)
}

func (s *Service) expenseDate(ctx context.Context, principal Principal, workspaceID, raw string) (time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		workspace, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID)
		if err != nil {
			return time.Time{}, err
		}
		return TodayIn(workspace.Timezone, time.Now()), nil
	}
	return parsePlanDate(raw)
}
