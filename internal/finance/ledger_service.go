package finance

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kanatabi/lumen/internal/scopes"
)

// The accounts/ledger service. Actual money movement is the
// finance:expense.write surface (income, transfers, debt payments and later
// expenses); account settings are workspace-admin actions.

func (s *Service) ListAccounts(ctx context.Context, principal Principal, workspaceID string) ([]Account, error) {
	if err := s.storeReady(); err != nil {
		return nil, err
	}
	if _, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID); err != nil {
		return nil, err
	}
	return s.store.ListAccounts(ctx, workspaceID, principal.ID)
}

func (s *Service) GetAccount(ctx context.Context, principal Principal, accountID string) (Account, error) {
	if err := s.storeReady(); err != nil {
		return Account{}, err
	}
	return s.store.GetAccount(ctx, accountID, principal.ID)
}

func (s *Service) CreateAccount(ctx context.Context, principal Principal, workspaceID string, input AccountInput) (Account, error) {
	if err := s.storeReady(); err != nil {
		return Account{}, err
	}
	if err := s.requireWorkspaceAdminAction(ctx, principal, workspaceID); err != nil {
		return Account{}, err
	}
	validated, err := validateAccountInput(input)
	if err != nil {
		return Account{}, err
	}
	return s.store.CreateAccount(ctx, workspaceID, principal.ID, validated)
}

