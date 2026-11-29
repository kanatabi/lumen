package finance

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Expense is one basket purchase. Items may carry different plan categories;
// the primary category is the first item's category (for list display).
type Expense struct {
	ID                string
	WorkspaceID       string
	PlanID            string
	PeriodID          string
	AccountID         string
	PrimaryCategoryID string
	Description       string
	TotalMinor        int64
	ItemCount         int
	Currency          string
	OccurredOn        time.Time
	ClientID          *string
	CreatedBy         *string
	DeletedAt         *time.Time
	Version           int
	CreatedAt         time.Time
	UpdatedAt         time.Time
	Items             []ExpenseItem
	PlanName          string
	PrimaryCategory   string
	AccountName       string
}

// ExpenseItem is one basket line.
type ExpenseItem struct {
	ID             string
	ExpenseID      string
	CategoryID     string
	Name           string
	Barcode        *string
	Quantity       float64
	UnitPriceMinor int64
	AmountMinor    int64
	SortOrder      int
	CategoryName   string
	SubItemID      *string
	SubItemName    *string
}

// ExpenseInput is the create wire.
type ExpenseInput struct {
	PlanID      string
	AccountID   string
	Description string
	OccurredOn  string
	ClientID    string
	Items       []ExpenseItemInput
}

// ExpenseItemInput is one basket line on create/update.
type ExpenseItemInput struct {
	CategoryID     string
	SubItemID      string
	Name           string
	Barcode        string
	Quantity       float64
	UnitPriceMinor int64

	// AllowHistoricalSubItem is internal: only UpdateExpense's rebuilt-items
	// path sets it when the patch does not replace the items. It lets a
	// carried-through link survive after its period allocation was deleted;
	// explicit item patches and creates stay strict about supplied ids.
	// (Free-text items need no link at all, here or anywhere.)
	AllowHistoricalSubItem bool
}

// ExpensePatch is a PATCH's presence. Plan and period are immutable.
type ExpensePatch struct {
	Description *string
	AccountID   *string
	OccurredOn  *string
	Items       *[]ExpenseItemInput
}

func normalizeExpenseDescription(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", fmt.Errorf("%w: description is required", ErrInvalid)
	}
	if len([]rune(value)) > 200 {
		return "", fmt.Errorf("%w: description must be at most 200 characters", ErrInvalid)
	}
	return value, nil
}

func normalizeExpenseItemName(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", fmt.Errorf("%w: item name is required", ErrInvalid)
	}
	if len([]rune(value)) > 200 {
		return "", fmt.Errorf("%w: item name must be at most 200 characters", ErrInvalid)
	}
	return value, nil
}

// lineTotal is the server's quantity × unit price, rounded to a minor unit.
// quantizeQuantity matches NUMERIC(12,3): the stored quantity and the amount
// must come from the same value.
func quantizeQuantity(quantity float64) float64 {
	return math.Round(quantity*1000) / 1000
}

func lineTotal(quantity float64, unitPrice int64) (int64, error) {
	quantity = quantizeQuantity(quantity)
	if quantity <= 0 {
		return 0, fmt.Errorf("%w: quantity must be positive", ErrInvalid)
	}
	if unitPrice < 0 {
		return 0, fmt.Errorf("%w: unit price cannot be negative", ErrInvalid)
	}
	return int64(math.Round(quantity * float64(unitPrice))), nil
}
