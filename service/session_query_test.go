package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/FlyTOmeLight/server-go/constants"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestSessionTitleQuery(t *testing.T) {
	store := durableTestStore(t)
	agents := []table.Agent{
		{ID: "agent-a", TenantID: "tenant", ProjectID: "project", OwnerID: "owner", Name: "first", Revision: 1},
		{
			ID:        "agent-b",
			TenantID:  "tenant",
			ProjectID: "project",
			OwnerID:   "owner",
			Name:      "second",
			Revision:  1,
		},
	}
	if err := store.DB().Create(&agents).Error; err != nil {
		t.Fatal(err)
	}
	rows := []table.Session{
		{
			ID:        "a",
			TenantID:  "tenant",
			ProjectID: "project",
			OwnerID:   "owner",
			AgentID:   "agent-a",
			Title:     "报告 100%_JuNe\\目录",
		},
		{
			ID:        "b",
			TenantID:  "tenant",
			ProjectID: "project",
			OwnerID:   "owner",
			AgentID:   "agent-a",
			Title:     "报告 100ZZZxJune/目录",
		},
		{
			ID:        "c",
			TenantID:  "tenant",
			ProjectID: "project",
			OwnerID:   "owner",
			AgentID:   "agent-b",
			Title:     "报告 JUNE",
		},
		{
			ID:        "d",
			TenantID:  "other",
			ProjectID: "project",
			OwnerID:   "owner",
			AgentID:   "agent-a",
			Title:     "报告 100%_June\\目录",
		},
		{
			ID:        "e",
			TenantID:  "tenant",
			ProjectID: "other",
			OwnerID:   "owner",
			AgentID:   "agent-a",
			Title:     "报告 100%_June\\目录",
		},
		{
			ID:        "f",
			TenantID:  "tenant",
			ProjectID: "project",
			OwnerID:   "other",
			AgentID:   "agent-a",
			Title:     "报告 100%_June\\目录",
		},
		{ID: "g", TenantID: "tenant", OwnerID: "owner", AgentID: "agent-a", Title: "报告 100%_June\\目录"},
	}
	if err := store.DB().Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	router := NewRouter(t, store, nil, map[string]string{testToken: "owner"})
	for _, tc := range []struct {
		name, keyword, agent, after, project string
		wantIDs                              []string
	}{
		{name: "literal percent", keyword: "%", project: "project", wantIDs: []string{"a"}},
		{name: "literal underscore", keyword: "_", project: "project", wantIDs: []string{"a"}},
		{name: "literal backslash", keyword: "\\", project: "project", wantIDs: []string{"a"}},
		{name: "combined literal and Unicode", keyword: " 100%_june\\目录 ", project: "project", wantIDs: []string{"a"}},
		{name: "Chinese", keyword: "报告", project: "project", wantIDs: []string{"a", "b", "c"}},
		{name: "case-folded with agent and after", keyword: "jUnE", agent: "agent-a", after: "a", project: "project", wantIDs: []string{"b"}},
		{name: "whitespace", keyword: " \t\u3000 ", project: "project", wantIDs: []string{"a", "b", "c"}},
		{name: "omitted", project: "project", wantIDs: []string{"a", "b", "c"}},
		{name: "tenant-only scope", keyword: "报告", wantIDs: []string{"g"}},
		{name: "allowed maximum after trim", keyword: " " + strings.Repeat("字", 200) + " ", project: "project"},
		{name: "SQL metacharacters remain literal", keyword: "' OR true --", project: "project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := url.Values{"agentID": {tc.agent}, "after": {tc.after}}
			if tc.keyword != "" {
				values.Set("query", tc.keyword)
			}
			res := sessionListResponse(router, values, tc.project)
			var page sdk.Page[sdk.Session]
			if res.Code != http.StatusOK {
				t.Fatalf("HTTP %d: %s", res.Code, res.Body)
			}
			if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			ids := make([]string, len(page.Items))
			for i, row := range page.Items {
				ids[i] = row.ID
			}
			if !slices.Equal(ids, tc.wantIDs) {
				t.Fatalf("sessions = %v, want %v", ids, tc.wantIDs)
			}
		})
	}
	for _, term := range []string{strings.Repeat("字", 201), "foo\x00", "\xff"} {
		res := sessionListResponse(router, url.Values{"query": {term}}, "project")
		if res.Code != http.StatusBadRequest {
			t.Errorf("invalid query %q returned %d: %s", term, res.Code, res.Body)
		}
	}
	legacy, err := store.Sessions(
		access.WithScope(t.Context(), access.Scope{TenantID: "tenant", ProjectID: "project"}),
		"owner",
		"agent-a",
		"a",
		1,
	)
	if err != nil || len(legacy) != 1 || legacy[0].ID != "b" {
		t.Fatalf("compatibility list = %+v, %v", legacy, err)
	}
}

func sessionListResponse(router http.Handler, values url.Values, project string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1/sessions?"+values.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set(constants.HeaderProjectID, project)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	return recorder
}
