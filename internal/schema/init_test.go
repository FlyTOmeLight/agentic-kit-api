package schema_test

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/sandboxcenter"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/schema"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
)

func TestInitCreatesTargetSchemaAndIsRepeatable(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL required for PostgreSQL integration tests")
	}
	ctx := context.Background()
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	name := "test_" + durable.NewID()
	if err = admin.WithContext(ctx).Exec("CREATE SCHEMA " + name).Error; err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	db, err := gorm.Open(postgres.Open(u.String()), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.WithContext(ctx).Exec("DROP SCHEMA " + name + " CASCADE").Error; err != nil {
			t.Error(err)
		}
		pool, _ := admin.DB()
		_ = pool.Close()
	})
	for i := 0; i < 2; i++ {
		if err = schema.Init(ctx, db); err != nil {
			t.Fatalf("init %d: %v", i, err)
		}
	}
	t.Run("ops partial indexes", func(t *testing.T) { verifyOpsIndexes(t, db) })
	for _, model := range []any{
		&table.Agent{}, &table.AgentVersion{}, &table.Session{}, &table.Run{},
		&table.Goal{}, &table.Evaluation{}, &table.Step{}, &table.Event{}, &table.Message{},
		&table.RunEnvironment{}, &table.Usage{},
	} {
		if !db.Migrator().HasTable(model) {
			t.Fatalf("missing table for %T", model)
		}
	}
	if !db.Migrator().HasColumn(&table.RunEnvironment{}, "saved_checkpoint") {
		t.Fatal("workspace checkpoint column missing")
	}
	var searchType string
	if err := db.Raw(`SELECT pg_typeof(search_vector)::text FROM (SELECT (NULL::memory_entry).search_vector) r`).
		Row().Scan(&searchType); err != nil || searchType != "tsvector" {
		t.Fatalf("search_vector type = %q, err = %v", searchType, err)
	}
	for _, model := range []struct {
		value   any
		columns []string
	}{
		{value: &sandboxcenter.Sandbox{}, columns: []string{"project_id", "session_id", "reusable", "idle_expires_at", "max_expires_at", "auto_restore_from_sandbox_id"}},
		{value: &sandboxcenter.Lease{}, columns: []string{"acquire_key", "acquire_hash", "resolved_restore_sandbox_id"}},
	} {
		for _, column := range model.columns {
			if !db.Migrator().HasColumn(model.value, column) {
				t.Fatalf("%T missing column %s", model.value, column)
			}
		}
	}
	for _, check := range []struct {
		table, name string
		statuses    []string
	}{
		{table: "sandbox", name: "sandbox_status_check", statuses: []string{"Provisioning", "Active", "Idling", "Idle", "Rebinding", "SaveBlocked", "Releasing", "Destroyed", "Lost"}},
		{table: "durable_run_environment", name: "durable_run_env_status_check", statuses: []string{"Preparing", "Active", "Idle", "Released", "Lost"}},
		{table: "memory_proposal", name: "memory_proposal_scope_kind", statuses: []string{"OwnerPrivate", "ActorPrivate", "ActorProject", "ProjectShared"}},
		{table: "memory_proposal", name: "memory_proposal_status", statuses: []string{"PendingReview", "Applying", "Approved", "Rejected", "Expired"}},
	} {
		var definition string
		if err := db.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_constraint
			WHERE conrelid = to_regclass(?) AND conname = ? AND contype = 'c'`, check.table, check.name).
			Row().Scan(&definition); err != nil {
			t.Fatal(err)
		}
		for _, status := range check.statuses {
			if !strings.Contains(definition, "'"+status+"'") {
				t.Fatalf("%s does not permit %s: %s", check.name, status, definition)
			}
		}
	}
	for _, index := range []struct{ name, columns, predicate string }{
		{name: "sandbox_owner_request_key", columns: "(owner_id, request_key)", predicate: "WHERE (NOT reusable)"},
		{name: "sandbox_lease_acquire_unique", columns: "(holder_run_id, holder_run_epoch, acquire_key)", predicate: "WHERE (acquire_key <> ''::text)"},
		{name: "sandbox_operation_key", columns: "(lease_id, request_key)", predicate: ""},
		{name: "memory_proposal_tenant_owner_key", columns: "(tenant_id, owner_id, request_key)"},
	} {
		var definition string
		if err := db.Raw(`SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?`,
			index.name).
			Row().
			Scan(&definition); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(definition, "CREATE UNIQUE INDEX ") ||
			!strings.Contains(definition, index.columns) ||
			(index.predicate != "" && !strings.Contains(definition, index.predicate)) ||
			(index.predicate == "" && strings.Contains(definition, " WHERE ")) {
			t.Fatalf("unexpected %s definition: %s", index.name, definition)
		}
	}
	for _, index := range []struct{ name, columns, predicate string }{
		{name: "memory_entry_project_active", columns: "(tenant_id, project_id, scope_kind)", predicate: "retired_at IS NULL"},
		{name: "memory_entry_search_vector_gin", columns: "USING gin (search_vector)"},
		{name: "memory_operation_tenant_entry_revision", columns: "(tenant_id, entry_id, applied_revision)", predicate: "applied_revision IS NOT NULL"},
		{name: "memory_proposal_project_queue", columns: "(tenant_id, project_id, target_scope_kind, status, created_at DESC, id)"},
		{name: "memory_proposal_owner_list", columns: "(tenant_id, owner_id, status, created_at DESC, id)"},
		{name: "memory_proposal_target_entry", columns: "(tenant_id, target_entry_id)", predicate: "target_entry_id <> ''"},
		{name: "memory_operation_proposal_id", columns: "(proposal_id)", predicate: "proposal_id <> ''"},
	} {
		var definition string
		if err := db.Raw(`SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?`,
			index.name).
			Row().
			Scan(&definition); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(definition, index.columns) || !strings.Contains(definition, index.predicate) {
			t.Fatalf("unexpected %s definition: %s", index.name, definition)
		}
	}
	if !db.Migrator().HasColumn(&table.Run{}, "waiting_step") ||
		!db.Migrator().HasColumn(&table.Run{}, "waiting_kind") {
		t.Fatal("waiting columns missing")
	}
	for _, column := range []string{
		"parent_session_id", "forked_through_seq", "fork_count",
		"restore_from_sandbox_id", "restore_from_profile_id",
	} {
		if !db.Migrator().HasColumn(&table.Session{}, column) {
			t.Fatalf("session column %s missing", column)
		}
	}
	for _, column := range []string{
		"goal_id", "parent_run_id", "parent_step_id", "waiting_external_ref",
		"pending_steer", "compacted_summary", "first_kept_seq", "stall_mark",
		"tokens_used", "cost_usd",
	} {
		if !db.Migrator().HasColumn(&table.Run{}, column) {
			t.Fatalf("run column %s missing", column)
		}
	}
	if err = db.Exec(
		`INSERT INTO durable_run (id, tenant_id, project_id, owner_id, session_id, request_key, request_hash, spec, status, deadline, max_attempts, waiting_kind)
		 VALUES ('x','t','','o','s','k','h','{}','Queued',clock_timestamp(),1,'Bogus')`,
	).Error; err == nil {
		t.Fatal("waiting_kind constraint missing")
	}
	for i, status := range []string{"WaitingExternal", "Blocked"} {
		if err = db.Exec(
			`INSERT INTO durable_run (id, tenant_id, project_id, owner_id, session_id, request_key, request_hash, spec, status, deadline, max_attempts)
			 VALUES (?, 't', '', 'o', 's', ?, 'h', '{}', ?, clock_timestamp(), 1)`,
			"status_"+status,
			"status_key_"+status,
			status,
		).Error; err != nil {
			t.Fatalf("insert run %d with status %s: %v", i, status, err)
		}
	}
	if err = db.Exec(
		`INSERT INTO durable_run (id, tenant_id, project_id, owner_id, session_id, request_key, request_hash, spec, status, deadline, max_attempts)
		 VALUES ('bad_status','t','','o','s','bad_status_key','h','{}','Bogus',clock_timestamp(),1)`,
	).Error; err == nil {
		t.Fatal("run status constraint missing")
	}
}

func verifyOpsIndexes(t *testing.T, db *gorm.DB) {
	t.Helper()
	doc, err := os.ReadFile("../../docs/ops-inspection-upgrade.md")
	if err != nil {
		t.Fatal(err)
	}
	normalizedDoc := strings.Join(strings.Fields(string(doc)), " ")
	for _, tc := range []struct {
		name, table, anchor, status, definition, ddl string
	}{
		{
			name: "durable_run_blocked", table: "durable_run", anchor: "updated_at", status: "Blocked",
			definition: "(updated_at, id)", ddl: table.RunBlockedIndex,
		},
		{
			name: "sandbox_save_blocked", table: "sandbox", anchor: "COALESCE(stopped_at, created_at)", status: "SaveBlocked",
			definition: "(COALESCE(stopped_at, created_at), id)", ddl: sandboxcenter.SandboxSaveBlockedIndex,
		},
		{
			name: "memory_operation_pending", table: "memory_operation", anchor: "created_at", status: "Pending",
			definition: "(created_at, id)", ddl: table.MemoryOperationPendingIndex,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			migration := strings.Replace(tc.ddl, "CREATE INDEX ", "CREATE INDEX CONCURRENTLY ", 1)
			if !strings.Contains(normalizedDoc, strings.Join(strings.Fields(migration), " ")) {
				t.Fatal("concurrent index upgrade differs from schema initialization")
			}
			var def string
			var valid bool
			err := db.Raw(`SELECT pg_get_indexdef(i.indexrelid), i.indisvalid
				FROM pg_index i WHERE i.indexrelid = to_regclass(?) AND i.indrelid = to_regclass(?)`,
				tc.name, tc.table).Row().Scan(&def, &valid)
			if err != nil || !valid || !strings.Contains(def, tc.definition) ||
				!strings.HasSuffix(def, " WHERE (status = '"+tc.status+"'::text)") {
				t.Fatalf("definition = %q, valid=%t, err=%v", def, valid, err)
			}
			err = db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
					return err
				}
				var lines []string
				explain := "EXPLAIN (COSTS OFF) SELECT id FROM " + tc.table + " WHERE status = '" + tc.status +
					"' AND " + tc.anchor + " <= statement_timestamp() - (? * interval '1 second')" +
					" AND (" + tc.anchor + ", id) > (statement_timestamp() - interval '1 day', ?)" +
					" ORDER BY " + tc.anchor + " ASC, id ASC LIMIT 51"
				if err := tx.Raw(explain, 60, "after-id").Scan(&lines).Error; err != nil {
					return err
				}
				plan := strings.Join(lines, "\n")
				if !strings.Contains(plan, "using "+tc.name) ||
					!strings.Contains(plan, "Index Cond:") ||
					!strings.Contains(plan, "statement_timestamp()") ||
					!strings.Contains(plan, "ROW(") {
					t.Errorf("expected age and cursor index conditions for %s:\n%s", tc.name, plan)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
