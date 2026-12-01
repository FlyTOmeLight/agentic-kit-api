//go:build linux

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/browserproxy"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
)

const browserUID = 65533

// session is installed under admission.mu, even while its driver starts.
// Renewal updates the admission timer without replacing the session context.
type browserManager struct {
	enabled bool
	actions sync.Mutex
	mu      sync.Mutex
	session *browserSession
}

type browserSession struct {
	lease      leaseGeneration
	policyHash string
	id         string
	dir        string
	ctx        context.Context
	cancel     context.CancelFunc
	proxy      *browserproxy.Server
	input      io.WriteCloser
	output     *bufio.Scanner
	done       chan struct{}
}

func (m *browserManager) CancelActive() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session != nil {
		m.session.cancel()
	}
}

// Close is called after dispatch has stopped or by the current action owner.
func (m *browserManager) Close() error {
	m.mu.Lock()
	s := m.session
	m.session = nil
	m.mu.Unlock()
	if s != nil {
		s.cancel()
		if s.proxy != nil {
			s.proxy.Close()
		}
		if s.input != nil {
			_ = s.input.Close()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := stopUID("stop-browser", browserUID); err != nil {
		return fmt.Errorf("stop browser processes: %w", err)
	}
	if s != nil && s.done != nil {
		select {
		case <-s.done:
		case <-ctx.Done():
			return fmt.Errorf("wait for browser driver: %w", ctx.Err())
		}
	}
	if err := reapBrowserProcesses(ctx); err != nil {
		return fmt.Errorf("confirm browser process cleanup: %w", err)
	}
	if s != nil {
		if err := guardHelper(ctx, browserUID, "browser-remove", s.dir).Run(); err != nil {
			return fmt.Errorf("remove browser directory: %w", err)
		}
	}
	return nil
}

// Guard is PID 1 and adopts orphaned Chromium descendants. Wait only for
// browser UID zombies after the driver's own Cmd.Wait has finished.
func reapBrowserProcesses(ctx context.Context) error {
	for {
		processes, err := uidProcesses(browserUID, true)
		if err != nil || len(processes) == 0 {
			return err
		}
		for _, pid := range processes {
			if _, err := syscall.Wait4(pid, nil, syscall.WNOHANG, nil); err != nil &&
				!errors.Is(err, syscall.ECHILD) && !errors.Is(err, syscall.EINTR) {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func guardHelper(ctx context.Context, uid uint32, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/guard", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid}}
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	return cmd
}

func (s *browserSession) start(ctx context.Context, policy browserpolicy.Policy) error {
	var upstream *url.URL
	if raw := os.Getenv("SANDBOX_BROWSER_EXTERNAL_PROXY"); raw != "" {
		var err error
		upstream, err = browserproxy.ParseUpstreamURL(raw)
		if err != nil {
			return err
		}
	}
	if auth, ok := os.LookupEnv("SANDBOX_BROWSER_EXTERNAL_PROXY_AUTH"); ok {
		user, password, valid := strings.Cut(auth, ":")
		if upstream == nil || !valid || user == "" || password == "" {
			return errors.New("invalid external browser proxy credentials")
		}
		upstream.User = url.UserPassword(user, password)
	}
	proxy, err := browserproxy.Start(browserproxy.Options{Policy: policy, RequireAuth: true, Upstream: upstream})
	if err != nil {
		return err
	}
	s.proxy = proxy
	if err := guardHelper(ctx, browserUID, "browser-mkdir", s.dir).Run(); err != nil {
		return err
	}
	cmd := exec.CommandContext(s.ctx, "/opt/browser/venv/bin/python", "/opt/browser/driver.py")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: browserUID, Gid: browserUID}}
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + s.dir,
		"TMPDIR=" + s.dir,
		"PLAYWRIGHT_BROWSERS_PATH=/opt/browser/chromium",
	}
	cmd.Dir = s.dir
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	s.input = input
	// Retain the read end independently of Wait so a final line cannot be lost.
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout = writer
	if err := cmd.Start(); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return err
	}
	_ = writer.Close()
	s.output = bufio.NewScanner(reader)
	s.output.Buffer(make([]byte, 4096), browserpolicy.MaxResponseBytes)
	s.done = make(chan struct{})
	go func() { _ = cmd.Wait(); close(s.done) }()
	// Descendants might inherit pipes. Closing the read end also unblocks Scan.
	context.AfterFunc(s.ctx, func() { _ = reader.Close(); _ = input.Close(); proxy.Close() })
	user, password := proxy.Credentials()
	var reply struct {
		Ready bool `json:"ready"`
	}
	err = s.exchange(ctx, map[string]any{
		"action": "init", "proxyServer": "http://" + proxy.Addr(), "proxyUsername": user,
		"proxyPassword": password, "browserSessionId": s.id, "policy": policy,
	}, &reply)
	if err != nil || !reply.Ready {
		return errors.New("browser driver initialization failed")
	}
	return nil
}

func (s *browserSession) exchange(ctx context.Context, request any, response any) error {
	abort := context.AfterFunc(ctx, s.cancel)
	defer abort()
	if err := json.NewEncoder(s.input).Encode(request); err != nil {
		return err
	}
	if !s.output.Scan() {
		return errors.New("browser driver closed or exceeded the response budget")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return json.Unmarshal(s.output.Bytes(), response)
}

func (b *boundary) browserSession(
	req browserpolicy.GuardRequest,
	lease leaseGeneration,
	policyHash string,
) (*browserSession, bool, error) {
	b.admission.mu.Lock()
	defer b.admission.mu.Unlock()
	a := b.admission
	if !a.bound || a.closed || !time.Now().Before(a.deadline) || a.binding.LeaseID != lease.LeaseID ||
		a.binding.Generation != lease.Generation {
		return nil, false, errors.New("browser admission is no longer active")
	}
	m := &b.browserMgr
	m.mu.Lock()
	defer m.mu.Unlock()
	if current := m.session; current != nil {
		if current.lease != lease || current.policyHash != policyHash || current.ctx.Err() != nil {
			return nil, false, errors.New("browser session does not match active admission")
		}
		return current, false, nil
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, false, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &browserSession{
		lease:      lease,
		policyHash: policyHash,
		id:         hex.EncodeToString(id[:]),
		dir:        fmt.Sprintf("/tmp/browser-gen-%d", req.Generation),
		ctx:        ctx,
		cancel:     cancel,
	}
	m.session = s
	return s, true, nil
}

func (b *boundary) handleBrowser(w http.ResponseWriter, r *http.Request) {
	if !b.browserMgr.enabled {
		http.Error(w, "browser disabled", http.StatusForbidden)
		return
	}
	var req browserpolicy.GuardRequest
	if err := decodeLimit(w, r, &req, browserpolicy.MaxRequestBytes); err != nil ||
		!operationIDPattern.MatchString(req.OperationID) || !browserpolicy.ValidAction(req.Action) ||
		!browserpolicy.ValidWorkspace(req.Workspace) || req.LeaseID == "" || req.Generation <= 0 ||
		browserpolicy.ValidatePolicy(req.Policy) != nil {
		http.Error(w, "invalid browser request", http.StatusBadRequest)
		return
	}
	req.Policy = req.Policy.Normalized()
	if req.TimeoutSeconds < 1 || req.TimeoutSeconds > req.Policy.MaxTimeoutSec {
		http.Error(w, "invalid browser timeout", http.StatusBadRequest)
		return
	}
	_ = http.NewResponseController(w).
		SetWriteDeadline(time.Now().Add(time.Duration(req.TimeoutSeconds+25) * time.Second))
	lease := leaseGeneration{LeaseID: req.LeaseID, Generation: req.Generation}
	if _, ok := b.admission.activeDeadline(lease); !ok {
		http.Error(w, "browser admission mismatch", http.StatusConflict)
		return
	}
	// Queue outside dispatchMutex so idle only waits for the current action.
	b.browserMgr.actions.Lock()
	defer b.browserMgr.actions.Unlock()
	b.dispatchMutex.RLock()
	defer b.dispatchMutex.RUnlock()
	if _, ok := b.admission.activeDeadline(lease); !ok {
		http.Error(w, "browser admission changed", http.StatusConflict)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	lock := b.ledger.lockFor(req.OperationID)
	lock.Lock()
	defer lock.Unlock()
	canonical, _ := json.Marshal(req)
	policy, _ := json.Marshal(req.Policy)
	kind := "browser:" + req.Action
	hash := payloadHash(kind, string(canonical))
	if rec, found := b.ledger.get(req.OperationID); found {
		if rec.Lease != lease || rec.Kind != kind || rec.PayloadHash != hash {
			http.Error(w, "operationId reused with different parameters", http.StatusConflict)
			return
		}
		if rec.State == stateSucceeded || rec.State == stateFailed {
			b.replay(w, rec)
			return
		}
		http.Error(w, "browser outcome unknown", http.StatusBadGateway)
		return
	}
	if b.uncertainDispatch.Load() {
		http.Error(w, "cannot confirm dispatch completion", http.StatusConflict)
		return
	}
	s, fresh, err := b.browserSession(req, lease, payloadHash("policy", string(policy)))
	if err != nil {
		http.Error(w, "browser session unavailable", http.StatusConflict)
		return
	}
	started := time.Now()
	rec := operationRecord{
		Lease: lease, OperationID: req.OperationID, Kind: kind, PayloadHash: hash,
		State: stateDispatchStarted, AcceptedAt: started, DispatchStartedAt: &started,
	}
	if err := b.ledger.persist(&rec); err != nil {
		if fresh {
			_ = b.closeBrowser()
		}
		http.Error(w, "browser dispatch receipt is not durable", http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, time.Duration(req.TimeoutSeconds)*time.Second)
	defer cancel()
	if fresh {
		err = s.start(ctx, req.Policy)
	}
	var receipt browserpolicy.Receipt
	if err == nil {
		err = s.exchange(ctx, map[string]any{
			"action": req.Action, "params": req.Params,
			"operationId": req.OperationID, "timeoutSeconds": req.TimeoutSeconds,
		}, &receipt)
	}
	if err == nil && (receipt.BrowserSessionID != s.id || receipt.Artifact != nil) {
		err = errors.New("invalid browser driver receipt")
	}
	if err == nil && req.Action == "screenshot" && receipt.Error == "" {
		receipt.Artifact, err = storeScreenshot(ctx, s.dir, req.Workspace, req.OperationID)
	}
	if err != nil || ctx.Err() != nil {
		_ = b.closeBrowser()
		b.finishUnknown(&rec, "browser operation interrupted or receipt invalid")
		http.Error(w, "browser outcome unknown", http.StatusBadGateway)
		return
	}
	data, err := json.Marshal(receipt)
	if err != nil || len(data) > browserpolicy.MaxResponseBytes {
		b.finishUnknown(&rec, "invalid browser receipt")
		http.Error(w, "browser outcome unknown", http.StatusBadGateway)
		return
	}
	finished := time.Now()
	rec.State, rec.FinishedAt, rec.HTTPStatus = stateSucceeded, &finished, http.StatusOK
	if receipt.Error != "" {
		rec.State, rec.Error = stateFailed, receipt.Error
	}
	rec.ContentType, rec.Output = "application/json", string(data)
	if err := b.ledger.persist(&rec); err != nil {
		b.finishUnknown(&rec, "browser receipt was not stored")
		http.Error(w, "browser outcome unknown", http.StatusBadGateway)
		return
	}
	b.replay(w, rec)
}
