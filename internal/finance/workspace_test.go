package finance

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kanatabi/lumen/internal/identity"
)

func TestEffectivePermissions(t *testing.T) {
	broad := Principal{Scopes: []string{"finance:read"}}
	p := EffectivePermissions(broad, "member")
	if !p.Read || !p.WorkspaceRead || !p.PlanRead || !p.ExpenseRead || !p.AnalysisRead || !p.ContributionRead {
		t.Fatalf("finance:read must imply every read: %+v", p)
	}
	if p.PlanWrite || p.BudgetWrite || p.ExpenseWrite || p.ContributionWrite || p.WorkspaceManage {
		t.Fatalf("finance:read leaked a write: %+v", p)
	}

	granular := Principal{Scopes: []string{"finance:plan.read", "finance:expense.write"}}
	p = EffectivePermissions(granular, "member")
	if !p.Read || !p.PlanRead || !p.ExpenseWrite {
		t.Fatalf("held granular grants missing: %+v", p)
	}
	if p.WorkspaceRead || p.ExpenseRead || p.AnalysisRead || p.ContributionRead {
		t.Fatalf("granular reads bled into each other: %+v", p)
	}
	if p.PlanWrite || p.BudgetWrite || p.ContributionWrite {
		t.Fatalf("granular writes bled into each other: %+v", p)
	}

	manage := Principal{Scopes: []string{"finance:workspace.manage"}}
	if EffectivePermissions(manage, "member").WorkspaceManage {
		t.Fatal("a member with the manage scope must not manage the workspace")
	}
	if !EffectivePermissions(manage, "admin").WorkspaceManage {
		t.Fatal("an admin with the manage scope must manage the workspace")
	}
	if EffectivePermissions(Principal{Scopes: []string{"finance:read"}}, "admin").WorkspaceManage {
		t.Fatal("the admin role alone must not grant workspace management")
	}
}

func TestWorkspaceValidation(t *testing.T) {
	if name, err := normalizeWorkspaceName("  Family  "); err != nil || name != "Family" {
		t.Fatalf("name = %q, %v", name, err)
	}
	if _, err := normalizeWorkspaceName("   "); err == nil {
		t.Fatal("empty name accepted")
	}
	if _, err := normalizeWorkspaceName(strings.Repeat("x", 81)); err == nil {
		t.Fatal("81-rune name accepted")
	}
	if currency, err := normalizeCurrency("", "IDR"); err != nil || currency != "IDR" {
		t.Fatalf("currency = %q, %v", currency, err)
	}
	if _, err := normalizeCurrency("USD", "IDR"); err == nil {
		t.Fatal("non-IDR currency accepted in the MVP")
	}
	if zone, err := normalizeTimezone("", "Asia/Jakarta"); err != nil || zone != "Asia/Jakarta" {
		t.Fatalf("timezone = %q, %v", zone, err)
	}
	if _, err := normalizeTimezone("Mars/Olympus", "Asia/Jakarta"); err == nil {
		t.Fatal("bogus timezone accepted")
	}
}

func TestInviteTTLIsSevenDays(t *testing.T) {
	if inviteTTL != 7*24*time.Hour {
		t.Fatalf("inviteTTL = %s, want 7 days", inviteTTL)
	}
}

type batchDirectory struct {
	sizes []int
}

func (d *batchDirectory) IDByUsername(context.Context, string) (string, error) {
	return "", identity.ErrNotFound
}

func (d *batchDirectory) PeopleByIDs(_ context.Context, ids []string) (map[string]identity.Person, error) {
	d.sizes = append(d.sizes, len(ids))
	out := make(map[string]identity.Person, len(ids))
	for _, id := range ids {
		out[id] = identity.Person{ID: id, Username: id, Name: id}
	}
	return out, nil
}

func (d *batchDirectory) SearchPeople(context.Context, string, int) ([]identity.Person, error) {
	return nil, nil
}

func TestPeopleByIDsChunksAtTheDoorCap(t *testing.T) {
	ids := make([]string, 401)
	for i := range ids {
		ids[i] = fmt.Sprintf("user-%03d", i)
	}
	directory := &batchDirectory{}
	service := &Service{people: directory}
	people, err := service.peopleByIDs(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(people) != len(ids) {
		t.Fatalf("hydrated %d people, want %d", len(people), len(ids))
	}
	want := []int{200, 200, 1}
	if len(directory.sizes) != len(want) {
		t.Fatalf("batches = %v, want %v", directory.sizes, want)
	}
	for i := range want {
		if directory.sizes[i] != want[i] {
			t.Fatalf("batches = %v, want %v", directory.sizes, want)
		}
	}
}
