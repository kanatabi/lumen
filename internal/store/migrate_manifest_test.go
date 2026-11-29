// migrate_manifest_test.go — the role classification, PROVEN OFFLINE
// against the embedded SQL itself: every file classified; the cms subset
// never mentions the users table (its fresh databases must have ZERO of
// it — the ruling made literal); the admin subset never touches content
// tables. The real-DB witness test (fresh cms schema → no users) rides
// the LUMEN_INTEGRATION gate beside it.
package store

import (
	"strings"
	"testing"

	"github.com/kanatabi/lumen/internal/role"
	"github.com/kanatabi/lumen/internal/scopes"
)

func TestEveryMigrationIsClassified(t *testing.T) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if _, ok := migrationRoles[e.Name()]; !ok {
			t.Fatalf("migration %s is UNCLASSIFIED — the role split admits no silent skips", e.Name())
		}
	}
	for name := range migrationRoles {
		if _, err := migrationsFS.ReadFile("migrations/" + name); err != nil {
			t.Fatalf("classified file %s does not exist: %v", name, err)
		}
	}
}

// sqlCode strips comment lines — the assertions are on EXECUTED
// statements; the files CARRY their history in comments.
func sqlCode(s string) string {
	code := []string{}
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "--") {
			code = append(code, t)
		}
	}
	return strings.Join(code, "\n")
}

func TestCMSSubsetNeverNamesUsers(t *testing.T) {
	for name, planes := range migrationRoles {
		if !planes.Has(role.PlaneCMS) {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for _, frag := range []string{"users(", "users (", "INTO users", "TABLE users", "FROM users", "UPDATE users", "ALTER TABLE users"} {
			if strings.Contains(sqlCode(string(body)), frag) {
				t.Fatalf("cms-classified %s touches the users table (%q) — the cms DB must not own it", name, frag)
			}
		}
	}
}

func TestAdminSubsetTouchesOnlyCredentialTables(t *testing.T) {
	for _, name := range []string{"0002_admin_users.sql", "0007_users_roles.sql"} {
		planes, ok := migrationRoles[name]
		if !ok || !planes.Has(role.PlaneAdmin) || planes.Has(role.PlaneCMS) {
			t.Fatalf("%s must classify ADMIN-ONLY, got %v", name, planes)
		}
		body, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for _, content := range []string{"posts", "photos", "tags", "collections", "media_assets"} {
			if strings.Contains(sqlCode(string(body)), content) {
				t.Fatalf("admin-only %s references the content table %q — ownership violation", name, content)
			}
		}
	}
}

func TestUsersBlockLeftCore(t *testing.T) {
	// the split's keystone: 0001_core.sql — the file every legacy database
	// already recorded — must NOT create users anymore; the fresh cms
	// schema gets its zero-users guarantee precisely from this edit.
	body, err := migrationsFS.ReadFile("migrations/0001_core.sql")
	if err != nil {
		t.Fatal(err)
	}
	s := string(body)
	// strip comment lines: the migration CARRIES the story in comments,
	// the assertion is on the EXECUTED statements
	code := []string{}
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "--") {
			code = append(code, t)
		}
	}
	joined := strings.Join(code, "\n")
	if strings.Contains(joined, "CREATE TABLE users") || strings.Contains(joined, "users (") {
		t.Fatal("0001_core still creates the users table — the cms plane would grow it")
	}
	if !strings.Contains(joined, "CREATE TABLE posts") {
		t.Fatal("0001_core lost its content tables")
	}
}

// TestTaskMigrationBoundary pins the exact ownership of the tasks schema —
// by ROLE, not by a derived count. Counts cannot catch a mis-mapped file
// (the map is their source); this test can. The 2026-11-29 incident: 0014
// stayed admin while the cms code expected its tables, so the staging
// migrate job reported "7 files" and created nothing.
func TestTaskMigrationBoundary(t *testing.T) {
	adminOnly := []string{
		"0014_tasks.sql", "0015_notifications.sql",
		"0016_profile.sql", "0017_notification_env.sql",
	}
	for _, name := range adminOnly {
		planes, ok := migrationRoles[name]
		if !ok {
			t.Fatalf("%s is UNCLASSIFIED", name)
		}
		if !planes.Has(role.PlaneAdmin) || planes.Has(role.PlaneCMS) {
			t.Fatalf("%s MUST be admin-only, got %v", name, planes)
		}
	}
	cms := migrationRoles["0018_tasks_cms.sql"]
	if !cms.Has(role.PlaneCMS) || cms.Has(role.PlaneAdmin) {
		t.Fatalf("0018_tasks_cms.sql MUST be cms-only, got %v", cms)
	}

	// 0014 is the FROZEN admin-era schema: it must still carry its users FKs
	// (editing an applied migration is a doctrine violation).
	legacy, err := migrationsFS.ReadFile("migrations/0014_tasks.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sqlCode(string(legacy)), "REFERENCES users(id)") {
		t.Fatal("0014_tasks.sql lost its original users FKs — an applied migration was edited")
	}
	// The cms bootstrap must have NO users FKs, and no users/scope writes.
	cmsBody, err := migrationsFS.ReadFile("migrations/0018_tasks_cms.sql")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sqlCode(string(cmsBody)), "REFERENCES users") {
		t.Fatal("0018_tasks_cms.sql carries a cross-plane users FK")
	}
	if strings.Contains(sqlCode(string(cmsBody)), "INTO scopes") {
		t.Fatal("0018_tasks_cms.sql writes the admin-owned scopes catalog")
	}
}

