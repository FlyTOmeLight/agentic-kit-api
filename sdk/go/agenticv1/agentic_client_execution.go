package agenticv1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/FlyTOmeLight/server-go/constants"
	framesdk "github.com/FlyTOmeLight/server-go/sdk"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/mediaurl"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
)

type executionClient struct{ transport *transport }

var _ ExecutionAPI = (*executionClient)(nil)

func (c *executionClient) Submit(ctx context.Context, req *SubmitExecutionRequest) (*SubmitExecutionResponse, error) {
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return nil, errors.New("idempotency key is required")
	}
	run, status, e := doJSON[Run](
		ctx,
		c.transport,
		http.MethodPost,
		"/internal/v1/executions",
		req,
		http.Header{"Idempotency-Key": {req.IdempotencyKey}},
		http.StatusAccepted,
		http.StatusOK,
	)
	if e != nil {
		return nil, e
	}
	return &SubmitExecutionResponse{Run: *run, Created: status == http.StatusAccepted}, nil
}

func (c *executionClient) CheckLease(ctx context.Context, req *CheckExecutionLeaseRequest) (*LeaseCheck, error) {
	q := url.Values{}
	q.Set("epoch", strconv.FormatInt(req.Epoch, 10))
	if req.WorkerID != "" {
		q.Set("workerId", req.WorkerID)
	}
	return jsonResult[LeaseCheck](
		ctx,
		c.transport,
		http.MethodGet,
		"/internal/v1/executions/"+url.PathEscape(req.ID)+"/lease?"+q.Encode(),
		nil,
		nil,
		http.StatusOK,
	)
}

func (c *executionClient) ReadSkillFile(ctx context.Context, req *ReadSkillFileRequest) (*SkillFileContent, error) {
	if req == nil || strings.TrimSpace(req.ID) == "" {
		return nil, errors.New("run id is required")
	}
	return jsonResult[SkillFileContent](
		ctx,
		c.transport,
		http.MethodPost,
		"/internal/v1/worker/runs/"+url.PathEscape(req.ID)+"/skills/read",
		req,
		nil,
		http.StatusOK,
	)
}

func (c *executionClient) AccessAttachment(
	ctx context.Context,
	req *AccessRunAttachmentRequest,
) (*RunAttachmentAccess, error) {
	if req == nil || strings.TrimSpace(req.ID) == "" {
		return nil, errors.New("run id is required")
	}
	ctx, cancel := context.WithTimeout(ctx, c.transport.timeout)
	defer cancel()
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	cfg := c.transport.client.Config
	target := cfg.Endpoint + "/internal/v1/worker/runs/" + url.PathEscape(req.ID) + "/attachments/access"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("invalid attachment access request")
	}
	request.Header.Set("Authorization", "Bearer "+cfg.Credentials.APIKey)
	request.Header.Set("Accept", "application/json, application/octet-stream")
	request.Header.Set("Content-Type", "application/json")
	sentReqID := ""
	if id, ok := ctx.Value(constants.KeyRequestID).(string); ok && id != "" {
		sentReqID = id
		request.Header.Set(constants.HeaderRequestID, id)
	}
	resp, err := c.transport.client.Client.Client().Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("attachment access request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, sanitizeAttachmentAccessError(resp, sentReqID, cfg.Credentials.APIKey)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, errors.New("invalid attachment access content type")
	}
	switch mediaType {
	case "application/octet-stream":
		return readInlineAttachment(resp)
	case "application/json":
		return readAttachmentURL(resp, req.Mode)
	default:
		return nil, errors.New("unexpected attachment access content type")
	}
}

func readInlineAttachment(resp *http.Response) (*RunAttachmentAccess, error) {
	size, err := strconv.ParseInt(resp.Header.Get("X-Attachment-Size-Bytes"), 10, 64)
	if err != nil || size <= 0 || size > contextbuilder.MaxDirectArtifactBytes || size != resp.ContentLength ||
		resp.Header.Get("X-Attachment-Delivery") != "inline" {
		return nil, errors.New("invalid inline attachment headers")
	}
	name, err := url.PathUnescape(resp.Header.Get("X-Attachment-Name"))
	mediaType := resp.Header.Get("X-Attachment-Media-Type")
	if err != nil || name == "" || mediaType == "" {
		return nil, errors.New("invalid inline attachment metadata")
	}
	data := make([]byte, size)
	body := io.LimitReader(resp.Body, contextbuilder.MaxDirectArtifactBytes+1)
	if _, err := io.ReadFull(body, data); err != nil {
		return nil, errors.New("inline attachment length mismatch")
	}
	var extra [1]byte
	if _, err := io.ReadFull(body, extra[:]); !errors.Is(err, io.EOF) {
		return nil, errors.New("inline attachment length mismatch")
	}
	return &RunAttachmentAccess{
		Delivery:  "inline",
		MediaType: mediaType,
		Name:      name,
		SizeBytes: size,
		Data:      data,
	}, nil
}

