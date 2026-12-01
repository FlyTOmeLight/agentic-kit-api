package sandboxcenter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	serrors "github.com/FlyTOmeLight/server-go/errors"
	core "github.com/FlyTOmeLight/server-go/pkg"
	"github.com/FlyTOmeLight/server-go/pkg/binder"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
)

type BrowserActionRequest struct {
	ID         string `json:"-" uri:"id"`
	RequestKey string `json:"requestKey"`
	browserpolicy.ActionRequest
}

type BrowserArtifact = browserpolicy.Artifact

type BrowserActionResponse struct {
	Operation *Operation `json:"operation"`
	browserpolicy.Receipt
}

// browser dispatches one browser action against the current sandbox generation.
// @Summary 执行沙箱浏览器动作
// @Tags Sandbox
// @Accept json
// @Produce json
// @Param id path string true "沙箱 ID"
// @Param request body sandboxcenter.BrowserActionRequest true "浏览器动作"
// @Success 200 {object} sandboxcenter.BrowserActionResponse
// @Failure 403 {object} serrors.Error "浏览器能力未授权"
// @Failure 409 {object} serrors.Error "租约或代际冲突"
// @Failure 502 {object} serrors.Error "派发结果未知"
// @Router /v1/sandboxes/{id}/browser [post]
func (h *Controller) browser(c *core.Context) {
	if !h.service.store.browserEnabled {
		respondErr(c, ErrForbidden)
		return
	}
	var req BrowserActionRequest
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, browserpolicy.MaxRequestBytes)
	if err := binder.Bind(c, &req).All().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	result, err := h.service.browserAction(c.Request.Context(), req, func(timeout int) {
		_ = http.NewResponseController(c.Writer).
			SetWriteDeadline(time.Now().Add(time.Duration(timeout+45) * time.Second))
	})
	if result != nil {
		c.Header("X-Sandbox-Operation-ID", result.Operation.ID)
	}
	if err != nil {
		respondErr(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

func (h *storeController) browser(c *core.Context) {
	if !h.store.browserEnabled {
		respondErr(c, ErrForbidden)
		return
	}
	respondErr(c, ErrNotReady)
}

func (s *Service) browserAction(
	ctx context.Context,
	req BrowserActionRequest,
	setDeadline func(int),
) (*BrowserActionResponse, error) {
	if !s.store.browserEnabled {
		return nil, ErrForbidden
	}
	if req.RequestKey == "" || !browserpolicy.ValidAction(req.Action) {
		return nil, ErrInvalidInput
	}
	params := map[string]any{}
	if len(req.Params) != 0 {
		decoder := json.NewDecoder(bytes.NewReader(req.Params))
		decoder.UseNumber()
		if err := decoder.Decode(&params); err != nil || params == nil {
			return nil, ErrInvalidInput
		}
	}
	req.Params, _ = json.Marshal(params)
	sb, err := s.store.GetSandbox(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	if !sb.BrowserEnabled {
		return nil, ErrForbidden
	}
	if req.LeaseID == "" || req.Generation <= 0 || req.LeaseID != sb.LeaseID || req.Generation != sb.Generation {
		return nil, ErrConflict
	}
	if sb.Status != SandboxStatusActive {
		return nil, ErrNotReady
	}
	lease, err := s.store.GetLease(ctx, req.LeaseID)
	if err != nil {
		return nil, err
	}
	auth, err := s.store.AuthorizeRun(ctx, sb.OwnerID, lease.HolderRunID, lease.WorkerID, lease.HolderRunEpoch)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(auth.Toolsets, agent.ToolsetBrowser) || auth.Filesystem == nil ||
		auth.Filesystem.Provider != "Sandbox" || !browserpolicy.ValidWorkspace(auth.Filesystem.Workspace) {
		return nil, ErrForbidden
	}
	var policy agent.BrowserPolicy
	if auth.Browser != nil {
		policy = *auth.Browser
	}
	if browserpolicy.ValidatePolicy(policy) != nil {
		return nil, ErrForbidden
	}
	policy = policy.Normalized()
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = policy.MaxTimeoutSec
	}
	req.TimeoutSeconds = min(max(req.TimeoutSeconds, 1), policy.MaxTimeoutSec)
	setDeadline(req.TimeoutSeconds)
	dispatch := browserpolicy.GuardRequest{
		ActionRequest: req.ActionRequest,
		Policy:        policy,
		Workspace:     auth.Filesystem.Workspace,
	}
	canonical, err := json.Marshal(dispatch)
	if err != nil || len(canonical)+64 > browserpolicy.MaxRequestBytes {
		return nil, ErrInvalidInput
	}
	fingerprint, err := json.Marshal(struct {
		Action    string
		Params    json.RawMessage
		Policy    agent.BrowserPolicy
		Workspace string
	}{Action: req.Action, Params: req.Params, Policy: policy, Workspace: auth.Filesystem.Workspace})
	if err != nil {
		return nil, ErrInvalidInput
	}
	op, err := s.store.BeginOperation(
		ctx,
		req.LeaseID,
		req.RequestKey,
		"browser:"+req.Action,
		payloadHashOf(string(fingerprint)),
	)
	if err != nil {
		return nil, err
	}
	result := &BrowserActionResponse{Operation: op}
	if op.Status == OpStatusSucceeded || op.Status == OpStatusFailed {
		if err := json.Unmarshal([]byte(op.Output), &result.Receipt); err != nil {
			return result, ErrOutcomeUnknown
		}
		return result, nil
	}
	if op.Status != OpStatusPending {
		return result, ErrOutcomeUnknown
	}
	if err := s.store.MarkDispatchStarted(ctx, op.ID, "guard:"+sb.PodUID); err != nil {
		if errors.Is(err, ErrOutcomeUnknown) {
			return result, err
		}
		return nil, err
	}
	dispatch.OperationID = op.ID
	out, _, dispatchErr := s.provider.guardCallWithTimeout(
		ctx,
		*sb,
		"/browser",
		dispatch,
		min(req.TimeoutSeconds+35, 160),
	)
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if dispatchErr != nil || len(out) > browserpolicy.MaxResponseBytes ||
		json.Unmarshal(out, &result.Receipt) != nil ||
		result.BrowserSessionID == "" {
		_ = s.store.MarkOperationUnknown(persist, op.ID, "browser dispatch outcome unknown")
		return result, ErrOutcomeUnknown
	}
	compact, _ := json.Marshal(result.Receipt)
	if err := s.store.CompleteOperation(persist, op.ID, nil, string(compact), result.Error); err != nil {
		_ = s.store.MarkOperationUnknown(persist, op.ID, "browser receipt was not stored")
		return result, ErrOutcomeUnknown
	}
	if fresh, err := s.store.GetOperation(persist, op.ID); err == nil {
		result.Operation = fresh
	} else {
		return result, ErrOutcomeUnknown
	}
	return result, nil
}
