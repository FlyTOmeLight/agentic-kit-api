package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

// TenantRoundTripper adds the selected Forge scope to user SDK requests.
type TenantRoundTripper struct {
	Base                http.RoundTripper
	TenantID, ProjectID string
}

func (t TenantRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("X-Forge-Tenant-Id", t.TenantID)
	if t.ProjectID != "" {
		clone.Header.Set("X-Forge-Project-Id", t.ProjectID)
	}
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

type BlockedRun struct {
	ID    string `json:"id"`
	Epoch int64  `json:"epoch"`
	Error string `json:"error"`
}

const maxBlockedRunsPageBytes = 4 << 20

// InspectBlockedRuns uses a dedicated Ops credential against the internal route.
func InspectBlockedRuns(
	ctx context.Context, httpClient *http.Client, baseURL, opsToken, tenantID string,
) ([]BlockedRun, error) {
	endpoint, err := url.Parse(baseURL)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return nil, errors.New("invalid Ops base URL")
	}
	if strings.TrimSpace(opsToken) == "" || tenantID == "" {
		return nil, errors.New("Ops credential and tenant ID are required")
	}
	endpoint = endpoint.JoinPath("internal/v1/ops/blocked-runs")
	q := url.Values{"tenantID": {tenantID}}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	// Use the caller's transport and timeout without its cookies or redirect policy.
	opsClient := &http.Client{
		Transport: httpClient.Transport, Timeout: httpClient.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	seenCursors := map[string]struct{}{"": {}}
	var runs []BlockedRun
	for {
		endpoint.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+opsToken)
		resp, err := opsClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("inspect blocked runs: HTTP %d", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBlockedRunsPageBytes+1))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("read blocked runs: %w", err)
		}
		if len(body) > maxBlockedRunsPageBytes {
			return nil, fmt.Errorf("blocked runs page exceeds %d bytes", maxBlockedRunsPageBytes)
		}
		var page struct {
			Items      []BlockedRun `json:"items"`
			NextCursor string       `json:"nextCursor"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("decode blocked runs: %w", err)
		}
		if page.Items == nil {
			return nil, errors.New("invalid blocked runs page")
		}
		runs = append(runs, page.Items...)
		if page.NextCursor == "" {
			return runs, nil
		}
		if _, seen := seenCursors[page.NextCursor]; seen {
			return nil, errors.New("invalid blocked runs page: repeated cursor")
		}
		seenCursors[page.NextCursor] = struct{}{}
		q.Set("cursor", page.NextCursor)
	}
}

type options struct {
	baseURL, tenantID, projectID                 string
	model, modelURL, modelKeyEnv                 string
	pdfArtifact, imageURI, imageMediaType, query string
	answer, reviewResult, reviewToolURL          string
	unblockRun, unblockReason                    string
	inspectBlocked                               bool
	timeout                                      time.Duration
}

func main() {
	var opt options
	flag.StringVar(&opt.baseURL, "base-url", os.Getenv("AGENTIC_BASE_URL"), "Agentic Kit API base URL")
	flag.StringVar(&opt.tenantID, "tenant-id", os.Getenv("AGENTIC_TENANT_ID"), "Forge tenant ID")
	flag.StringVar(&opt.projectID, "project-id", os.Getenv("AGENTIC_PROJECT_ID"), "optional Forge project ID")
	flag.StringVar(&opt.model, "model", "", "multimodal model name")
	flag.StringVar(&opt.modelURL, "model-url", "", "model API base URL as seen by the worker")
	flag.StringVar(
		&opt.modelKeyEnv,
		"model-key-env",
		"",
		"name of the model key environment variable on the worker",
	)
	flag.StringVar(&opt.pdfArtifact, "pdf-artifact", "", "artifact:// reference to a ready PDF file")
	flag.StringVar(&opt.imageURI, "image-uri", "", "artifact:// reference or public HTTPS image URL")
	flag.StringVar(&opt.imageMediaType, "image-media-type", "image/png", "MIME type of the image")
	flag.StringVar(
		&opt.query,
		"query",
		"Compare the attached PDF and image. Ask which audience the summary is for.",
		"message to send",
	)
	flag.StringVar(&opt.answer, "answer", "", "user's answer if the run requests clarification")
	flag.StringVar(&opt.reviewResult, "review-result", "", "reviewer's decision/result if the run needs review")
	flag.StringVar(
		&opt.reviewToolURL,
		"review-tool-url",
		"",
		"optional Unsafe HTTP tool endpoint in a test environment",
	)
	flag.BoolVar(&opt.inspectBlocked, "inspect-blocked", false, "list blocked runs in the selected tenant")
	flag.StringVar(&opt.unblockRun, "unblock-run", "", "inspect and unblock this run ID")
	flag.StringVar(&opt.unblockReason, "unblock-reason", "", "operator's reason for unblocking")
	flag.DurationVar(&opt.timeout, "timeout", 5*time.Minute, "overall workflow deadline")
	flag.Parse()

	interrupt, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(interrupt, opt.timeout)
	err := execute(ctx, opt, os.Getenv("AGENTIC_TOKEN"), os.Getenv("AGENTIC_OPS_TOKEN"))
	cancel()
	stop()
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func execute(ctx context.Context, opt options, userToken, opsToken string) error {
	if opt.baseURL == "" || opt.tenantID == "" || opt.timeout <= 0 {
		return errors.New("supply -base-url, -tenant-id and a positive -timeout")
	}
	inspect := opt.inspectBlocked || opt.unblockRun != ""
	if inspect && (strings.TrimSpace(opsToken) == "" || opsToken == userToken) {
		return errors.New("supply a separate AGENTIC_OPS_TOKEN for inspection")
	}
	if opt.unblockRun != "" && strings.TrimSpace(opt.unblockReason) == "" {
		return errors.New("supply -unblock-reason for the selected run")
	}
	if !inspect && (opt.model == "" || opt.modelURL == "" || opt.pdfArtifact == "" || opt.imageURI == "") {
		return errors.New("supply -model, -model-url, -pdf-artifact and -image-uri")
	}
	var blocked []BlockedRun
	if inspect {
		var err error
		blocked, err = InspectBlockedRuns(
			ctx,
			&http.Client{Timeout: 10 * time.Second},
			opt.baseURL,
			opsToken,
			opt.tenantID,
		)
		if err != nil {
			return err
		}
		log.Printf("blocked runs=%d", len(blocked))
		for _, run := range blocked {
			log.Printf("blocked run=%s epoch=%d detail=%q", run.ID, run.Epoch, run.Error)
		}
		if opt.unblockRun == "" {
			return nil
		}
	}
	client, err := sdk.NewClient(opt.baseURL, userToken, &http.Client{
		Transport: TenantRoundTripper{TenantID: opt.tenantID, ProjectID: opt.projectID},
	})
	if err != nil {
		return err
	}
	defer client.Close()
	if opt.unblockRun != "" {
		for _, run := range blocked {
			if run.ID != opt.unblockRun {
				continue
			}
			err := client.Runs.Unblock(
				ctx,
				&sdk.UnblockRunRequest{ID: run.ID, Epoch: run.Epoch, Reason: opt.unblockReason},
			)
			if err != nil {
				return fmt.Errorf("unblock run %s: %w", run.ID, err)
			}
			resumed, err := client.Runs.Get(ctx, &sdk.GetRunRequest{ID: run.ID})
			if err != nil {
				return fmt.Errorf("get run after unblock: %w", err)
			}
			log.Printf("unblocked run=%s status=%s epoch=%d", resumed.ID, resumed.Status, resumed.Epoch)
			return nil
		}
		return fmt.Errorf("run %s was absent from the tenant's blocked runs", opt.unblockRun)
	}
	return runConversation(ctx, client, opt)
}

func runConversation(ctx context.Context, client *sdk.Client, opt options) error {
	config := sdk.AgentConfig{
		Prompt: &sdk.PromptSpec{
			Inline: "Analyze the attachments. Use ask_for_clarification to ask which audience the summary is for.",
		},
		Model: sdk.ModelSpec{
			Name: opt.model, BaseURL: opt.modelURL, APIKeyEnv: opt.modelKeyEnv, Stream: new(true),
			InputModalities: []string{"text", "image", "document"},
		},
		MaxTurns: 12,
		Tools: []sdk.ToolSpec{
			{
				Name:        "ask_for_clarification",
				Description: "Ask the user a clarification question",
				Policy:      sdk.ReadOnly,
				Parameters: json.RawMessage(
					`{"type":"object","properties":{"question":{"type":"string"}},"required":["question"]}`,
				),
			},
		},
	}
	if opt.reviewToolURL != "" {
		config.Prompt.Inline += " After clarification, call the submit_summary tool with your draft."
		config.Tools = append(config.Tools, sdk.ToolSpec{
			Name:        "submit_summary",
			Description: "Submit a draft to the demo review tool",
			URL:         opt.reviewToolURL,
			Policy:      sdk.Unsafe,
			Parameters: json.RawMessage(
				`{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`,
			),
		})
	}
	agent, err := client.Agents.Create(ctx, &sdk.CreateAgentRequest{Name: "SDK Reference", Config: config})
	if err != nil {
		return fmt.Errorf("create agent: %w", err)
	}
	version, err := client.Agents.Publish(ctx, &sdk.PublishAgentRequest{ID: agent.ID, Revision: agent.Revision})
	if err != nil {
		return fmt.Errorf("publish agent: %w", err)
	}
	log.Printf("agent=%s published version=%d", agent.ID, version.Number)
	const title = "SDK Reference PDF Review"
	session, err := client.Sessions.Create(ctx, &sdk.CreateSessionRequest{AgentID: agent.ID, Title: title})
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	image := sdk.Attachment{
		Kind:      sdk.AttachmentImage,
		URI:       opt.imageURI,
		Name:      "image",
		MediaType: opt.imageMediaType,
	}
	if strings.HasPrefix(opt.imageURI, "artifact://") {
		image.ArtifactURI, image.URI, image.Name = opt.imageURI, "", ""
	}
	request := &sdk.SendMessageRequest{
		SessionID: session.ID, IdempotencyKey: session.ID + "-1", Query: opt.query,
		Attachments: []sdk.Attachment{
			{
				Kind:        sdk.AttachmentDocument,
				ArtifactURI: opt.pdfArtifact,
				MediaType:   "application/pdf",
			},
			image,
		},
	}
	first, err := client.Sessions.SendMessage(ctx, request)
	if err != nil {
		return fmt.Errorf("send message: %w", err)
	}
	replay, err := client.Sessions.SendMessage(ctx, request)
	if err != nil {
		return fmt.Errorf("replay message: %w", err)
	}
	if !first.Created || replay.Created || first.ID == "" || replay.ID != first.ID {
		return errors.New("idempotent replay returned an unexpected result")
	}
	log.Printf("session=%s run=%s verified idempotent replay", session.ID, first.ID)
	if err := followRun(ctx, client.Runs, first.ID, opt.answer, opt.reviewResult); err != nil {
		return fmt.Errorf("run %s: %w", first.ID, err)
	}
	return findAndForkSession(ctx, client.Sessions, session)
}

func isTerminalRetryEvent(event *sdk.Event) bool {
	if event == nil || len(event.Payload) == 0 {
		return false
	}
	var payload struct {
		Status sdk.Status `json:"status"`
	}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return false
	}
	return payload.Status == sdk.Failed || payload.Status == sdk.Blocked || payload.Status == sdk.Canceled
}

func followRun(ctx context.Context, runs sdk.RunAPI, runID, answer, review string) error {
	var after string
	for interrupted := 0; ; {
		log.Printf("open event stream run=%s after=%q", runID, after)
		cursor, err := consumeRunEvents(ctx, runs, runID, after, func(item sdk.RunStreamItem) (bool, error) {
			if item.Delta != nil {
				log.Printf(
					"%s turn=%d offset=%d %q",
					item.EventType,
					item.Delta.Turn,
					item.Delta.Offset,
					item.Delta.Delta,
				)
				return false, nil
			}
			log.Printf("%s id=%s", item.EventType, item.ID)
			switch item.EventType {
			case "ClarificationRequested",
				"RunNeedsReview",
				"RunBlocked",
				"RunCompleted",
				"RunFailed",
				"RunCanceled":
				return true, nil
			case "RunRetry":
				return isTerminalRetryEvent(item.Event), nil
			}
			return false, nil
		})
		if errors.Is(err, io.ErrUnexpectedEOF) {
			interrupted++
			if interrupted <= 2 {
				after = cursor
				continue
			}
			return fmt.Errorf("consume events after %q: %w", cursor, err)
		}
		eof := errors.Is(err, io.EOF)
		if err != nil && !eof {
			return fmt.Errorf("consume events after %q: %w", cursor, err)
		}
		after = cursor
		run, getErr := runs.Get(ctx, &sdk.GetRunRequest{ID: runID})
		if getErr != nil {
			return getErr
		}
		var resumeErr error
		switch run.Status {
		case sdk.WaitingClarification:
			if strings.TrimSpace(answer) == "" {
				return fmt.Errorf("waiting for an answer to step %s: %s", run.WaitingStep, run.Error)
			}
			resumeErr = runs.Answer(ctx, &sdk.AnswerRunRequest{
				ID:                  run.ID,
				SupplyResultRequest: sdk.SupplyResultRequest{StepID: run.WaitingStep, Result: answer},
			})
			if resumeErr == nil {
				answer, interrupted = "", 0
			}
		case sdk.NeedsReview:
			if strings.TrimSpace(review) == "" {
				return fmt.Errorf("waiting for a review of step %s: %s", run.WaitingStep, run.Error)
			}
			resumeErr = runs.Resolve(ctx, &sdk.ResolveRunRequest{
				ID:                  run.ID,
				SupplyResultRequest: sdk.SupplyResultRequest{StepID: run.WaitingStep, Result: review},
			})
			if resumeErr == nil {
				review, interrupted = "", 0
			}
		case sdk.Completed:
			return nil
		case sdk.Blocked, sdk.Failed, sdk.Canceled:
			return fmt.Errorf("status=%s: %s", run.Status, run.Error)
		default:
			if eof {
				interrupted++
				if interrupted > 2 {
					return fmt.Errorf("consume events after %q: %w", cursor, err)
				}
				continue
			}
			interrupted = 0
		}
		if resumeErr != nil {
			return fmt.Errorf("resume %s step %s: %w", run.Status, run.WaitingStep, resumeErr)
		}
	}
}

func consumeRunEvents(
	ctx context.Context, runs sdk.RunAPI, runID, after string, visit func(sdk.RunStreamItem) (bool, error),
) (string, error) {
	body, err := runs.OpenEvents(ctx, &sdk.OpenRunEventsRequest{ID: runID, LastEventID: after})
	if err != nil {
		return after, err
	}
	reader := sdk.NewRunEventReader(body)
	defer reader.Close()
	for {
		item, err := reader.Next()
		if err != nil {
			return after, err
		}
		stop, err := visit(item)
		if err != nil {
			return after, err
		}
		if id := reader.LastEventID(); id != "" {
			after = id
		}
		if stop {
			return after, nil
		}
	}
}

func findAndForkSession(ctx context.Context, sessions sdk.SessionAPI, session *sdk.Session) error {
	messages, err := sessions.ListMessages(ctx, &sdk.ListMessagesRequest{
		SessionID: session.ID, ListMessagesOptions: sdk.ListMessagesOptions{Limit: 200},
	})
	if err != nil {
		return fmt.Errorf("list messages: %w", err)
	}
	var hasPDF, hasImage bool
	artifacts := 0
	toolCalls := make(map[string]bool)
	for _, message := range messages.Items {
		if message.Role == "assistant" {
			for _, call := range message.ToolCalls {
				toolCalls[call.ID] = true
			}
		}
		if message.Kind == "User" {
			for _, attachment := range message.Attachments {
				hasPDF = hasPDF ||
					(attachment.Kind == sdk.AttachmentDocument && attachment.MediaType == "application/pdf" &&
						attachment.ID != "" && attachment.URI == attachment.ArtifactURI && attachment.ArtifactURI != "")
				hasImage = hasImage || (attachment.Kind == sdk.AttachmentImage && attachment.URI != "")
				log.Printf(
					"attachment seq=%d type=%s name=%q",
					message.Seq,
					attachment.Kind,
					attachment.Name,
				)
			}
		}
		for _, file := range message.Artifacts {
			if file.Path == "" || !toolCalls[message.ToolCallID] {
				return fmt.Errorf(
					"file artifact at message %d lacks its path or assistant tool call",
					message.Seq,
				)
			}
			artifacts++
			log.Printf(
				"artifact seq=%d toolCall=%s action=%s path=%q",
				message.Seq,
				message.ToolCallID,
				file.Action,
				file.Path,
			)
		}
	}
	if !hasPDF || !hasImage {
		return errors.New("user message lacks the frozen PDF or image attachment")
	}
	log.Printf("messages=%d file artifacts=%d", len(messages.Items), artifacts)
	matched, err := sessions.List(ctx, &sdk.ListSessionsRequest{
		ListSessionsOptions: sdk.ListSessionsOptions{AgentID: session.AgentID, Query: "PDF Review"},
	})
	if err != nil {
		return fmt.Errorf("search sessions: %w", err)
	}
	if !slices.ContainsFunc(matched.Items, func(candidate sdk.Session) bool { return candidate.ID == session.ID }) {
		return errors.New("title search did not return the session")
	}
	branch, err := sessions.Fork(ctx, &sdk.ForkSessionRequest{SessionID: session.ID, Title: "SDK Reference Fork"})
	if err != nil {
		return fmt.Errorf("fork session: %w", err)
	}
	if branch.ParentSessionID != session.ID || branch.ForkedThroughSeq == nil || *branch.ForkedThroughSeq <= 0 {
		return errors.New("fork did not record the parent session and message cutoff")
	}
	log.Printf("fork=%s parent=%s through=%d", branch.ID, branch.ParentSessionID, *branch.ForkedThroughSeq)
	return nil
}
