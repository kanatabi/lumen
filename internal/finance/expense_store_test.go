// expense_store_test.go — the pure-Go witness for the expense sub-item rule:
// free text never consults the period allocations, a supplied sub-item must be
// allocated (unless a metadata-only edit carries a historical link). The
// Postgres-backed behavioral twin lives in internal/api's sub-item suites.
package finance

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
)

// stubTx answers each QueryRow with the next scripted EXISTS result and keeps
// the SQL, so a test can prove which lookups happened (and that none did).
type stubTx struct {
	pgx.Tx
	results []bool
	queries []string
}

func (s *stubTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	s.queries = append(s.queries, sql)
	if len(s.results) == 0 {
		return stubRow{}
	}
	result := s.results[0]
	s.results = s.results[1:]
	return stubRow{exists: result}
}

type stubRow struct{ exists bool }

func (r stubRow) Scan(dest ...any) error {
	if len(dest) != 1 {
		return fmt.Errorf("unexpected scan targets: %d", len(dest))
	}
	target, ok := dest[0].(*bool)
	if !ok {
		return fmt.Errorf("unexpected scan target %T", dest[0])
	}
	*target = r.exists
	return nil
}

const (
	testSubItemPlanID     = "11111111-1111-4111-8111-111111111111"
	testSubItemPeriodID   = "22222222-2222-4222-8222-222222222222"
	testSubItemCategoryID = "33333333-3333-4333-8333-333333333333"
	testSubItemID         = "44444444-4444-4444-8444-444444444444"
	testSubItemExpenseID  = "55555555-5555-4555-8555-555555555555"
)

// TestValidateExpenseSubItemFreeTextSkipsAllocations proves an empty (or
// whitespace-only) sub-item is always allowed and never runs an allocation
// lookup, even for a category that has allocations.
func TestValidateExpenseSubItemFreeTextSkipsAllocations(t *testing.T) {
	for _, freeText := range []string{"", "   ", "\t\n"} {
		tx := &stubTx{results: []bool{true}} // allocations exist
		if err := validateExpenseSubItemTx(context.Background(), tx,
			testSubItemPlanID, testSubItemPeriodID, testSubItemCategoryID,
			freeText, "", false); err != nil {
			t.Fatalf("free-text sub-item %q = %v, want nil", freeText, err)
		}
		if len(tx.queries) != 0 {
			t.Fatalf("free-text sub-item %q issued %d queries, want 0: %v",
				freeText, len(tx.queries), tx.queries)
		}
	}
}

// TestValidateExpenseSubItemSuppliedMustBeAllocated proves a supplied id is
// accepted only when the allocation exists, and malformed ids fail as caller
// input (ErrInvalid) before any lookup.
func TestValidateExpenseSubItemSuppliedMustBeAllocated(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		subItemID string
		results   []bool
		wantErr   bool
		queries   int
	}{
		{name: "allocated", subItemID: testSubItemID, results: []bool{true}, queries: 1},
		{name: "unallocated", subItemID: testSubItemID, results: []bool{false}, wantErr: true, queries: 1},
		{name: "malformed", subItemID: "not-a-uuid", wantErr: true, queries: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx := &stubTx{results: tc.results}
			err := validateExpenseSubItemTx(ctx, tx, testSubItemPlanID, testSubItemPeriodID,
				testSubItemCategoryID, tc.subItemID, "", false)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("sub-item %q = %v, want ErrInvalid", tc.subItemID, err)
				}
			} else if err != nil {
				t.Fatalf("sub-item %q = %v, want nil", tc.subItemID, err)
			}
			if len(tx.queries) != tc.queries {
				t.Fatalf("sub-item %q issued %d queries, want %d",
					tc.subItemID, len(tx.queries), tc.queries)
			}
		})
	}
}

// TestValidateExpenseSubItemHistoricalLink proves the metadata-only allowance
// survives a deleted allocation, while an explicit re-assert does not.
func TestValidateExpenseSubItemHistoricalLink(t *testing.T) {
	ctx := context.Background()
	// Not allocated now, but the item already carries the link.
	tx := &stubTx{results: []bool{false, true}}
	if err := validateExpenseSubItemTx(ctx, tx, testSubItemPlanID, testSubItemPeriodID,
		testSubItemCategoryID, testSubItemID, testSubItemExpenseID, true); err != nil {
		t.Fatalf("historical link = %v, want nil", err)
	}
	if len(tx.queries) != 2 {
		t.Fatalf("historical probe issued %d queries, want 2", len(tx.queries))
	}
	// Same probe without the historical row stays strict.
	tx = &stubTx{results: []bool{false, false}}
	if err := validateExpenseSubItemTx(ctx, tx, testSubItemPlanID, testSubItemPeriodID,
		testSubItemCategoryID, testSubItemID, testSubItemExpenseID, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("vanished allocation without history = %v, want ErrInvalid", err)
	}
	// The allowance is off unless a metadata-only edit sets it.
	tx = &stubTx{results: []bool{false}}
	if err := validateExpenseSubItemTx(ctx, tx, testSubItemPlanID, testSubItemPeriodID,
		testSubItemCategoryID, testSubItemID, testSubItemExpenseID, false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("explicit historical re-assert = %v, want ErrInvalid", err)
	}
}
