package access

import "testing"

func TestTenantReadGrant(t *testing.T) {
	ctx := t.Context()
	scope := Scope{TenantID: "tenant", ProjectID: "project"}
	granted := WithTenantRead(ctx, "alice", scope.TenantID)
	if !HasTenantRead(granted, "alice", scope.TenantID) ||
		HasTenantRead(granted, "bob", scope.TenantID) ||
		HasTenantRead(granted, "alice", "other-tenant") ||
		HasTenantRead(ctx, "alice", scope.TenantID) {
		t.Fatal("tenant grant must match both subject and tenant")
	}
	if HasProjectRead(granted, "alice", scope) ||
		HasTenantRead(WithProjectRead(ctx, "alice", scope), "alice", scope.TenantID) {
		t.Fatal("tenant and project grants must be independent")
	}
}

func TestProjectReadUser(t *testing.T) {
	ctx := t.Context()
	scope := Scope{TenantID: "tenant", ProjectID: "project"}
	granted := WithProjectRead(ctx, "alice", scope)
	if user, ok := ProjectReadUser(granted, scope); !ok || user != "alice" {
		t.Fatalf("grant returned %q, %v", user, ok)
	}
	for _, test := range []struct {
		name     string
		ctxScope Scope
		user     string
	}{
		{name: "other project", ctxScope: Scope{TenantID: "tenant", ProjectID: "other"}, user: "alice"},
		{name: "other tenant", ctxScope: Scope{TenantID: "other", ProjectID: "project"}, user: "alice"},
		{name: "missing subject", ctxScope: scope},
	} {
		t.Run(test.name, func(t *testing.T) {
			if user, ok := ProjectReadUser(
				WithProjectRead(ctx, test.user, test.ctxScope),
				scope,
			); ok ||
				user != "" {
				t.Fatalf("invalid grant returned %q, %v", user, ok)
			}
		})
	}
	if user, ok := ProjectReadUser(ctx, scope); ok || user != "" {
		t.Fatalf("absent grant returned %q, %v", user, ok)
	}
	if HasProjectRead(granted, "bob", scope) || !HasProjectRead(granted, "alice", scope) {
		t.Fatal("project read grant accepted the wrong subject")
	}
}
