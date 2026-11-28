package finance

import (
	"strings"
	"testing"

	"github.com/kanatabi/lumen/internal/scopes"
)

func TestMetaIsVersionedAndCurrencyAware(t *testing.T) {
	meta := NewService(nil, nil).Meta()
	if meta.App != "finance" || meta.APIVersion != APIVersion {
		t.Fatalf("meta identity = %+v", meta)
	}
	if meta.DefaultCurrency != DefaultCurrency {
		t.Fatalf("default currency = %q, want %q", meta.DefaultCurrency, DefaultCurrency)
	}
}

func TestAllScopesAreCatalogScopes(t *testing.T) {
	catalog := map[string]bool{}
	for _, s := range scopes.Seed {
		catalog[s.Scope] = true
	}
	all := AllScopes()
	if len(all) != 11 {
		t.Fatalf("AllScopes carries %d scopes, want 11", len(all))
	}
	seen := map[string]bool{}
	for _, s := range all {
		if !catalog[s] {
			t.Fatalf("finance scope %q is not in the catalog seed", s)
		}
		if seen[s] {
			t.Fatalf("duplicate finance scope %q", s)
		}
		seen[s] = true
	}
	for _, s := range all {
		if !strings.HasPrefix(s, "finance:") {
			t.Fatalf("scope %q is outside the finance domain", s)
		}
	}
}

func TestAllScopesReturnsACopy(t *testing.T) {
	first := AllScopes()
	first[0] = "mutated"
	if AllScopes()[0] == "mutated" {
		t.Fatal("AllScopes exposes its backing table to mutation")
	}
}

func TestPrincipalHasScope(t *testing.T) {
	principal := Principal{Scopes: []string{"finance:read", "finance:plan.write"}}
	if !principal.HasScope("finance:plan.write") {
		t.Fatal("HasScope missed a held scope")
	}
	if principal.HasScope("finance:workspace.manage") {
		t.Fatal("HasScope invented a scope")
	}
	if (Principal{}).HasScope("finance:read") {
		t.Fatal("a scope-less principal holds a scope")
	}
}
