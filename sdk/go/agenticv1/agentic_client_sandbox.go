package agenticv1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/FlyTOmeLight/server-go/constants"
	framesdk "github.com/FlyTOmeLight/server-go/sdk"
)

type sandboxClient struct{ transport *transport }

var _ SandboxAPI = (*sandboxClient)(nil)

func (c *sandboxClient) Acquire(ctx context.Context, req *AcquireSandboxRequest) (*SandboxView, error) {
	return jsonResult[SandboxView](ctx, c.transport, http.MethodPost, "/v1/sandboxes", req, nil, http.StatusOK)
}

func (c *sandboxClient) Get(ctx context.Context, id string) (*SandboxView, error) {
	return jsonResult[SandboxView](
		ctx,
		c.transport,
		http.MethodGet,
		"/v1/sandboxes/"+url.PathEscape(id),
		nil,
		nil,
		http.StatusOK,
	)
}

func (c *sandboxClient) Renew(ctx context.Context, req *RenewSandboxRequest) (*SandboxLease, error) {
	return jsonResult[SandboxLease](
		ctx,
		c.transport,
		http.MethodPost,
		"/v1/sandboxes/"+url.PathEscape(req.ID)+"/renew",
		req,
		nil,
		http.StatusOK,
	)
}

func (c *sandboxClient) Exec(ctx context.Context, req *ExecSandboxRequest) (*SandboxOperation, error) {
	ctx, cancel := context.WithTimeout(ctx, c.transport.timeout)
	defer cancel()
	var operation SandboxOperation
	id, err := c.postOperation(ctx, req.ID, "/operations", req, &operation)
	if err == nil {
		err = validateSandboxOperation(&operation, id)
	}
	if err != nil {
		return unknownSandboxOperation(id, req.ID, req.LeaseID, req.RequestKey), err
	}
	return &operation, nil
}

func (c *sandboxClient) GetOperation(ctx context.Context, req *GetSandboxOperationRequest) (*SandboxOperation, error) {
	return jsonResult[SandboxOperation](
		ctx,
		c.transport,
		http.MethodGet,
		"/v1/sandboxes/"+url.PathEscape(req.ID)+"/operations/"+url.PathEscape(req.OperationID),
		nil,
		nil,
		http.StatusOK,
	)
}

func (c *sandboxClient) Release(ctx context.Context, id string) (*Sandbox, error) {
	return jsonResult[Sandbox](
		ctx,
		c.transport,
		http.MethodDelete,
		"/v1/sandboxes/"+url.PathEscape(id),
		nil,
		nil,
		http.StatusOK,
	)
}

func (c *sandboxClient) ReleaseWithOptions(ctx context.Context, req *ReleaseSandboxRequest) (*Sandbox, error) {
	return jsonResult[Sandbox](
		ctx,
		c.transport,
		http.MethodPost,
		"/v1/sandboxes/"+url.PathEscape(req.ID)+"/release",
		req,
		nil,
		http.StatusOK,
	)
}

func (c *sandboxClient) BrowserAction(ctx context.Context, req *BrowserActionRequest) (*SandboxBrowserResult, error) {
	seconds := req.TimeoutSeconds
	if seconds == 0 {
		seconds = 120 // The frozen policy determines the server default.
	}
	budget := time.Duration(max(60, min(seconds, 130)+50)) * time.Second
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var result SandboxBrowserResult
	id, err := c.postOperation(ctx, req.ID, "/browser", req, &result)
	if err == nil {
		err = validateSandboxOperation(result.Operation, id)
	}
	if err != nil {
		unknown := unknownSandboxOperation(id, req.ID, req.LeaseID, req.RequestKey)
		if unknown == nil {
			return nil, err
		}
		return &SandboxBrowserResult{Operation: unknown, OperationID: id, Status: unknown.Status}, err
	}
	result.OperationID, result.Status = result.Operation.ID, result.Operation.Status
	return &result, nil
}

func (c *sandboxClient) postOperation(ctx context.Context, sandboxID, suffix string, req, result any) (string, error) {
	// Capture the operation header before reading or decoding any of the body.
	response, requestErr := c.transport.request(ctx).
		SetHeader("Content-Type", "application/json").
		SetBody(req).
		SetResponseDoNotParse(true).
		Post("/v1/sandboxes/" + url.PathEscape(sandboxID) + suffix)
	if response == nil {
		return "", framesdk.Complete(nil, requestErr)
	}
	id := response.Header().Get("X-Sandbox-Operation-ID")
	if response.Body != nil {
		defer response.Body.Close()
	}
	if requestErr != nil {
		return id, requestErr
	}
	if response.Body == nil {
		return id, errors.New("empty sandbox operation response body")
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return id, err
	}
	status := response.StatusCode()
	if status >= http.StatusBadRequest {
		detail := framesdk.DecodeError(status, bytes.NewReader(body))
		if detail.RequestID == "" {
			detail.RequestID = response.Header().Get(constants.HeaderRequestID)
		}
		return id, detail
	}
	if status != http.StatusOK {
		return id, fmt.Errorf("unexpected HTTP status %d", status)
	}
	return id, json.Unmarshal(body, result)
}

func validateSandboxOperation(operation *SandboxOperation, headerID string) error {
	if operation == nil || operation.ID == "" || (headerID != "" && operation.ID != headerID) {
		return errors.New("invalid sandbox operation ID")
	}
	switch operation.Status {
	case SandboxOpPending, SandboxOpSucceeded, SandboxOpFailed, SandboxOpUnknown:
		return nil
	default:
		return fmt.Errorf("invalid sandbox operation status %q", operation.Status)
	}
}

func unknownSandboxOperation(id, sandboxID, leaseID, requestKey string) *SandboxOperation {
	if id == "" {
		return nil
	}
	return &SandboxOperation{
		ID: id, SandboxID: sandboxID, LeaseID: leaseID, RequestKey: requestKey, Status: SandboxOpUnknown,
	}
}
