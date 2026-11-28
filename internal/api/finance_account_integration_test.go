package api_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kanatabi/lumen/internal/finance"
	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
	"github.com/kanatabi/lumen/internal/store"
)

func accountByType(t *testing.T, accounts []finance.Account, kind string) finance.Account {
	t.Helper()
	for _, account := range accounts {
		if account.Type == kind {
			return account
		}
	}
	t.Fatalf("no %s account in %+v", kind, accounts)
	return finance.Account{}
}

func TestFinanceAccountsLedgerLifecycle(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financeledger")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const (
		aliceID = "11111111-1111-1111-1111-111111111111"
		bobID   = "22222222-2222-2222-2222-222222222222"
		carolID = "33333333-3333-3333-3333-333333333333"
	)
	directory := newFinanceDirectory()
	svc := finance.NewService(finance.NewStore(pool), directory)
	alice := finance.Principal{ID: aliceID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinanceExpenseWrite}}
	bob := finance.Principal{ID: bobID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceExpenseWrite}}
	carol := finance.Principal{ID: carolID, Scopes: []string{scopes.FinanceRead}}
	readOnly := finance.Principal{ID: aliceID, Scopes: []string{scopes.FinanceRead}}

	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := svc.CreateInvite(ctx, alice, ws.ID, "bob", "member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcceptInvite(ctx, bob, invite.ID); err != nil {
		t.Fatal(err)
	}
	bank, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	card, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Card", Type: finance.AccountCreditCard, Currency: "IDR", OpeningBalanceMinor: -500_000,
		CreditLimitMinor: int64Ptr(5_000_000), StatementDay: intPtr(5), DueDay: intPtr(20),
	})
	if err != nil {
		t.Fatal(err)
	}
	loan, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Loan", Type: finance.AccountLoan, Currency: "IDR", OpeningBalanceMinor: -2_000_000,
		InterestRateBPS: intPtr(1200),
	})
	if err != nil {
		t.Fatal(err)
	}
	if bank.BalanceMinor != 1_000_000 || card.BalanceMinor != -500_000 || loan.BalanceMinor != -2_000_000 {
		t.Fatalf("opening balances = %+v / %+v / %+v", bank, card, loan)
	}
	// A member cannot create accounts (workspace-admin action).
	if _, err := svc.CreateAccount(ctx, bob, ws.ID, finance.AccountInput{
		Name: "Nope", Type: finance.AccountCash, Currency: "IDR",
	}); !errors.Is(err, finance.ErrForbidden) {
		t.Fatalf("member account create = %v, want ErrForbidden", err)
	}
	// A read-only principal cannot post money.
	if _, _, err := svc.PostIncome(ctx, readOnly, ws.ID, bank.ID, 100, "", "", ""); !errors.Is(err, finance.ErrForbidden) {
		t.Fatalf("read-only income = %v, want ErrForbidden", err)
	}

	date := "2026-11-29"
	income, _, err := svc.PostIncome(ctx, alice, ws.ID, bank.ID, 200_000, date, "Salary", "aaaaaaaa-0000-0000-0000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if income.AmountMinor != 200_000 || income.Kind != finance.LedgerIncome {
		t.Fatalf("income = %+v", income)
	}
	// Same client id is a replay, not a double post.
	replay, replayed, err := svc.PostIncome(ctx, alice, ws.ID, bank.ID, 200_000, date, "Salary", "aaaaaaaa-0000-0000-0000-000000000001")
	if err != nil || !replayed || replay.ID != income.ID {
		t.Fatalf("income replay = %+v, %v", replay, err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 1_200_000 {
		t.Fatalf("bank after income = %d", bank.BalanceMinor)
	}

	transfer, _, err := svc.PostTransfer(ctx, alice, ws.ID, bank.ID, card.ID, 100_000, date, "Card payment", "aaaaaaaa-0000-0000-0000-000000000002")
	if err != nil || len(transfer.Out) != 2 {
		t.Fatalf("transfer = %+v, %v", transfer, err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	card, _ = svc.GetAccount(ctx, alice, card.ID)
	if bank.BalanceMinor != 1_100_000 || card.BalanceMinor != -400_000 {
		t.Fatalf("after transfer bank/card = %d / %d", bank.BalanceMinor, card.BalanceMinor)
	}
	if _, replayedTransfer, err := svc.PostTransfer(ctx, alice, ws.ID, bank.ID, card.ID, 100_000, date, "Card payment", "aaaaaaaa-0000-0000-0000-000000000002"); err != nil || !replayedTransfer {
		t.Fatalf("transfer replay = %v / %v, want replay", replayedTransfer, err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 1_100_000 {
		t.Fatalf("transfer replay changed bank: %d", bank.BalanceMinor)
	}

	// Loan disbursement: loan → bank, liability more negative, cash up.
	if _, replayed, err := svc.PostTransfer(ctx, alice, ws.ID, loan.ID, bank.ID, 100_000, date,
		"Disbursement", "aaaaaaaa-0000-0000-0000-000000000007"); err != nil || replayed {
		t.Fatalf("disbursement = replay %v, %v", replayed, err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	loan, _ = svc.GetAccount(ctx, alice, loan.ID)
	if bank.BalanceMinor != 1_200_000 || loan.BalanceMinor != -2_100_000 {
		t.Fatalf("after disbursement bank/loan = %d / %d", bank.BalanceMinor, loan.BalanceMinor)
	}

	debt, _, err := svc.PostDebtPayment(ctx, alice, ws.ID, bank.ID, loan.ID, 150_000, 10_000, date, "Instalment", "aaaaaaaa-0000-0000-0000-000000000003")
	if err != nil || len(debt.Out) != 3 {
		t.Fatalf("debt payment = %+v, %v", debt, err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	loan, _ = svc.GetAccount(ctx, alice, loan.ID)
	if bank.BalanceMinor != 1_040_000 || loan.BalanceMinor != -1_950_000 {
		t.Fatalf("after debt bank/loan = %d / %d", bank.BalanceMinor, loan.BalanceMinor)
	}
	// Debt replay does not move balances again.
	if _, replayed, err := svc.PostDebtPayment(ctx, alice, ws.ID, bank.ID, loan.ID, 150_000, 10_000, date,
		"Instalment", "aaaaaaaa-0000-0000-0000-000000000003"); err != nil || !replayed {
		t.Fatalf("debt replay = %v / %v, want replay", replayed, err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 1_040_000 {
		t.Fatalf("debt replay moved bank: %d", bank.BalanceMinor)
	}

	// Card purchase (the M4 seam): negative entry on the liability.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	occurred, _ := time.Parse("2006-01-02", date)
	if _, err := finance.NewStore(pool).PostExpenseEntry(ctx, tx, ws.ID, card.ID, 50_000, occurred,
		"Groceries", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	card, _ = svc.GetAccount(ctx, alice, card.ID)
	if card.BalanceMinor != -450_000 {
		t.Fatalf("card after purchase = %d", card.BalanceMinor)
	}

	// UUID case/braces are canonicalized before map lookup and locking.
	upper := strings.ToUpper(bank.ID)
	if _, _, err := svc.PostIncome(ctx, alice, ws.ID, upper, 7, date, "Upper UUID",
		"aaaaaaaa-0000-0000-0000-000000000008"); err != nil {
		t.Fatalf("uppercase account id = %v", err)
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 1_040_007 {
		t.Fatalf("uppercase income balance = %d", bank.BalanceMinor)
	}

	// Reusing a transfer clientId with a different target is a conflict.
	if _, _, err := svc.PostTransfer(ctx, alice, ws.ID, bank.ID, loan.ID, 1, date, "wrong target",
		"aaaaaaaa-0000-0000-0000-000000000002"); !errors.Is(err, finance.ErrConflict) {
		t.Fatalf("clientId target mismatch = %v, want ErrConflict", err)
	}

	// Opening balance may still move before ledger history exists.
	cash, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Cash", Type: finance.AccountCash, Currency: "IDR",
	})
	if err != nil {
		t.Fatal(err)
	}
	newOpening := int64(250_000)
	cash, err = svc.UpdateAccount(ctx, alice, cash.ID, finance.AccountPatch{OpeningBalanceMinor: &newOpening}, cash.Version)
	if err != nil || cash.BalanceMinor != 250_000 {
		t.Fatalf("opening before ledger = %+v, %v", cash, err)
	}

	for _, account := range []finance.Account{bank, card, loan} {
		opening, ledger, balance, err := finance.NewStore(pool).ReconcileAccount(ctx, account.ID)
		if err != nil {
			t.Fatal(err)
		}
		if opening+ledger != balance {
			t.Fatalf("reconcile %s: %d + %d != %d", account.Name, opening, ledger, balance)
		}
	}

	// Versioned name edit; opening balance is locked once ledger exists.
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	newName := "Main Bank"
	edited, err := svc.UpdateAccount(ctx, alice, bank.ID, finance.AccountPatch{Name: &newName}, bank.Version)
	if err != nil || edited.Name != newName {
		t.Fatalf("rename = %+v, %v", edited, err)
	}
	if _, err := svc.UpdateAccount(ctx, alice, bank.ID, finance.AccountPatch{Name: &newName}, bank.Version); !errors.As(err, new(finance.ErrVersionConflict)) {
		t.Fatalf("stale rename = %v, want ErrVersionConflict", err)
	}
	opening := int64(2_000_000)
	if _, err := svc.UpdateAccount(ctx, alice, bank.ID, finance.AccountPatch{OpeningBalanceMinor: &opening}, edited.Version); !errors.Is(err, finance.ErrConflict) {
		t.Fatalf("opening after ledger = %v, want ErrConflict", err)
	}

	// Ledger pagination, newest first.
	page, err := svc.ListLedger(ctx, alice, ws.ID, "", "", "", "", "", 2)
	if err != nil || len(page.Entries) != 2 || page.NextCursor == "" {
		t.Fatalf("ledger page 1 = %+v, %v", page, err)
	}
	page2, err := svc.ListLedger(ctx, alice, ws.ID, "", "", "", "", page.NextCursor, 2)
	if err != nil || len(page2.Entries) == 0 {
		t.Fatalf("ledger page 2 = %+v, %v", page2, err)
	}
	for _, first := range page.Entries {
		for _, second := range page2.Entries {
			if first.ID == second.ID {
				t.Fatalf("cursor repeated entry %s", first.ID)
			}
		}
	}
	if _, err := svc.ListLedger(ctx, alice, ws.ID, "", "", "", "", "not-base64", 10); !errors.Is(err, finance.ErrInvalid) {
		t.Fatalf("invalid cursor = %v, want ErrInvalid", err)
	}

	// Non-member sees the one 404.
	if _, err := svc.GetAccount(ctx, carol, bank.ID); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member account = %v, want ErrNotFound", err)
	}
	if _, err := svc.ListLedger(ctx, carol, ws.ID, "", "", "", "", "", 10); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("non-member ledger = %v, want ErrNotFound", err)
	}

	// Archive hides the account and refuses new money.
	archived := true
	if _, err := svc.UpdateAccount(ctx, alice, card.ID, finance.AccountPatch{Archived: &archived}, card.Version); err != nil {
		t.Fatal(err)
	}
	accounts, _ := svc.ListAccounts(ctx, alice, ws.ID)
	for _, account := range accounts {
		if account.ID == card.ID {
			t.Fatal("archived card still listed")
		}
	}
	if _, _, err := svc.PostIncome(ctx, alice, ws.ID, card.ID, 100, date, "archived", "aaaaaaaa-0000-0000-0000-000000000004"); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("archived account income = %v, want ErrNotFound", err)
	}
}

func TestFinanceTransferConcurrency(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financetransfer")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const aliceID = "11111111-1111-1111-1111-111111111111"
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := finance.Principal{ID: aliceID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinanceExpenseWrite}}
	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{Name: "A", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000})
	b, _ := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{Name: "B", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000})

	// Opposite-direction transfers must serialize by UUID order, never
	// deadlock, and land at the expected balances.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, errs[0] = svc.PostTransfer(ctx, alice, ws.ID, a.ID, b.ID, 100, "2026-11-29", "A→B", "aaaaaaaa-0000-0000-0000-000000000005")
	}()
	go func() {
		defer wg.Done()
		_, _, errs[1] = svc.PostTransfer(ctx, alice, ws.ID, b.ID, a.ID, 50, "2026-11-29", "B→A", "aaaaaaaa-0000-0000-0000-000000000006")
	}()
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent transfers = %v / %v", errs[0], errs[1])
	}
	a, _ = svc.GetAccount(ctx, alice, a.ID)
	b, _ = svc.GetAccount(ctx, alice, b.ID)
	if a.BalanceMinor != 950 || b.BalanceMinor != 1_050 {
		t.Fatalf("after opposite transfers = %d / %d", a.BalanceMinor, b.BalanceMinor)
	}
}

func int64Ptr(value int64) *int64 { return &value }
func intPtr(value int) *int       { return &value }

// TestFinanceIdempotencyUnderConcurrency proves two simultaneous creates
// with the same clientId post once.
func TestFinanceIdempotencyUnderConcurrency(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financeidem")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const aliceID = "11111111-1111-1111-1111-111111111111"
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := finance.Principal{ID: aliceID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinanceExpenseWrite}}
	ws, err := svc.CreateWorkspace(ctx, alice, "Family", "", "")
	if err != nil {
		t.Fatal(err)
	}
	bank, err := svc.CreateAccount(ctx, alice, ws.ID, finance.AccountInput{
		Name: "Bank", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	const clientID = "aaaaaaaa-0000-0000-0000-000000000010"
	results := make([]bool, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func(index int) {
			defer wg.Done()
			_, results[index], errs[index] = svc.PostIncome(ctx, alice, ws.ID, bank.ID, 100,
				"2026-11-29", "Salary", clientID)
		}(i)
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent duplicate = %v / %v", errs[0], errs[1])
	}
	if results[0] == results[1] {
		t.Fatalf("replay flags = %v / %v, want exactly one replay", results[0], results[1])
	}
	bank, _ = svc.GetAccount(ctx, alice, bank.ID)
	if bank.BalanceMinor != 1_100 {
		t.Fatalf("balance = %d, want 1100 (one post)", bank.BalanceMinor)
	}
}

// TestFinanceCrossWorkspaceAccountRejected proves a transfer cannot cross
// the workspace boundary even with a valid foreign account id.
func TestFinanceCrossWorkspaceAccountRejected(t *testing.T) {
	base := integrationDB(t)
	ctx := context.Background()
	pool := freshSchema(t, base, "financecross")
	if _, err := store.MigrateForRole(ctx, pool, role.CMS); err != nil {
		t.Fatal(err)
	}
	const aliceID = "11111111-1111-1111-1111-111111111111"
	svc := finance.NewService(finance.NewStore(pool), newFinanceDirectory())
	alice := finance.Principal{ID: aliceID,
		Scopes: []string{scopes.FinanceRead, scopes.FinanceWorkspaceManage, scopes.FinanceExpenseWrite}}
	one, _ := svc.CreateWorkspace(ctx, alice, "One", "", "")
	two, _ := svc.CreateWorkspace(ctx, alice, "Two", "", "")
	a, _ := svc.CreateAccount(ctx, alice, one.ID, finance.AccountInput{Name: "A", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000})
	b, _ := svc.CreateAccount(ctx, alice, two.ID, finance.AccountInput{Name: "B", Type: finance.AccountBank, Currency: "IDR", OpeningBalanceMinor: 1_000})
	if _, _, err := svc.PostTransfer(ctx, alice, one.ID, a.ID, b.ID, 100, "2026-11-29", "cross", ""); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("cross-workspace transfer = %v, want ErrNotFound", err)
	}
}
