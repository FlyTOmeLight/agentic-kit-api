package run

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"

	serrors "github.com/FlyTOmeLight/server-go/errors"
	core "github.com/FlyTOmeLight/server-go/pkg"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/app/apperror"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

const maxAttachmentAccessRequestBytes = 16 << 10

// accessAttachment 凭活动租约访问 Run 冻结清单中的 Artifact 文件。
// @Summary 访问冻结的 Artifact 附件
// @Description 按 Content-Type 区分两种 200 响应：delivery=url 返回 application/json（agenticv1.RunAttachmentAccess）；delivery=inline 返回 application/octet-stream 原始字节并附带 X-Attachment-* 与 Content-Length 响应头。通用客户端须先检查 Content-Type，不可无条件按 JSON 解码。
// @Tags Run
// @Accept json
// @Produce json,octet-stream
// @Security BearerAuth
// @x-response-content-types {"200":{"application/json":{"delivery":"url","schema":"#/definitions/agenticv1.RunAttachmentAccess"},"application/octet-stream":{"delivery":"inline","schema":{"type":"file"},"headers":["X-Attachment-Delivery","X-Attachment-Media-Type","X-Attachment-Name","X-Attachment-Size-Bytes","Content-Length"]}}}
// @Param id path string true "Run ID"
// @Param request body agenticv1.AccessRunAttachmentRequest true "JSON 请求"
// @Success 200 {object} agenticv1.RunAttachmentAccess "delivery=url 时返回 JSON；delivery=inline 时返回 application/octet-stream 原始字节与 X-Attachment-* 头"
// @Header 200 {string} Cache-Control "no-store"
// @Header 200 {string} X-Attachment-Delivery "inline"
// @Header 200 {string} X-Attachment-Media-Type "原始媒体类型"
// @Header 200 {string} X-Attachment-Name "路径转义后的文件名"
// @Header 200 {integer} X-Attachment-Size-Bytes "文件字节数"
// @Header 200 {integer} Content-Length "内联响应字节数"
// @Failure 400 {object} serrors.Error "参数或附件格式无效"
// @Failure 401 {object} serrors.Error "服务身份校验失败"
// @Failure 403 {object} serrors.Error "服务白名单或 Run 门控未启用"
// @Failure 404 {object} serrors.Error "接口关闭或附件不在冻结清单中"
// @Failure 409 {object} serrors.Error "租约失效"
// @Failure 503 {object} serrors.Error "Artifact 或对象存储暂不可用"
// @Router /internal/v1/worker/runs/{id}/attachments/access [post]
func (h *Controller) accessAttachment(c *core.Context) {
	req, ok := bindAttachmentAccessRequest(c)
	if !ok {
		serrors.Abort(c, http.StatusBadRequest, "InvalidParameter", "invalid input")
		return
	}
	result, attachment, err := h.execution.AccessAttachment(
		c.Request.Context(), req.ID, req.WorkerID, req.Epoch, req.ArtifactURI, req.Mode,
	)
	defer result.Release()
	if errors.Is(err, durable.ErrForbidden) {
		serrors.Abort(c, http.StatusForbidden, "Forbidden", "attachment access is disabled for this run")
		return
	}
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	if result.Delivery == "url" {
		c.JSON(http.StatusOK, sdk.RunAttachmentAccess{
			Delivery: result.Delivery, URL: result.URL, ExpiresAt: result.ExpiresAt,
			MediaType: attachment.MediaType, Name: attachment.Name, SizeBytes: attachment.SizeBytes,
		})
		return
	}
	if result.Delivery != "inline" || int64(len(result.Data)) != attachment.SizeBytes {
		apperror.Respond(c, agent.ErrUnavailable)
		return
	}
	size := strconv.FormatInt(attachment.SizeBytes, 10)
	c.Header("X-Attachment-Delivery", "inline")
	c.Header("X-Attachment-Media-Type", attachment.MediaType)
	c.Header("X-Attachment-Name", url.PathEscape(attachment.Name))
	c.Header("X-Attachment-Size-Bytes", size)
	c.Header("Content-Length", size)
	c.Data(http.StatusOK, "application/octet-stream", result.Data)
}

func bindAttachmentAccessRequest(c *core.Context) (sdk.AccessRunAttachmentRequest, bool) {
	var req sdk.AccessRunAttachmentRequest
	runID := c.Param("id")
	if runID == "" || len(runID) > 128 || c.Request.Body == nil {
		return req, false
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxAttachmentAccessRequestBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > maxAttachmentAccessRequestBytes {
		return req, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return req, false
	}
	req.ID = runID
	if req.WorkerID == "" || len(req.WorkerID) > 128 || req.Epoch < 1 ||
		req.ArtifactURI == "" || len(req.ArtifactURI) > 2048 ||
		(req.Mode != "" && req.Mode != "auto" && req.Mode != "inline") {
		return req, false
	}
	return req, true
}