// TestFinanceMigrationBoundary pins the finance schema's exact role
// ownership (M0, owner decisions 2026-11-29):
//   - 0019 seeds the scope catalog and is admin-only;
//   - 0020 creates the finance tables and is cms-only;
//   - the cms subset carries no users FK and no scope-catalog write;
//   - the code's seeded scope list and the migration never drift.
func TestFinanceMigrationBoundary(t *testing.T) {
	admin := migrationRoles["0019_finance_scope.sql"]
	if !admin.Has(role.PlaneAdmin) || admin.Has(role.PlaneCMS) {
		t.Fatalf("0019_finance_scope.sql MUST be admin-only, got %v", admin)
	}
	cms := migrationRoles["0020_finance_cms.sql"]
	if !cms.Has(role.PlaneCMS) || cms.Has(role.PlaneAdmin) {
		t.Fatalf("0020_finance_cms.sql MUST be cms-only, got %v", cms)
	}

	scopeBody, err := migrationsFS.ReadFile("migrations/0019_finance_scope.sql")
	if err != nil {
		t.Fatal(err)
	}
	scopeCode := sqlCode(string(scopeBody))
	if strings.Contains(scopeCode, "CREATE TABLE finance_") {
		t.Fatal("0019 must only seed the catalog; finance tables belong to the cms file")
	}
	for _, scope := range []string{
		scopes.FinanceRead, scopes.FinanceWorkspaceRead, scopes.FinancePlanRead,
		scopes.FinanceExpenseRead, scopes.FinanceAnalysisRead,
		scopes.FinanceContributionRead, scopes.FinancePlanWrite,
		scopes.FinanceBudgetWrite, scopes.FinanceExpenseWrite,
		scopes.FinanceContributionWrite, scopes.FinanceWorkspaceManage,
	} {
		if !strings.Contains(scopeCode, "'"+scope+"'") {
			t.Fatalf("0019 does not seed %s", scope)
		}
		seedFound := false
		for _, s := range scopes.Seed {
			if s.Scope == scope {
				seedFound = true
				break
			}
		}
		if !seedFound {
			t.Fatalf("scopes.Seed does not carry %s — the code and the catalog drift", scope)
		}
	}

	cmsBody, err := migrationsFS.ReadFile("migrations/0020_finance_cms.sql")
	if err != nil {
		t.Fatal(err)
	}
	cmsCode := sqlCode(string(cmsBody))
	for _, table := range []string{
		"finance_workspaces", "finance_workspace_members",
		"finance_workspace_invites", "finance_accounts", "finance_plans",
		"finance_plan_periods", "finance_categories", "finance_budget_lines",
		"finance_expenses", "finance_expense_items", "finance_ledger_entries",
		"finance_plan_links", "finance_contributions",
	} {
		if !strings.Contains(cmsCode, "CREATE TABLE "+table+" ") {
			t.Fatalf("0020 does not create %s", table)
		}
	}
	for _, forbidden := range []string{"REFERENCES users", "INTO users", "INTO scopes"} {
		if strings.Contains(cmsCode, forbidden) {
			t.Fatalf("0020_finance_cms.sql crosses the plane boundary: %q", forbidden)
		}
	}
	// The optimistic-concurrency contract is schema, not folklore: each
	// mutable aggregate must carry the version column. A substring count
	// would let one table's column mask another's absence, so inspect the
	// table's own DDL block.
	for _, table := range []string{
		"finance_workspaces", "finance_accounts", "finance_plans",
		"finance_plan_periods", "finance_categories", "finance_budget_lines",
		"finance_expenses", "finance_plan_links",
	} {
		if !strings.Contains(tableDDL(cmsCode, table), "version INTEGER NOT NULL DEFAULT 1") {
			t.Fatalf("%s does not carry the optimistic version column — the If-Match contract would fail", table)
		}
	}
}

// tableDDL returns the executed CREATE TABLE block for one table, so an
// assertion cannot be satisfied by a neighbouring table's column.
func tableDDL(code, table string) string {
	marker := "CREATE TABLE " + table + " ("
	start := strings.Index(code, marker)
	if start < 0 {
		return ""
	}
	rest := code[start+len(marker):]
	end := strings.Index(rest, "\n);")
	if end < 0 {
		return rest
	}
	return rest[:end]
}

// TestFinanceSubitemsMigration pins the 0021 CMS-plane extension.
func TestFinanceSubitemsMigration(t *testing.T) {
	cms := migrationRoles["0021_finance_subitems.sql"]
	if !cms.Has(role.PlaneCMS) || cms.Has(role.PlaneAdmin) {
		t.Fatalf("0021_finance_subitems.sql MUST be cms-only, got %v", cms)
	}
	body, err := migrationsFS.ReadFile("migrations/0021_finance_subitems.sql")
	if err != nil {
		t.Fatal(err)
	}
	code := sqlCode(string(body))
	for _, table := range []string{"finance_category_items", "finance_budget_subitems"} {
		if !strings.Contains(code, "CREATE TABLE "+table+" ") {
			t.Fatalf("0021 does not create %s", table)
		}
	}
	for _, column := range []string{"sub_item_id", "target_minor", "target_date"} {
		if !strings.Contains(code, column) {
			t.Fatalf("0021 does not add %s", column)
		}
	}
	if strings.Contains(code, "REFERENCES users") {
		t.Fatal("0021 crosses the plane boundary")
	}
}
