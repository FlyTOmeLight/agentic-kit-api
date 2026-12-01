package agenticv1

import "context"

// SandboxAPI is the sandbox-center control surface used by workers.
type SandboxAPI interface {
	BrowserAction(ctx context.Context, req *BrowserActionRequest) (*SandboxBrowserResult, error)
	Acquire(ctx context.Context, req *AcquireSandboxRequest) (*SandboxView, error)
	Get(ctx context.Context, id string) (*SandboxView, error)
	Renew(ctx context.Context, req *RenewSandboxRequest) (*SandboxLease, error)
	Exec(ctx context.Context, req *ExecSandboxRequest) (*SandboxOperation, error)
	GetOperation(ctx context.Context, req *GetSandboxOperationRequest) (*SandboxOperation, error)
	Release(ctx context.Context, id string) (*Sandbox, error)
	ReleaseWithOptions(ctx context.Context, req *ReleaseSandboxRequest) (*Sandbox, error)
}
