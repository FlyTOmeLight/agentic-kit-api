// Package testdb provides isolated, reusable PostgreSQL schema helpers for integration tests.
package testdb

import (
	"context"
	"errors"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"
)

// DefaultPoolSize returns a bounded schema pool size for parallel package tests.
func DefaultPoolSize() int {
	n := runtime.GOMAXPROCS(0)
	if n < 2 {
		return 2
	}
	if n > 4 {
		return 4
	}
	return n
}

// FastTestDSN configures a PostgreSQL DSN for ephemeral test execution by
// disabling synchronous_commit and optionally pinning search_path to schema.
func FastTestDSN(rawDSN, schema string) (string, error) {
	u, err := url.Parse(rawDSN)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if schema != "" {
		q.Set("search_path", schema)
	}
	q.Set("synchronous_commit", "off")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// BuildResetSQL returns a single SQL statement that clears every table in
// current_schema() in foreign-key dependency order (children before parents)
// and resets any sequences, falling back to TRUNCATE on cycles.
func BuildResetSQL(ctx context.Context, db *gorm.DB) (string, error) {
	var tables []string
	if err := db.WithContext(ctx).Raw(
		`SELECT tablename FROM pg_tables WHERE schemaname = current_schema() ORDER BY tablename`,
	).Scan(&tables).Error; err != nil {
		return "", err
	}
	if len(tables) == 0 {
		return "", errors.New("shared test schema has no tables")
	}

	type fkEdge struct {
		ChildTable  string
		ParentTable string
	}
	var edges []fkEdge
	if err := db.WithContext(ctx).Raw(`
		SELECT DISTINCT cl.relname AS child_table, confcl.relname AS parent_table
		FROM pg_constraint c
		JOIN pg_class cl ON cl.oid = c.conrelid
		JOIN pg_namespace n ON n.oid = cl.relnamespace
		JOIN pg_class confcl ON confcl.oid = c.confrelid
		JOIN pg_namespace confn ON confn.oid = confcl.relnamespace
		WHERE c.contype = 'f'
		  AND n.nspname = current_schema()
		  AND confn.nspname = current_schema()
		  AND cl.relname <> confcl.relname`,
	).Scan(&edges).Error; err != nil {
		return "", err
	}

	inDegree := make(map[string]int, len(tables))
	parentsOf := make(map[string][]string, len(tables))
	for _, t := range tables {
		inDegree[t] = 0
	}
	for _, e := range edges {
		if _, ok := inDegree[e.ChildTable]; !ok {
			continue
		}
		if _, ok := inDegree[e.ParentTable]; !ok {
			continue
		}
		inDegree[e.ParentTable]++
		parentsOf[e.ChildTable] = append(parentsOf[e.ChildTable], e.ParentTable)
	}

	queue := make([]string, 0, len(tables))
	for _, t := range tables {
		if inDegree[t] == 0 {
			queue = append(queue, t)
		}
	}
	ordered := make([]string, 0, len(tables))
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		ordered = append(ordered, curr)
		for _, parent := range parentsOf[curr] {
			inDegree[parent]--
			if inDegree[parent] == 0 {
				queue = append(queue, parent)
			}
		}
	}

	if len(ordered) != len(tables) {
		quoted := make([]string, len(tables))
		for i, t := range tables {
			quoted[i] = quoteIdent(t)
		}
		return "TRUNCATE TABLE " + strings.Join(quoted, ", ") + " RESTART IDENTITY CASCADE", nil
	}

	var sequences []string
	if err := db.WithContext(ctx).Raw(
		`SELECT sequencename FROM pg_sequences WHERE schemaname = current_schema() ORDER BY sequencename`,
	).Scan(&sequences).Error; err != nil {
		return "", err
	}

	stmts := make([]string, 0, len(ordered)+len(sequences))
	for _, t := range ordered {
		stmts = append(stmts, "DELETE FROM "+quoteIdent(t)+";")
	}
	for _, seq := range sequences {
		stmts = append(stmts, "PERFORM setval("+quoteLiteral(seq)+", 1, false);")
	}
	return "DO $$ BEGIN " + strings.Join(stmts, " ") + " END $$;", nil
}