func readAttachmentURL(resp *http.Response, mode string) (*RunAttachmentAccess, error) {
	const maxURLResponseBytes = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxURLResponseBytes+1))
	if err != nil || len(data) > maxURLResponseBytes {
		return nil, errors.New("invalid attachment URL response size")
	}
	var result RunAttachmentAccess
	if err = json.Unmarshal(data, &result); err != nil || mode == "inline" || result.Delivery != "url" ||
		result.SizeBytes <= 0 || result.SizeBytes > contextbuilder.MaxDirectArtifactBytes ||
		result.ExpiresAt.IsZero() || !result.ExpiresAt.After(time.Now()) ||
		result.Name == "" || result.MediaType == "" {
		return nil, errors.New("invalid attachment URL response")
	}
	u, err := url.Parse(result.URL)
	if err != nil || u.User != nil || strings.Contains(result.URL, "#") || !mediaurl.IsPublicHTTPS(u) {
		return nil, errors.New("invalid attachment download URL")
	}
	return &result, nil
}

func sanitizeAttachmentAccessError(resp *http.Response, sentReqID, apiKey string) error {
	detail := framesdk.DecodeError(resp.StatusCode, resp.Body)
	code, message := safeAttachmentErrorCodeAndMessage(resp.StatusCode, detail.Code)
	hdrID := strings.TrimSpace(resp.Header.Get(constants.HeaderRequestID))
	reqID := ""
	if hdrID != "" && (apiKey == "" || (!strings.EqualFold(hdrID, apiKey) && !strings.Contains(hdrID, apiKey))) {
		if sentReqID != "" && hdrID == sentReqID {
			reqID = sentReqID
		} else if isCanonicalUUID(hdrID) {
			reqID = hdrID
		}
	}
	detail.Status = resp.StatusCode
	detail.StatusCode = resp.StatusCode
	detail.Code = code
	detail.Message = message
	detail.RequestID = reqID
	return detail
}

func safeAttachmentErrorCodeAndMessage(status int, rawCode string) (string, string) {
	switch rawCode {
	case "LeaseLost":
		if status == http.StatusConflict {
			return "LeaseLost", "execution lease lost"
		}
	case "Conflict":
		if status == http.StatusConflict {
			return "Conflict", "state or idempotency conflict"
		}
	case "NotFound", "ResourceNotFound", "APINotFound":
		if status == http.StatusNotFound {
			return "NotFound", "resource not found"
		}
	case "Forbidden", "AccessDenied":
		if status == http.StatusForbidden {
			return "Forbidden", "access denied"
		}
	case "Unauthorized", "AuthenticationFailed", "InvalidToken":
		if status == http.StatusUnauthorized {
			return "Unauthorized", "unauthorized"
		}
	case "InvalidParameter", "InvalidInput", "MalformedJSON", "InappropriateJSON", "InvalidHTTPRequest":
		if status == http.StatusBadRequest {
			return "InvalidParameter", "invalid input"
		}
	case "DependencyUnavailable":
		if status == http.StatusServiceUnavailable {
			return "DependencyUnavailable", "dependency unavailable"
		}
	case "ServiceUnavailable":
		if status == http.StatusServiceUnavailable {
			return "ServiceUnavailable", "service unavailable"
		}
	case "BadGateway":
		if status == http.StatusBadGateway {
			return "BadGateway", "bad gateway"
		}
	case "GatewayTimeout":
		if status == http.StatusGatewayTimeout {
			return "GatewayTimeout", "gateway timeout"
		}
	case "TooManyRequests":
		if status == http.StatusTooManyRequests {
			return "TooManyRequests", "too many requests"
		}
	case "InternalError":
		if status == http.StatusInternalServerError {
			return "InternalError", "internal error"
		}
	}
	switch status {
	case http.StatusBadRequest:
		return "InvalidParameter", "invalid input"
	case http.StatusUnauthorized:
		return "Unauthorized", "unauthorized"
	case http.StatusForbidden:
		return "Forbidden", "access denied"
	case http.StatusNotFound:
		return "NotFound", "resource not found"
	case http.StatusConflict:
		return "Conflict", "state or idempotency conflict"
	case http.StatusTooManyRequests:
		return "TooManyRequests", "too many requests"
	case http.StatusInternalServerError:
		return "InternalError", "internal error"
	case http.StatusBadGateway:
		return "BadGateway", "bad gateway"
	case http.StatusServiceUnavailable:
		return "ServiceUnavailable", "service unavailable"
	case http.StatusGatewayTimeout:
		return "GatewayTimeout", "gateway timeout"
	default:
		msg := http.StatusText(status)
		if msg == "" {
			msg = "http error"
		}
		return "HTTPError", msg
	}
}

func isCanonicalUUID(raw string) bool {
	if len(raw) != 36 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

func (c *executionClient) GetPromptMetrics(
	ctx context.Context,
	req *GetPromptMetricsRequest,
) (*PromptMetricsResponse, error) {
	q := url.Values{}
	for k, v := range map[string]string{"artifactID": req.ArtifactID, "agentID": req.AgentID, "projectID": req.ProjectID, "since": req.Since, "until": req.Until} {
		if v != "" {
			q.Set(k, v)
		}
	}
	return jsonResult[PromptMetricsResponse](
		ctx,
		c.transport,
		http.MethodGet,
		withQuery("/internal/v1/metrics/prompts", q),
		nil,
		nil,
		http.StatusOK,
	)
}