func (s *Service) UpdateAccount(ctx context.Context, principal Principal, accountID string, patch AccountPatch, expectedVersion int) (Account, error) {
	if err := s.storeReady(); err != nil {
		return Account{}, err
	}
	if expectedVersion <= 0 {
		return Account{}, fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	current, err := s.store.GetAccount(ctx, accountID, principal.ID)
	if err != nil {
		return Account{}, err
	}
	if err := s.requireWorkspaceAdminAction(ctx, principal, current.WorkspaceID); err != nil {
		return Account{}, err
	}
	archived := false
	if patch.Archived != nil {
		if !*patch.Archived {
			return Account{}, fmt.Errorf("%w: unarchive is not supported in MVP", ErrInvalid)
		}
		archived = true
	}
	input := AccountInput{
		Name: current.Name, Type: current.Type, Currency: current.Currency,
		OpeningBalanceMinor: current.OpeningBalanceMinor,
		CreditLimitMinor:    current.CreditLimitMinor,
		StatementDay:        current.StatementDay,
		DueDay:              current.DueDay,
		InterestRateBPS:     current.InterestRateBPS,
	}
	if patch.Name != nil {
		input.Name = *patch.Name
	}
	if patch.OpeningBalanceMinor != nil {
		input.OpeningBalanceMinor = *patch.OpeningBalanceMinor
	}
	if patch.CreditLimitMinor != nil {
		input.CreditLimitMinor = patch.CreditLimitMinor
	}
	if patch.StatementDay != nil {
		input.StatementDay = patch.StatementDay
	}
	if patch.DueDay != nil {
		input.DueDay = patch.DueDay
	}
	if patch.InterestRateBPS != nil {
		input.InterestRateBPS = patch.InterestRateBPS
	}
	validated, err := validateAccountInput(input)
	if err != nil {
		return Account{}, err
	}
	return s.store.UpdateAccount(ctx, accountID, principal.ID, validated, archived, expectedVersion)
}

// PostIncome records actual workspace-level income.
func (s *Service) PostIncome(ctx context.Context, principal Principal, workspaceID, accountID string, amount int64, occurredOn, description, clientID string) (LedgerEntry, bool, error) {
	if err := s.storeReady(); err != nil {
		return LedgerEntry{}, false, err
	}
	if err := s.requireMoneyWrite(principal); err != nil {
		return LedgerEntry{}, false, err
	}
	if amount <= 0 {
		return LedgerEntry{}, false, fmt.Errorf("%w: income must be positive", ErrInvalid)
	}
	if err := validClientID(clientID); err != nil {
		return LedgerEntry{}, false, err
	}
	date, err := s.entryDate(ctx, principal, workspaceID, occurredOn)
	if err != nil {
		return LedgerEntry{}, false, err
	}
	replayed := false
	entry, err := s.store.PostIncome(ctx, workspaceID, principal.ID, accountID, amount, date,
		description, strings.TrimSpace(clientID), &replayed)
	return entry, replayed, err
}

// PostTransfer moves money between two workspace accounts.
func (s *Service) PostTransfer(ctx context.Context, principal Principal, workspaceID, fromID, toID string, amount int64, occurredOn, description, clientID string) (TransferResult, bool, error) {
	if err := s.storeReady(); err != nil {
		return TransferResult{}, false, err
	}
	if err := s.requireMoneyWrite(principal); err != nil {
		return TransferResult{}, false, err
	}
	if amount <= 0 {
		return TransferResult{}, false, fmt.Errorf("%w: transfer must be positive", ErrInvalid)
	}
	if err := validClientID(clientID); err != nil {
		return TransferResult{}, false, err
	}
	date, err := s.entryDate(ctx, principal, workspaceID, occurredOn)
	if err != nil {
		return TransferResult{}, false, err
	}
	replayed := false
	result, err := s.store.PostTransfer(ctx, workspaceID, principal.ID, fromID, toID, amount, date,
		description, strings.TrimSpace(clientID), &replayed)
	return result, replayed, err
}

// PostDebtPayment pays principal plus optional interest to a card/loan.
func (s *Service) PostDebtPayment(ctx context.Context, principal Principal, workspaceID, sourceID, liabilityID string, principalMinor, interestMinor int64, occurredOn, description, clientID string) (TransferResult, bool, error) {
	if err := s.storeReady(); err != nil {
		return TransferResult{}, false, err
	}
	if err := s.requireMoneyWrite(principal); err != nil {
		return TransferResult{}, false, err
	}
	if principalMinor < 0 || interestMinor < 0 || principalMinor+interestMinor <= 0 {
		return TransferResult{}, false, fmt.Errorf("%w: a debt payment needs a positive amount", ErrInvalid)
	}
	if err := validClientID(clientID); err != nil {
		return TransferResult{}, false, err
	}
	date, err := s.entryDate(ctx, principal, workspaceID, occurredOn)
	if err != nil {
		return TransferResult{}, false, err
	}
	replayed := false
	result, err := s.store.PostDebtPayment(ctx, workspaceID, principal.ID, sourceID, liabilityID,
		principalMinor, interestMinor, date, description, strings.TrimSpace(clientID), &replayed)
	return result, replayed, err
}

// ListLedger returns a keyset page of actual money movement.
func (s *Service) ListLedger(ctx context.Context, principal Principal, workspaceID, accountID, kind, from, to, cursor string, limit int) (LedgerPage, error) {
	if err := s.storeReady(); err != nil {
		return LedgerPage{}, err
	}
	if _, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID); err != nil {
		return LedgerPage{}, err
	}
	if kind != "" && !validLedgerKind(kind) {
		return LedgerPage{}, fmt.Errorf("%w: unknown ledger kind %q", ErrInvalid, kind)
	}
	if from != "" {
		if _, err := parsePlanDate(from); err != nil {
			return LedgerPage{}, err
		}
	}
	if to != "" {
		if _, err := parsePlanDate(to); err != nil {
			return LedgerPage{}, err
		}
	}
	return s.store.ListLedger(ctx, workspaceID, principal.ID, accountID, kind, from, to, cursor, limit)
}

// ---- helpers ----

func (s *Service) requireMoneyWrite(principal Principal) error {
	if !principal.HasScope(scopes.FinanceExpenseWrite) {
		return ErrForbidden
	}
	return nil
}

func (s *Service) requireWorkspaceAdminAction(ctx context.Context, principal Principal, workspaceID string) error {
	if !principal.HasScope(scopes.FinanceWorkspaceManage) {
		return ErrForbidden
	}
	workspace, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID)
	if err != nil {
		return err
	}
	if workspace.Role != "admin" {
		return ErrForbidden
	}
	return nil
}

func (s *Service) entryDate(ctx context.Context, principal Principal, workspaceID, raw string) (time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		workspace, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID)
		if err != nil {
			return time.Time{}, err
		}
		return TodayIn(workspace.Timezone, time.Now()), nil
	}
	return parsePlanDate(raw)
}

func validClientID(clientID string) error {
	trimmed := strings.TrimSpace(clientID)
	if trimmed == "" {
		return nil
	}
	if _, err := uuid.Parse(trimmed); err != nil {
		return fmt.Errorf("%w: clientId must be a UUID", ErrInvalid)
	}
	return nil
}
