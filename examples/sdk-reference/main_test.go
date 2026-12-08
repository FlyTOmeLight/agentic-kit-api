package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTenantRoundTripperClonesRequest(t *testing.T) {
	for _, project := range []string{"", "project"} {
		req := httptest.NewRequest(http.MethodGet, "https://api.test/v1/sessions", nil)
		req.Header.Set("Authorization", "Bearer user")
		req.Header.Set("X-Forge-Tenant-Id", "original")
		base := transportFunc(func(clone *http.Request) (*http.Response, error) {
			if clone == req || clone.Context() != req.Context() ||
				clone.Header.Get("X-Forge-Tenant-Id") != "tenant" ||
				clone.Header.Get("X-Forge-Project-Id") != project ||
				clone.Header.Get("Authorization") != "Bearer user" {
				t.Errorf("unexpected forwarded request: %+v", clone)
			}
			return &http.Response{StatusCode: http.StatusOK}, nil
		})
		transport := TenantRoundTripper{Base: base, TenantID: "tenant", ProjectID: project}
		if _, err := transport.RoundTrip(req); err != nil {
			t.Fatal(err)
		}
		if req.Header.Get("X-Forge-Tenant-Id") != "original" || req.Header.Get("X-Forge-Project-Id") != "" {
			t.Fatalf("original request changed: %v", req.Header)
		}
	}
}

func TestInspectBlockedRuns(t *testing.T) {
	const tenantID = "tenant+id&value"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/internal/v1/ops/blocked-runs" ||
			r.URL.Query().
				Get("tenantID") !=
				tenantID || r.Header.Get("Authorization") != "Bearer ops-secret" ||
			r.Header.Get("X-Forge-Tenant-Id") != "" {
			t.Errorf("unexpected ops request: %s %s", r.Method, r.URL)
		}
		switch r.URL.Query().Get("cursor") {
		case "":
			_, _ = fmt.Fprint(
				w,
				`{"items":[{"id":"run-1","epoch":2,"error":"unknown outcome"}],"nextCursor":"page+2="}`,
			)
		case "page+2=":
			_, _ = fmt.Fprint(w, `{"items":[{"id":"run-2","epoch":3}]}`)
		default:
			t.Errorf("unexpected cursor %q", r.URL.Query().Get("cursor"))
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	want := []BlockedRun{{ID: "run-1", Epoch: 2, Error: "unknown outcome"}, {ID: "run-2", Epoch: 3}}
	got, err := InspectBlockedRuns(t.Context(), server.Client(), server.URL+"/api", "ops-secret", tenantID)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("inspect = %+v, %v", got, err)
	}
}

