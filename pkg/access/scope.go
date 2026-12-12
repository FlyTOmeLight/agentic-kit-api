package access

import "context"

type Scope struct {
	TenantID  string
	ProjectID string
}

type scopeKey struct{}

type ProjectReadCheck func(ctx context.Context, userID string, scope Scope) (bool, error)

type ProjectWriteCheck func(ctx context.Context, userID string, scope Scope) (bool, error)

type TenantReadCheck func(ctx context.Context, userID, tenantID string) (bool, error)

type tenantReadKey struct{}

type tenantRead struct {
	userID   string
	tenantID string
}

type projectReadKey struct{}

type projectRead struct {
	userID string
	scope  Scope
}

func WithScope(ctx context.Context, scope Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, scope)
}

func FromContext(ctx context.Context) (Scope, bool) {
	scope, ok := ctx.Value(scopeKey{}).(Scope)
	return scope, ok
}

func WithTenantRead(ctx context.Context, userID, tenantID string) context.Context {
	return context.WithValue(ctx, tenantReadKey{}, tenantRead{userID: userID, tenantID: tenantID})
}

func HasTenantRead(ctx context.Context, userID, tenantID string) bool {
	grant, ok := ctx.Value(tenantReadKey{}).(tenantRead)
	return ok && userID != "" && tenantID != "" && grant.userID == userID && grant.tenantID == tenantID
}

func WithProjectRead(ctx context.Context, userID string, scope Scope) context.Context {
	return context.WithValue(ctx, projectReadKey{}, projectRead{userID: userID, scope: scope})
}

// ProjectReadUser returns the subject of the verified grant for this scope.
func ProjectReadUser(ctx context.Context, scope Scope) (string, bool) {
	grant, ok := ctx.Value(projectReadKey{}).(projectRead)
	if !ok || grant.scope != scope || grant.userID == "" {
		return "", false
	}
	return grant.userID, true
}

func HasProjectRead(ctx context.Context, userID string, scope Scope) bool {
	grantedUser, ok := ProjectReadUser(ctx, scope)
	return ok && grantedUser == userID
}
