package finance

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const ledgerColumns = `l.id, l.workspace_id, l.account_id, l.kind, l.amount_minor,
	l.currency, l.occurred_on, l.description, l.expense_id, l.plan_id,
	l.contribution_id, l.transfer_id, l.counter_account_id, l.client_id,
	l.created_by, l.created_at`

const ledgerColumnsBare = `id, workspace_id, account_id, kind, amount_minor,
	currency, occurred_on, description, expense_id, plan_id,
	contribution_id, transfer_id, counter_account_id, client_id,
	created_by, created_at`

func ledgerRow(row pgx.Row) (LedgerEntry, error) {
	var e LedgerEntry
	err := row.Scan(&e.ID, &e.WorkspaceID, &e.AccountID, &e.Kind, &e.AmountMinor,
		&e.Currency, &e.OccurredOn, &e.Description, &e.ExpenseID, &e.PlanID,
		&e.ContributionID, &e.TransferID, &e.CounterAccountID, &e.ClientID,
		&e.CreatedBy, &e.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return LedgerEntry{}, ErrNotFound
	}
	return e, err
}

// requireWorkspaceMemberNoLock is the ledger's membership check. Ledger
// writes serialize on account rows, not the workspace row.
func requireWorkspaceMemberNoLock(ctx context.Context, tx pgx.Tx, workspaceID, userID string) error {
	var one int
	err := tx.QueryRow(ctx, `
		SELECT 1
		  FROM finance_workspaces w
		  JOIN finance_workspace_members m ON m.workspace_id = w.id AND m.user_id = $2::uuid
		 WHERE w.id = $1::uuid AND w.archived_at IS NULL`, workspaceID, userID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// lockAccounts locks the named accounts in UUID order and confirms they are
// live members of the workspace.
func canonicalUUID(id string) (string, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(id))
	if err != nil {
		return "", ErrNotFound
	}
	return parsed.String(), nil
}

func lockAccounts(ctx context.Context, tx pgx.Tx, workspaceID string, ids ...string) (map[string]Account, error) {
	return lockAccountsAllow(ctx, tx, workspaceID, "", ids...)
}

// lockAccountsAllow lets one account be archived (an unchanged reference on
// an existing expense) while still locking every row in UUID order.
func lockAccountsAllow(ctx context.Context, tx pgx.Tx, workspaceID, allowedArchivedID string, ids ...string) (map[string]Account, error) {
	ordered := make([]string, 0, len(ids))
	for _, id := range ids {
		canonical, err := canonicalUUID(id)
		if err != nil {
			return nil, err
		}
		ordered = append(ordered, canonical)
	}
	sort.Strings(ordered)
	out := make(map[string]Account, len(ordered))
	for _, id := range ordered {
		if _, seen := out[id]; seen {
			continue
		}
		a, err := accountRow(tx.QueryRow(ctx, `
			SELECT `+accountColumns+`
			  FROM finance_accounts a
			 WHERE a.id = $1::uuid AND a.workspace_id = $2::uuid
			   AND (a.archived_at IS NULL OR a.id = $3::uuid)
			   FOR UPDATE OF a`, id, workspaceID, nullableUUID(allowedArchivedID)))
		if err != nil {
			return nil, err
		}
		out[id] = a
	}
	return out, nil
}

func applyBalance(ctx context.Context, tx pgx.Tx, accountID string, delta int64) error {
	_, err := tx.Exec(ctx, `
		UPDATE finance_accounts
		   SET balance_minor = balance_minor + $2, updated_at = now()
		 WHERE id = $1::uuid`, accountID, delta)
	return err
}

// existingByClient returns the ledger row for an idempotent replay.
func existingByClient(ctx context.Context, tx pgx.Tx, workspaceID, clientID string) (LedgerEntry, error) {
	return ledgerRow(tx.QueryRow(ctx, `
		SELECT `+ledgerColumns+`
		  FROM finance_ledger_entries l
		 WHERE l.workspace_id = $1::uuid AND l.client_id = $2::uuid
		   AND l.deleted_at IS NULL`, workspaceID, clientID))
}

func entriesByTransfer(ctx context.Context, tx pgx.Tx, transferID *string) ([]LedgerEntry, error) {
	if transferID == nil {
		return nil, ErrNotFound
	}
	rows, err := tx.Query(ctx, `
		SELECT `+ledgerColumns+`
		  FROM finance_ledger_entries l
		 WHERE l.transfer_id = $1::uuid AND l.deleted_at IS NULL
		 ORDER BY l.amount_minor`, *transferID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LedgerEntry{}
	for rows.Next() {
		entry, err := ledgerRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// PostIncome writes one positive income entry.
func (s *Store) PostIncome(ctx context.Context, workspaceID, userID, accountID string, amount int64, occurredOn time.Time, description, clientID string, replayed *bool) (LedgerEntry, error) {
	if amount <= 0 {
		return LedgerEntry{}, fmt.Errorf("%w: income must be positive", ErrInvalid)
	}
	accountID, err := canonicalUUID(accountID)
	if err != nil {
		return LedgerEntry{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return LedgerEntry{}, err
	}
	defer tx.Rollback(ctx)
	if err := requireWorkspaceMemberNoLock(ctx, tx, workspaceID, userID); err != nil {
		return LedgerEntry{}, err
	}
	accounts, err := lockAccounts(ctx, tx, workspaceID, accountID)
	if err != nil {
		return LedgerEntry{}, err
	}
	account := accounts[accountID]
	if clientID != "" {
		if existing, err := existingByClient(ctx, tx, workspaceID, clientID); err == nil {
			if existing.Kind != LedgerIncome || existing.AccountID != accountID {
				return LedgerEntry{}, fmt.Errorf("%w: clientId already used by another entry", ErrConflict)
			}
			if replayed != nil {
				*replayed = true
			}
			return existing, nil
		}
	}
	e, err := insertLedger(ctx, tx, LedgerEntry{
		WorkspaceID: workspaceID, AccountID: accountID, Kind: LedgerIncome,
		AmountMinor: amount, Currency: account.Currency, OccurredOn: occurredOn,
		Description: normalizeLedgerDescription(description), ClientID: stringPtr(clientID),
		CreatedBy: stringPtr(userID),
	})
	if err != nil {
		return LedgerEntry{}, err
	}
	if err := applyBalance(ctx, tx, accountID, amount); err != nil {
		return LedgerEntry{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return LedgerEntry{}, err
	}
	return e, nil
}

// PostExpenseEntry is the M4 seam: one negative entry on the payment account,
// called inside the expense transaction with the caller's actor.
func (s *Store) PostExpenseEntry(ctx context.Context, tx pgx.Tx, workspaceID, accountID string, amount int64, occurredOn time.Time, description string, expenseID, planID, createdBy *string) (LedgerEntry, error) {
	if amount <= 0 {
		return LedgerEntry{}, fmt.Errorf("%w: expense must be positive", ErrInvalid)
	}
	account, err := accountRow(tx.QueryRow(ctx, `
		SELECT `+accountColumns+`
		  FROM finance_accounts a
		 WHERE a.id = $1::uuid AND a.workspace_id = $2::uuid AND a.archived_at IS NULL
		   FOR UPDATE OF a`, accountID, workspaceID))
	if err != nil {
		return LedgerEntry{}, err
	}
	e, err := insertLedger(ctx, tx, LedgerEntry{
		WorkspaceID: workspaceID, AccountID: accountID, Kind: LedgerExpense,
		AmountMinor: -amount, Currency: account.Currency, OccurredOn: occurredOn,
		Description: normalizeLedgerDescription(description), ExpenseID: expenseID, PlanID: planID,
		CreatedBy: createdBy,
	})
	if err != nil {
		return LedgerEntry{}, err
	}
	if err := applyBalance(ctx, tx, accountID, -amount); err != nil {
		return LedgerEntry{}, err
	}
	return e, nil
}

// TransferResult is the pair written by a transfer.
type TransferResult struct {
	Out []LedgerEntry
}

// PostTransfer moves money between two live accounts in one transaction.
func (s *Store) PostTransfer(ctx context.Context, workspaceID, userID, fromID, toID string, amount int64, occurredOn time.Time, description, clientID string, replayed *bool) (TransferResult, error) {
	if amount <= 0 {
		return TransferResult{}, fmt.Errorf("%w: transfer must be positive", ErrInvalid)
	}
	var err error
	fromID, err = canonicalUUID(fromID)
	if err != nil {
		return TransferResult{}, err
	}
	toID, err = canonicalUUID(toID)
	if err != nil {
		return TransferResult{}, err
	}
	if fromID == toID {
		return TransferResult{}, fmt.Errorf("%w: source and target must differ", ErrInvalid)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return TransferResult{}, err
	}
	defer tx.Rollback(ctx)
	if err := requireWorkspaceMemberNoLock(ctx, tx, workspaceID, userID); err != nil {
		return TransferResult{}, err
	}
	accounts, err := lockAccounts(ctx, tx, workspaceID, fromID, toID)
	if err != nil {
		return TransferResult{}, err
	}
	if clientID != "" {
		if existing, err := existingByClient(ctx, tx, workspaceID, clientID); err == nil {
			if existing.Kind != LedgerTransfer || existing.AccountID != fromID ||
				existing.CounterAccountID == nil || *existing.CounterAccountID != toID {
				return TransferResult{}, fmt.Errorf("%w: clientId already used by another entry", ErrConflict)
			}
			if replayed != nil {
				*replayed = true
			}
			out, err := entriesByTransfer(ctx, tx, existing.TransferID)
			if err != nil {
				return TransferResult{}, err
			}
			return TransferResult{Out: out}, nil
		}
	}
	transferID := newUUID()
	out, err := insertPair(ctx, tx, workspaceID, fromID, toID, amount, occurredOn,
		normalizeLedgerDescription(description), transferID, stringPtr(clientID), stringPtr(userID),
		accounts[fromID].Currency, accounts[toID].Currency)
	if err != nil {
		return TransferResult{}, err
	}
	if err := applyBalance(ctx, tx, fromID, -amount); err != nil {
		return TransferResult{}, err
	}
	if err := applyBalance(ctx, tx, toID, amount); err != nil {
		return TransferResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return TransferResult{}, err
	}
	return TransferResult{Out: out}, nil
}

func insertPair(ctx context.Context, tx pgx.Tx, workspaceID, fromID, toID string, amount int64,
	occurredOn time.Time, description, transferID string, clientID, createdBy *string,
	fromCurrency, toCurrency string) ([]LedgerEntry, error) {
	source, err := insertLedger(ctx, tx, LedgerEntry{
		WorkspaceID: workspaceID, AccountID: fromID, Kind: LedgerTransfer,
		AmountMinor: -amount, Currency: fromCurrency, OccurredOn: occurredOn,
		Description: description, TransferID: &transferID, CounterAccountID: &toID,
		ClientID: clientID, CreatedBy: createdBy,
	})
	if err != nil {
		return nil, err
	}
	target, err := insertLedger(ctx, tx, LedgerEntry{
		WorkspaceID: workspaceID, AccountID: toID, Kind: LedgerTransfer,
		AmountMinor: amount, Currency: toCurrency, OccurredOn: occurredOn,
		Description: description, TransferID: &transferID, CounterAccountID: &fromID,
		CreatedBy: createdBy,
	})
	if err != nil {
		return nil, err
	}
	return []LedgerEntry{source, target}, nil
}

// PostDebtPayment pays principal (and optional interest) from a bank account
// to a liability. Principal is a transfer pair; interest is a negative
// `interest` entry on the source.
func (s *Store) PostDebtPayment(ctx context.Context, workspaceID, userID, sourceID, liabilityID string,
	principal, interest int64, occurredOn time.Time, description, clientID string, replayed *bool) (TransferResult, error) {
	if principal < 0 || interest < 0 || principal+interest == 0 {
		return TransferResult{}, fmt.Errorf("%w: a debt payment needs a positive amount", ErrInvalid)
	}
	var err error
	sourceID, err = canonicalUUID(sourceID)
	if err != nil {
		return TransferResult{}, err
	}
	liabilityID, err = canonicalUUID(liabilityID)
	if err != nil {
		return TransferResult{}, err
	}
	if sourceID == liabilityID {
		return TransferResult{}, fmt.Errorf("%w: source and liability must differ", ErrInvalid)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return TransferResult{}, err
	}
	defer tx.Rollback(ctx)
	if err := requireWorkspaceMemberNoLock(ctx, tx, workspaceID, userID); err != nil {
		return TransferResult{}, err
	}
	accounts, err := lockAccounts(ctx, tx, workspaceID, sourceID, liabilityID)
	if err != nil {
		return TransferResult{}, err
	}
	source, liability := accounts[sourceID], accounts[liabilityID]
	if !liabilityAccount(liability.Type) {
		return TransferResult{}, fmt.Errorf("%w: target is not a liability", ErrInvalid)
	}
	if clientID != "" {
		if existing, err := existingByClient(ctx, tx, workspaceID, clientID); err == nil {
			if existing.AccountID != sourceID ||
				(existing.Kind != LedgerTransfer && existing.Kind != LedgerInterest) {
				return TransferResult{}, fmt.Errorf("%w: clientId already used by another entry", ErrConflict)
			}
			if existing.Kind == LedgerTransfer &&
				(existing.CounterAccountID == nil || *existing.CounterAccountID != liabilityID) {
				return TransferResult{}, fmt.Errorf("%w: clientId already used by another entry", ErrConflict)
			}
			if replayed != nil {
				*replayed = true
			}
			if existing.Kind == LedgerTransfer {
				out, err := entriesByTransfer(ctx, tx, existing.TransferID)
				if err != nil {
					return TransferResult{}, err
				}
				return TransferResult{Out: out}, nil
			}
			return TransferResult{Out: []LedgerEntry{existing}}, nil
		}
	}
	out := []LedgerEntry{}
	transferID := newUUID()
	desc := normalizeLedgerDescription(description)
	if principal > 0 {
		pair, err := insertPair(ctx, tx, workspaceID, sourceID, liabilityID, principal,
			occurredOn, desc, transferID, stringPtr(clientID), stringPtr(userID),
			source.Currency, liability.Currency)
		if err != nil {
			return TransferResult{}, err
		}
		out = append(out, pair...)
		if err := applyBalance(ctx, tx, sourceID, -principal); err != nil {
			return TransferResult{}, err
		}
		if err := applyBalance(ctx, tx, liabilityID, principal); err != nil {
			return TransferResult{}, err
		}
	}
	if interest > 0 {
		var interestClient *string
		if principal == 0 {
			interestClient = stringPtr(clientID)
		}
		e, err := insertLedger(ctx, tx, LedgerEntry{
			WorkspaceID: workspaceID, AccountID: sourceID, Kind: LedgerInterest,
			AmountMinor: -interest, Currency: source.Currency, OccurredOn: occurredOn,
			Description: desc, ClientID: interestClient, CreatedBy: stringPtr(userID),
		})
		if err != nil {
			return TransferResult{}, err
		}
		out = append(out, e)
		if err := applyBalance(ctx, tx, sourceID, -interest); err != nil {
			return TransferResult{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return TransferResult{}, err
	}
	return TransferResult{Out: out}, nil
}

func insertLedger(ctx context.Context, tx pgx.Tx, e LedgerEntry) (LedgerEntry, error) {
	return ledgerRow(tx.QueryRow(ctx, `
		INSERT INTO finance_ledger_entries
		       (workspace_id, account_id, kind, amount_minor, currency, occurred_on,
		        description, expense_id, plan_id, contribution_id, transfer_id,
		        counter_account_id, client_id, created_by)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8::uuid, $9::uuid,
		        $10::uuid, $11::uuid, $12::uuid, $13::uuid, $14::uuid)
		RETURNING `+ledgerColumnsBare,
		e.WorkspaceID, e.AccountID, e.Kind, e.AmountMinor, e.Currency, e.OccurredOn,
		e.Description, e.ExpenseID, e.PlanID, e.ContributionID, e.TransferID,
		e.CounterAccountID, e.ClientID, e.CreatedBy))
}

// ListLedger returns a keyset page newest-first.
func (s *Store) ListLedger(ctx context.Context, workspaceID, userID string, accountID, kind, from, to, cursor string, limit int) (LedgerPage, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	page := LedgerPage{Entries: []LedgerEntry{}}
	cursorDate, cursorID, err := decodeLedgerCursor(cursor)
	if err != nil {
		return page, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+ledgerColumns+`
		  FROM finance_ledger_entries l
		  JOIN finance_workspaces w ON w.id = l.workspace_id AND w.archived_at IS NULL
		  JOIN finance_workspace_members m ON m.workspace_id = w.id AND m.user_id = $2::uuid
		 WHERE l.workspace_id = $1::uuid AND l.deleted_at IS NULL
		   AND ($3::uuid IS NULL OR l.account_id = $3::uuid)
		   AND ($4 = '' OR l.kind = $4)
		   AND ($5::date IS NULL OR l.occurred_on >= $5::date)
		   AND ($6::date IS NULL OR l.occurred_on <= $6::date)
		   AND ($7::date IS NULL OR (l.occurred_on, l.id) < ($7::date, $8::uuid))
		 ORDER BY l.occurred_on DESC, l.id DESC
		 LIMIT $9`, workspaceID, userID, nullableUUID(accountID), kind,
		nullableDate(from), nullableDate(to), cursorDate, cursorID, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := ledgerRow(rows)
		if err != nil {
			return page, err
		}
		page.Entries = append(page.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Entries) > limit {
		page.Entries = page.Entries[:limit]
		last := page.Entries[len(page.Entries)-1]
		page.NextCursor = encodeLedgerCursor(last.OccurredOn, last.ID)
	}
	return page, nil
}

// ReconcileAccount proves opening + sum(ledger) = balance.
func (s *Store) ReconcileAccount(ctx context.Context, accountID string) (opening, ledger, balance int64, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT a.opening_balance_minor,
		       COALESCE((SELECT sum(l.amount_minor) FROM finance_ledger_entries l
		                  WHERE l.account_id = a.id AND l.deleted_at IS NULL), 0),
		       a.balance_minor
		  FROM finance_accounts a WHERE a.id = $1::uuid`, accountID).
		Scan(&opening, &ledger, &balance)
	return
}

func encodeLedgerCursor(date time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(date.Format("2006-01-02") + "|" + id))
}

func decodeLedgerCursor(raw string) (any, any, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid cursor", ErrInvalid)
	}
	parts := strings.SplitN(string(decoded), "|", 2)
	if len(parts) != 2 {
		return nil, nil, fmt.Errorf("%w: invalid cursor", ErrInvalid)
	}
	date, err := time.Parse("2006-01-02", parts[0])
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid cursor", ErrInvalid)
	}
	if _, err := uuid.Parse(parts[1]); err != nil {
		return nil, nil, fmt.Errorf("%w: invalid cursor", ErrInvalid)
	}
	return date, parts[1], nil
}

func nullableUUID(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func nullableDate(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func stringPtr(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func newUUID() string { return uuid.NewString() }
