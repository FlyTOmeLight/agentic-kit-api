package memory

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

func TestHybridRecallPostgreSQL(t *testing.T) {
	svc, store := testService(t)
	svc.WithProjectWriteCheck(allowMemoryProject)
	scope := memory.Scope{
		Kind:    memory.ScopeActorProject,
		Owner:   "alice",
		Actor:   "alice",
		Tenant:  "tenant",
		Project: "project",
	}
	project := access.Scope{TenantID: scope.Tenant, ProjectID: scope.Project}
	ctx := access.WithProjectRead(access.WithScope(t.Context(), project), scope.Owner, project)

	create := func(doc memory.Document) *memory.Entry {
		t.Helper()
		entry, err := svc.Create(ctx, "alice", "alice", doc.SubjectKey, doc)
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	personalDoc := factDocument(scope, "数据库回滚步骤", "维护手册", "部署流程")
	personalDoc.Conditions.TaskTags = []string{"Ops"}
	personal := create(personalDoc)
	sharedScope := memory.Scope{Kind: memory.ScopeProjectShared, Tenant: scope.Tenant, Project: scope.Project}
	shared := create(factDocument(sharedScope, "应急手册", "现场处置", "数据库回滚步骤；部分署名"))
	create(factDocument(scope, "数据", "只有一个查询二元组", "的 是"))

	longQuery := "请帮我查一下生产环境数据库回滚怎么做"
	hybrid := memory.RecallFilter{Mode: memory.RecallModeHybrid}
	assertRecall := func(query string, filter memory.RecallFilter, want ...string) {
		t.Helper()
		entries := recallInTx(t, ctx, svc, store, scope, "", query, filter)
		var got []string
		for _, entry := range entries {
			got = append(got, entry.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("recall %q with %+v = %v, want %v", query, filter, got, want)
		}
	}
	assertRecall(longQuery, memory.RecallFilter{Mode: memory.RecallModeExact})
	assertRecall(longQuery, hybrid, personal.ID, shared.ID)
	assertRecall(longQuery, memory.RecallFilter{Mode: hybrid.Mode, MaxEntries: 1}, personal.ID)
	assertRecall(longQuery, memory.RecallFilter{Mode: hybrid.Mode, MaxBytes: personal.MaterialBytes()}, personal.ID)
	assertRecall(
		longQuery,
		memory.RecallFilter{Mode: hybrid.Mode, Terms: []string{"部署"}, Tags: []string{"OPS"}},
		personal.ID,
	)
	assertRecall(longQuery, memory.RecallFilter{Mode: hybrid.Mode, Tags: []string{"missing"}})
	assertRecall("", memory.RecallFilter{Terms: []string{"部署"}}, personal.ID)
	for _, query := range []string{"的", "是", "的是", "的 是", "!!! & |"} {
		assertRecall(query, hybrid)
	}

	err := store.DB().
		Model(&table.MemoryEntry{}).
		Where("id = ?", personal.ID).
		UpdateColumn("search_vector", nil).
		Error
	if err != nil {
		t.Fatal(err)
	}
	assertRecall(longQuery, hybrid, shared.ID, personal.ID)
	_, err = svc.RecallTx(
		ctx,
		store.DB(),
		scope,
		memory.AudiencePrivate,
		"",
		"",
		memory.RecallFilter{Mode: "vector"},
	)
	if !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("invalid mode error = %v", err)
	}
}

func TestSearchProjectionLifecyclePostgreSQL(t *testing.T) {
	svc, store := testService(t)
	ctx := archiveTestContext()
	scope := archiveTestScope("owner")
	doc := factDocument(scope, "Rollback", "部署流程", "Use release_tag")
	doc.Conditions.TaskTags = []string{"OPS"}
	entry, err := svc.Create(ctx, "owner", "actor", "create", doc)
	if err != nil {
		t.Fatal(err)
	}
	assertProjection := func(wantText string, lexemes ...string) {
		t.Helper()
		var row table.MemoryEntry
		if err := store.DB().Take(&row, "id = ?", entry.ID).Error; err != nil {
			t.Fatal(err)
		}
		if row.SearchText != wantText || row.SearchVector == nil {
			t.Fatalf("search projection: text=%q, vector=%v", row.SearchText, row.SearchVector)
		}
		for _, lexeme := range lexemes {
			if !strings.Contains(*row.SearchVector, lexeme) {
				t.Fatalf("missing %q in %s", lexeme, *row.SearchVector)
			}
		}
	}
	assertProjection("rollback 部 署 部署 流 署流 程 流程 ops use release tag", "'rollback':1A", "'部署':4B", "'ops':9C")

	doc.Summary = "修订"
	entry, err = svc.Update(ctx, "owner", "actor", "update", entry.ID, entry.Revision, doc)
	if err != nil {
		t.Fatal(err)
	}
	assertProjection("rollback 修 订 修订 ops use release tag", "'修订':4B", "'ops':5C")
	entry, err = svc.Retire(ctx, "owner", "actor", "retire", entry.ID, entry.Revision)
	if err != nil {
		t.Fatal(err)
	}
	doc.Summary = "恢复"
	entry, err = svc.Restore(ctx, "owner", "actor", "restore", entry.ID, entry.Revision, doc)
	if err != nil {
		t.Fatal(err)
	}
	assertProjection("rollback 恢 复 恢复 ops use release tag", "'恢复':4B", "'ops':5C")
}

func TestHybridRecallBoundsPostgreSQLFullTextInput(t *testing.T) {
	svc, store := testService(t)
	ctx := archiveTestContext()
	scope := archiveTestScope("owner")
	var body strings.Builder
	for r, count := rune(0x20000), 0; count < 60000; r++ {
		if unicode.Is(unicode.Han, r) {
			body.WriteRune(r)
			count++
		}
	}
	entry, err := svc.Create(ctx, "owner", "actor", "create",
		factDocument(scope, "Rollback", "safe database", body.String()))
	if err != nil {
		t.Fatal(err)
	}
	var query strings.Builder
	query.WriteString(strings.Repeat("x", 2048))
	query.WriteString(" rollback database")
	for i := range 50000 {
		query.WriteString(" unique")
		query.WriteString(strconv.Itoa(i))
	}
	entries := recallInTx(t, ctx, svc, store, scope, "", query.String(), memory.RecallFilter{
		Mode: memory.RecallModeHybrid, MaxBytes: -1,
	})
	if len(entries) != 1 || entries[0].ID != entry.ID {
		t.Fatalf("oversized full-text input yielded %d matches, want 1", len(entries))
	}
}
