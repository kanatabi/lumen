package finance

import "github.com/kanatabi/lumen/internal/scopes"

// Meta is the API root's wire shape (camelCase, mapped explicitly by the
// handler). It is deliberately small: capabilities, not data.
type Meta struct {
	App             string `json:"app"`
	APIVersion      string `json:"apiVersion"`
	DefaultCurrency string `json:"defaultCurrency"`
}

// The scope set the route door accepts. The catalog is seeded by migration
// 0019 and mirrored in internal/scopes; the mellon rail mirrors the same list
// in `src/lib/finance/scopes.ts`. These constants are the server-side
// contract.
func ReadScopes() []string {
	return []string{
		scopes.FinanceRead,
		scopes.FinanceWorkspaceRead,
		scopes.FinancePlanRead,
		scopes.FinanceExpenseRead,
		scopes.FinanceAnalysisRead,
		scopes.FinanceContributionRead,
	}
}

func WriteScopes() []string {
	return []string{
		scopes.FinancePlanWrite,
		scopes.FinanceBudgetWrite,
		scopes.FinanceExpenseWrite,
		scopes.FinanceContributionWrite,
		scopes.FinanceWorkspaceManage,
	}
}

// AllScopes is the module's front door: ANY finance scope opens the API
// root; finer gates live on the individual routes as they land. It returns
// a fresh slice so a caller cannot mutate the package's table.
func AllScopes() []string {
	out := make([]string, 0, len(ReadScopes())+len(WriteScopes()))
	out = append(out, ReadScopes()...)
	return append(out, WriteScopes()...)
}