func TestInspectBlockedRunsRejectsRedirectAndInvalidJSON(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		handles    http.HandlerFunc
	}{
		{name: "redirect", want: "HTTP 307", handles: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/target" {
				t.Error("Ops client followed redirect")
				return
			}
			http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
		}},
		{name: "invalid JSON", want: "decode blocked runs", handles: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"items":[`)
		}},
		{name: "oversized page", want: "exceeds", handles: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(
				w,
				`{"items":[{"id":"run-1","epoch":1,"error":"%s"}]}`,
				strings.Repeat("x", maxBlockedRunsPageBytes),
			)
		}},
		{name: "two-page cursor cycle", want: "repeated cursor", handles: func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("cursor") {
			case "":
				_, _ = fmt.Fprint(w, `{"items":[{"id":"run-1","epoch":1}],"nextCursor":"cursor-a"}`)
			case "cursor-a":
				_, _ = fmt.Fprint(w, `{"items":[{"id":"run-2","epoch":1}],"nextCursor":"cursor-b"}`)
			case "cursor-b":
				_, _ = fmt.Fprint(w, `{"items":[{"id":"run-3","epoch":1}],"nextCursor":"cursor-a"}`)
			default:
				t.Errorf("unexpected cursor %q", r.URL.Query().Get("cursor"))
				w.WriteHeader(http.StatusBadRequest)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(tc.handles)
			defer server.Close()
			if _, err := InspectBlockedRuns(
				t.Context(),
				server.Client(),
				server.URL,
				"ops-secret",
				"tenant",
			); err == nil ||
				!strings.Contains(err.Error(), tc.want) {
				t.Fatalf("inspect error = %v, want %s", err, tc.want)
			}
		})
	}
}

func TestConsumeRunEventsResumesFromHandledEvent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/runs/run/events" || r.Header.Get("Last-Event-ID") != "run:1" {
			t.Errorf("unexpected stream request: %s after %q", r.URL, r.Header.Get("Last-Event-ID"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event:ModelContentDelta\ndata:{\"delta\":\"part\"}\n\n"+
			"event:RunStarted\nid:run:2\ndata:{\"seq\":2}\n\n"+
			"event:RunCompleted\nid:run:3\ndata:{\"seq\":3}\n\n")
	}))
	t.Cleanup(server.Close)
	client, err := sdk.NewClient(server.URL, "user-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	rejected := errors.New("callback rejected completion")
	for _, callbackErr := range []error{nil, rejected} {
		var kinds []string
		cursor, err := consumeRunEvents(
			t.Context(),
			client.Runs,
			"run",
			"run:1",
			func(item sdk.RunStreamItem) (bool, error) {
				kinds = append(kinds, item.EventType)
				if item.EventType == "RunCompleted" {
					return true, callbackErr
				}
				return false, nil
			},
		)
		wantCursor := "run:3"
		if callbackErr != nil {
			wantCursor = "run:2"
		}
		wantKinds := []string{sdk.EventModelContentDelta, "RunStarted", "RunCompleted"}
		if !errors.Is(err, callbackErr) || cursor != wantCursor || !reflect.DeepEqual(kinds, wantKinds) {
			t.Fatalf("consume: cursor=%s events=%v err=%v", cursor, kinds, err)
		}
	}
}

func TestFollowRunConsumesSingleHumanDecision(t *testing.T) {
	for _, tc := range []struct {
		name, event, status, route, answer, review, wantErr string
	}{
		{
			name:    "clarification",
			event:   "ClarificationRequested",
			status:  string(sdk.WaitingClarification),
			route:   "/v1/runs/run/answer",
			answer:  "Engineers",
			wantErr: "waiting for an answer to step step-2",
		},
		{
			name:    "review",
			event:   "RunNeedsReview",
			status:  string(sdk.NeedsReview),
			route:   "/v1/runs/run/resolve",
			review:  "Approved",
			wantErr: "waiting for a review of step step-2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opens, submits int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/runs/run/events":
					opens++
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(
						w,
						"event:%s\nid:run:%d\ndata:{\"seq\":%d}\n\n",
						tc.event,
						opens,
						opens,
					)
				case "/v1/runs/run":
					w.Header().Set("Content-Type", "application/json")
					step := fmt.Sprintf("step-%d", opens)
					_, _ = fmt.Fprintf(
						w,
						`{"id":"run","status":%q,"waitingStep":%q,"error":"confirm %s"}`,
						tc.status,
						step,
						step,
					)
				case tc.route:
					submits++
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			client, err := sdk.NewClient(server.URL, "user-token", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			err = followRun(t.Context(), client.Runs, "run", tc.answer, tc.review)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || submits != 1 {
				t.Fatalf(
					"followRun: err=%v submits=%d, want %q with 1 submit",
					err,
					submits,
					tc.wantErr,
				)
			}
		})
	}
}

func TestFollowRunReportsTerminalRunRetryFailure(t *testing.T) {
	var opens, gets int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/runs/run/events":
			opens++
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(
				w,
				"event:RunRetry\nid:run:2\ndata:{\"seq\":2,\"kind\":\"RunRetry\",\"payload\":{\"status\":\"Failed\"}}\n\n",
			)
		case "/v1/runs/run":
			gets++
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"id":"run","status":"Failed","error":"attempts exhausted"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := sdk.NewClient(server.URL, "user-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	err = followRun(t.Context(), client.Runs, "run", "", "")
	if err == nil || !strings.Contains(err.Error(), "status=Failed: attempts exhausted") || opens != 1 ||
		gets != 1 {
		t.Fatalf("followRun: err=%v opens=%d gets=%d", err, opens, gets)
	}
}
