package agenticv1

import "context"

// ExecutionAPI is restricted to trusted application identities, not browser users.
type ExecutionAPI interface {
	GetPromptMetrics(ctx context.Context, req *GetPromptMetricsRequest) (*PromptMetricsResponse, error)
	Submit(ctx context.Context, req *SubmitExecutionRequest) (*SubmitExecutionResponse, error)
	CheckLease(ctx context.Context, req *CheckExecutionLeaseRequest) (*LeaseCheck, error)
	ReadSkillFile(ctx context.Context, req *ReadSkillFileRequest) (*SkillFileContent, error)
	AccessAttachment(ctx context.Context, req *AccessRunAttachmentRequest) (*RunAttachmentAccess, error)
}