// PrepareResetSQL installs a schema-local PL/pgSQL function for fast cached
// resets when tables form an acyclic FK graph, or returns the TRUNCATE fallback.
func PrepareResetSQL(ctx context.Context, db *gorm.DB) (string, error) {
	sqlStmt, err := BuildResetSQL(ctx, db)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(sqlStmt, "DO $$ ") || !strings.HasSuffix(sqlStmt, " $$;") {
		return sqlStmt, nil
	}
	body := strings.TrimSuffix(strings.TrimPrefix(sqlStmt, "DO $$ "), " $$;")
	createFn := "CREATE OR REPLACE FUNCTION _test_reset() RETURNS void LANGUAGE plpgsql AS $$ " + body + " $$"
	if err := db.WithContext(ctx).Exec(createFn).Error; err != nil {
		return "", err
	}
	return "SELECT _test_reset()", nil
}

func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func quoteLiteral(val string) string {
	return `'` + strings.ReplaceAll(val, `'`, `''`) + `'`
}

// SharedSchema lazily initializes a single schema per test package and resets
// all table data between tests instead of recreating schemas repeatedly.
type SharedSchema[T any] struct {
	mu          sync.Mutex
	value       T
	db          *gorm.DB
	cleanup     func()
	resetSQL    string
	initErr     error
	initialized bool
}

// Reset ensures the shared schema is initialized, clears its rows, and returns
// the package-scoped test resource.
func (s *SharedSchema[T]) Reset(
	t *testing.T,
	dsn string,
	init func(ctx context.Context, dsn string) (T, *gorm.DB, func(), error),
) T {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.initialized {
		s.initialized = true
		val, db, cleanup, err := init(context.Background(), dsn)
		s.cleanup = cleanup
		if err != nil {
			s.initErr = err
		} else {
			resetSQL, resetErr := PrepareResetSQL(context.Background(), db)
			if resetErr != nil {
				s.initErr = resetErr
			} else {
				s.value = val
				s.db = db
				s.resetSQL = resetSQL
			}
		}
	}
	if s.initErr != nil {
		t.Fatal(s.initErr)
	}
	if err := s.db.Exec(s.resetSQL).Error; err != nil {
		t.Fatal(err)
	}
	return s.value
}

// Cleanup drops the shared schema and closes database connections opened by init.
func (s *SharedSchema[T]) Cleanup() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleanup != nil {
		s.cleanup()
		s.cleanup = nil
	}
}

type poolSlot[T any] struct {
	value    T
	db       *gorm.DB
	resetSQL string
}

// SchemaPool maintains a bounded pool of initialized PostgreSQL schemas for
// parallel tests within the same package.
type SchemaPool[T any] struct {
	sem      chan struct{}
	mu       sync.Mutex
	idle     []*poolSlot[T]
	cleanups []func()
}

// NewSchemaPool creates a schema pool bounded to maxSlots concurrent schemas.
func NewSchemaPool[T any](maxSlots int) *SchemaPool[T] {
	if maxSlots < 1 {
		maxSlots = 1
	}
	return &SchemaPool[T]{
		sem: make(chan struct{}, maxSlots),
	}
}

// Borrow acquires a schema slot, resets all table rows in it, and registers a
// test cleanup hook to return the slot to the pool.
func (p *SchemaPool[T]) Borrow(
	t *testing.T,
	dsn string,
	init func(ctx context.Context, dsn string) (T, *gorm.DB, func(), error),
) T {
	t.Helper()
	p.sem <- struct{}{}

	var slot *poolSlot[T]
	p.mu.Lock()
	if n := len(p.idle); n > 0 {
		slot = p.idle[n-1]
		p.idle = p.idle[:n-1]
	}
	p.mu.Unlock()

	if slot == nil {
		val, db, cleanup, err := init(context.Background(), dsn)
		if cleanup != nil {
			p.mu.Lock()
			p.cleanups = append(p.cleanups, cleanup)
			p.mu.Unlock()
		}
		if err != nil {
			<-p.sem
			t.Fatal(err)
		}
		resetSQL, resetErr := PrepareResetSQL(context.Background(), db)
		if resetErr != nil {
			<-p.sem
			t.Fatal(resetErr)
		}
		slot = &poolSlot[T]{value: val, db: db, resetSQL: resetSQL}
	}

	t.Cleanup(func() {
		p.mu.Lock()
		p.idle = append(p.idle, slot)
		p.mu.Unlock()
		<-p.sem
	})

	if err := slot.db.Exec(slot.resetSQL).Error; err != nil {
		t.Fatal(err)
	}
	return slot.value
}

// Cleanup drops every schema and closes every connection pool created by Borrow.
func (p *SchemaPool[T]) Cleanup() {
	p.mu.Lock()
	cleanups := p.cleanups
	p.cleanups = nil
	p.idle = nil
	p.mu.Unlock()

	for _, fn := range cleanups {
		fn()
	}
}
