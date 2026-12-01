package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
)

const browserTestOrigin = `
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import socket
import time

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.headers.get('Authorization'):
            Path('/tmp/credential-leak').touch()
        if self.headers.get('Proxy-Authorization') != 'Basic dGVzdC1wcm94eTp0ZXN0LXBhc3M=':
            self.send_response(407)
            self.send_header('Proxy-Authenticate', 'Basic realm="fixture"')
            self.end_headers()
            return
        path = self.path.split('example.test', 1)[-1]
        if path == '/auth':
            self.send_response(401)
            self.send_header('WWW-Authenticate', 'Basic realm="origin"')
            self.end_headers()
            return
        if path.startswith('/slow'):
            Path('/tmp' + path).touch()
            time.sleep(32 if path == '/slow-renew' else 20)
        if path == '/disconnect':
            self.connection.shutdown(socket.SHUT_RDWR)
            self.close_connection = True
            return
        if path == '/redirect':
            self.send_response(302)
            self.send_header('Location', 'http://example.test/forbidden?token=test')
            self.end_headers()
            return
        if path == '/trusted-proxy-error':
            self.send_response(403)
            self.send_header('X-Agentic-Browser-Proxy-Error', 'policy')
            self.end_headers()
            return
        if path.startswith('/forbidden'):
            Path('/tmp/forbidden-request').touch()
        if path.startswith('/popup-race-'):
            with open('/tmp/popup-race-requests', 'a') as requests:
                requests.write(path + '\n')
            time.sleep(0.8)
        self.send_response(200)
        self.send_header('Content-Type', 'text/html; charset=UTF-8')
        self.end_headers()
        if path == '/popup':
            with open('/tmp/popup-requests', 'a') as requests:
                requests.write('popup\n')
            self.wfile.write(b'<p>Popup origin content</p>')
        elif path == '/large':
            self.wfile.write(('<p>' + '大' * 30000 + '</p>').encode() + b'<button>Browse</button>' * 300)
        elif path == '/empty-prefix':
            self.wfile.write(b'<div></div>' * 15000 + b'<button>Tail button</button><p>Tail text</p>')
        elif path == '/sparse':
            self.wfile.write(b'<button>First</button><button>Second</button>'
                             b'''<script>
const matches = Element.prototype.matches;
let visited = 0;
Element.prototype.matches = function(selector) {
    if (selector.startsWith("a[href]") && ++visited > 4000) throw Error("element visit limit");
    return matches.call(this, selector);
};
Object.defineProperty(document.body, "innerText", {
    get() { throw Error("snapshot must read text incrementally"); }
});
</script><style>/* SKIP_STYLE */</style>'''
                             b'<noscript>SKIP_NOSCRIPT</noscript><template>SKIP_TEMPLATE</template>'
                             b'<div hidden>SKIP_HIDDEN</div>')
            self.wfile.write(('<p>' + '大' * 30000 + '</p>').encode() + b'<div>Filler</div>' * 10100)
        elif path == '/popup-race':
            self.wfile.write(b'<button onclick="window.open(\'/popup-race-1\'); window.open(\'/popup-race-2\')">Open two</button>')
        elif path == '/wait':
            self.wfile.write(b'<button disabled>Wait here</button>')
        else:
            self.wfile.write(b'<button onclick="window.open(\'/popup\')">Popup</button><input placeholder="Name"><select><option value="a">A</option><option value="b">B</option></select>')

server = ThreadingHTTPServer(('127.0.0.1', 18080), Handler)
Path('/tmp/browser-origin-ready').touch()
server.serve_forever()
`

const browserDriverProxyHeaderTest = `
import asyncio
import sys

sys.path.insert(0, "/opt/browser")
from driver import Browser, InputError

class Response:
    def __init__(self, url):
        self.url = url

    async def header_value(self, name):
        assert name == "x-agentic-browser-proxy-error"
        return "policy"

class Page:
    def __init__(self, final_url):
        self.final_url = final_url

    async def goto(self, *_args, **_kwargs):
        return Response(self.final_url)

async def main():
    # Chromium reports the final URL after redirects.
    await Browser.navigate(None, Page("https://example.test/final"), "http://example.test/start")
    try:
        await Browser.navigate(None, Page("http://example.test/final"), "https://example.test/start")
    except InputError as error:
        assert str(error) == "navigation blocked by proxy policy", error
    else:
        raise AssertionError("plain HTTP proxy error was ignored")

asyncio.run(main())
`

const browserDriverTabReservationTest = `
import asyncio
import sys
from types import SimpleNamespace

sys.path.insert(0, "/opt/browser")
from driver import Browser, InputError

class Page:
    url = "about:blank"

    def __init__(self):
        self.main_frame = SimpleNamespace(url=self.url, page=self)
        self.closed = asyncio.Event()
        self.callbacks = {}

    def on(self, event, callback):
        self.callbacks[event] = callback

    def is_closed(self):
        return self.closed.is_set()

    async def close(self):
        self.closed.set()
        if "close" in self.callbacks:
            self.callbacks["close"]()

class PopupRequest:
    url = "http://example.test/popup"
    resource_type = "document"
    redirected_from = None

    def is_navigation_request(self):
        return True

async def main():
    browser = Browser({
        "policy": {"maxTabs": 2, "allowHTTP": True},
        "proxyServer": "", "proxyUsername": "", "proxyPassword": "", "browserSessionId": "test",
    })
    home, explicit, popup = Page(), Page(), Page()
    browser.add_page(home)
    browser.page = home
    entered = asyncio.Event()
    reply = asyncio.get_running_loop().create_future()

    async def new_page():
        entered.set()
        return await reply

    browser.context = SimpleNamespace(new_page=new_page)
    command = {"command": "new"}
    pending = asyncio.create_task(browser.tabs(command))
    await asyncio.wait_for(entered.wait(), 1)
    assert browser.pending_explicit_tabs == 1

    # A navigation and an unreserved about:blank Page event arrive before
    # Playwright returns the explicit Page, as can happen with window.open().
    request = PopupRequest()
    request.frame = popup.main_frame
    aborted = []

    async def abort(reason):
        aborted.append(reason)

    async def continue_():
        raise AssertionError("popup navigation took the reserved tab")

    await browser.route(SimpleNamespace(request=request, abort=abort, continue_=continue_))
    assert aborted == ["blockedbyclient"] and not browser.pending_popups
    browser.add_page(popup)
    browser.add_page(explicit)
    assert browser.live_pages() == [home] and browser.current_page() is home
    assert [tab["active"] for tab in (await browser.tabs({}))["tabs"]] == [True]
    reply.set_result(explicit)
    result = await asyncio.wait_for(pending, 1)
    await asyncio.wait_for(popup.closed.wait(), 1)
    assert browser.live_pages() == [home, explicit] and browser.current_page() is explicit
    assert [tab["active"] for tab in result["tabs"]] == [False, True], result

    await explicit.close()
    assert browser.current_page() is home
    closed = Page()
    await closed.close()
    for failure in (None, RuntimeError("new_page failed")):
        entered.clear()
        reply = asyncio.get_running_loop().create_future()
        pending = asyncio.create_task(browser.tabs(command))
        await asyncio.wait_for(entered.wait(), 1)
        if failure:
            reply.set_exception(failure)
        else:
            browser.add_page(closed)
            reply.set_result(closed)
        try:
            await asyncio.wait_for(pending, 1)
        except (InputError, RuntimeError) as error:
            if failure:
                assert error is failure, error
            else:
                assert str(error) == "new tab closed before it could be selected", error
        else:
            raise AssertionError("failed creation was accepted")
        assert not browser.tab_limit_reached() and browser.current_page() is home
        assert [tab["active"] for tab in (await browser.tabs({}))["tabs"]] == [True]

asyncio.run(main())
`

func testBrowserCall(ctx context.Context, f fixture, request browserpolicy.GuardRequest) (string, error) {
	data, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", f.name, "/guard", "call", "--timeout", "65", "/browser")
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func TestBrowserGuardIntegration(t *testing.T) {
	image := os.Getenv("GUARD_BROWSER_IMAGE")
	if image == "" {
		t.Skip("requires GUARD_BROWSER_IMAGE and disposable Docker access")
	}
	f := newFixtureRaw(
		t,
		image,
		120,
		"SANDBOX_BROWSER_ENABLED=true",
		"SANDBOX_REUSABLE=true",
		"SANDBOX_POD_UID=pod-1",
		"SANDBOX_BROWSER_EXTERNAL_PROXY=http://127.0.0.1:18080",
		"SANDBOX_BROWSER_EXTERNAL_PROXY_AUTH=test-proxy:test-pass",
	)
	t.Run("uses_proxy_error_header_only_for_final_http_url", func(t *testing.T) {
		mustDocker(t, "exec", f.name, "/opt/browser/venv/bin/python", "-B", "-c", browserDriverProxyHeaderTest)
	})
	t.Run("explicit_tab_reservation_with_concurrent_popup", func(t *testing.T) {
		mustDocker(
			t,
			"exec",
			f.name,
			"/opt/browser/venv/bin/python",
			"-B",
			"-c",
			browserDriverTabReservationTest,
		)
	})
	mustDocker(t, "exec", "-d", f.name, "/opt/browser/venv/bin/python", "-c", browserTestOrigin)
	await(t, "fixture origin", 3*time.Second, func() bool {
		_, err := docker("exec", f.name, "test", "-f", "/tmp/browser-origin-ready")
		return err == nil
	})
	f.admit(t, 1, time.Now().Add(45*time.Second), "init", 200)
	f.call(t, "/command", map[string]any{
		"leaseId":     "lease-1",
		"generation":  1,
		"operationId": "prepare",
		"script":      `test -z "${SANDBOX_BROWSER_EXTERNAL_PROXY_AUTH+x}" && mkdir -p /workspace/sub /workspace/prebuilt/.browser-screenshots && ln -s sub /workspace/linked`,
	}, 200)
	request := browserpolicy.GuardRequest{
		ActionRequest: browserpolicy.ActionRequest{LeaseID: "lease-1", Generation: 1, TimeoutSeconds: 55},
		Policy: browserpolicy.Policy{
			AllowHTTP:        true,
			AllowedDomains:   []string{"example.test"},
			MaxTimeoutSec:    55,
			MaxTabs:          2,
			MaxSnapshotBytes: 4096,
		},
		Workspace: "/workspace/sub",
	}
	call := func(id, action, params string) browserpolicy.GuardRequest {
		req := request
		req.OperationID, req.Action, req.Params = id, action, json.RawMessage(params)
		return req
	}
	execute := func(req browserpolicy.GuardRequest, status string) browserpolicy.Receipt {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		out, err := testBrowserCall(ctx, f, req)
		if !strings.HasPrefix(out, status+" ") || (status == "200") != (err == nil) {
			t.Fatalf("%s: want %s, got %q (%v)", req.OperationID, status, out, err)
		}
		var receipt browserpolicy.Receipt
		if status == "200" {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(out, "200 ")), &receipt); err != nil {
				t.Fatal(err)
			}
		}
		return receipt
	}
	wrong := call("wrong-generation", "tabs", `{}`)
	wrong.Generation++
	execute(wrong, "409")
	for _, path := range []string{"/", "/auth", "/redirect"} {
		receipt := execute(
			call(
				fmt.Sprintf("nav-%d", len(path)),
				"navigate",
				fmt.Sprintf(`{"url":%q}`, "http://example.test"+path),
			),
			"200",
		)
		if path != "/redirect" && receipt.Error != "" {
			t.Fatalf("Chromium could not navigate through authenticated lease proxy: %+v", receipt)
		}
		if path == "/redirect" && receipt.Error == "" {
			t.Fatalf("sensitive redirect accepted: %+v", receipt)
		}
	}
	proxyDenied := execute(
		call("trusted-proxy-error", "navigate", `{"url":"http://example.test/trusted-proxy-error"}`),
		"200",
	)
	if proxyDenied.Error != "navigation blocked by proxy policy" {
		t.Fatalf("Chromium did not report the trusted proxy denial: %+v", proxyDenied)
	}
	for _, action := range []struct{ name, params string }{
		{name: "navigate", params: `{"url":"http://example.test/disconnect"}`},
		{name: "tabs", params: `{"command":"new","url":"http://example.test/disconnect"}`},
	} {
		if r := execute(
			call("proxy-error-"+action.name, action.name, action.params),
			"200",
		); !strings.Contains(
			r.Error,
			"upstream",
		) {
			t.Fatalf("%s did not expose proxy failure: %+v", action.name, r)
		}
	}
	execute(call("close-error-tab", "tabs", `{"command":"close","index":1}`), "200")
	mustDocker(t, "exec", f.name, "sh", "-ec", "test ! -e /tmp/credential-leak; test ! -e /tmp/forbidden-request")
	if r := execute(call("home", "navigate", `{"url":"http://example.test/"}`), "200"); r.Error != "" {
		t.Fatal(r.Error)
	}
	snapshot := execute(call("snapshot", "snapshot", `{}`), "200")
	if snapshot.Error != "" || !bytes.Contains(snapshot.Result, []byte("e1: Popup")) {
		t.Fatalf("snapshot: %+v", snapshot)
	}
	for _, action := range []struct{ name, params string }{
		{name: "type", params: fmt.Sprintf(`{"ref":"e2","browserSessionId":%q,"text":"Alice"}`, snapshot.BrowserSessionID)},
		{name: "press_key", params: `{"key":"Tab"}`},
		{name: "select", params: fmt.Sprintf(`{"ref":"e3","browserSessionId":%q,"value":"b"}`, snapshot.BrowserSessionID)},
		{name: "scroll", params: `{"y":25}`},
		{name: "click", params: fmt.Sprintf(`{"ref":"e1","browserSessionId":%q}`, snapshot.BrowserSessionID)},
	} {
		if r := execute(call(action.name, action.name, action.params), "200"); r.Error != "" {
			t.Fatalf("%s: %+v", action.name, r)
		}
	}
	if r := execute(call("switch-popup", "tabs", `{"command":"switch","index":1}`), "200"); r.Error != "" {
		t.Fatal(r.Error)
	}
	var popup browserpolicy.Receipt
	await(t, "popup content loaded", 4*time.Second, func() bool {
		popup = execute(call(fmt.Sprintf("popup-%d", time.Now().UnixNano()), "snapshot", `{}`), "200")
		return popup.Error == "" && bytes.Contains(popup.Result, []byte("Popup origin content"))
	})
	execute(call("switch-home", "tabs", `{"command":"switch","index":0}`), "200")
	home := execute(call("home-again", "snapshot", `{}`), "200")
	homeRef := snapshotRef(t, home, "Popup")
	execute(
		call(
			"over-limit",
			"click",
			fmt.Sprintf(`{"ref":%q,"browserSessionId":%q}`, homeRef, home.BrowserSessionID),
		),
		"200",
	)
	tabList := execute(call("tab-count", "tabs", `{}`), "200")
	var tabs struct {
		Tabs []json.RawMessage `json:"tabs"`
	}
	if err := json.Unmarshal(tabList.Result, &tabs); err != nil || len(tabs.Tabs) != 2 {
		t.Fatalf("popup limit: %+v, %v", tabList, err)
	}
	execute(call("large-page", "navigate", `{"url":"http://example.test/large"}`), "200")
	large := execute(call("large-snapshot", "snapshot", `{}`), "200")
	var text struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal(large.Result, &text); err != nil || !text.Truncated ||
		len(text.Text) > request.Policy.MaxSnapshotBytes || strings.Count(text.Text, ": Browse\n") != 200 ||
		!strings.Contains(text.Text, "大") {
		t.Fatalf(
			"unbounded or invalid snapshot: bytes=%d refs=%d truncated=%v err=%v",
			len(text.Text),
			strings.Count(text.Text, ": Browse\n"),
			text.Truncated,
			err,
		)
	}
	largeRef := snapshotRef(t, large, "Browse")
	execute(call("next-snapshot", "snapshot", `{}`), "200")
	evicted := execute(
		call(
			"evicted-ref",
			"click",
			fmt.Sprintf(`{"ref":%q,"browserSessionId":%q}`, largeRef, large.BrowserSessionID),
		),
		"200",
	)
	if !evicted.ConfirmedNoSideEffect() || !strings.Contains(evicted.Error, "expired") {
		t.Fatalf("old snapshot reference remained usable: %+v", evicted)
	}
	if got := mustDocker(t, "exec", f.name, "cat", "/tmp/popup-requests"); got != "popup" {
		t.Fatalf("popup above the tab limit reached the origin: %q", got)
	}
	execute(call("close-popup", "tabs", `{"command":"close","index":1}`), "200")
	execute(call("race-page", "navigate", `{"url":"http://example.test/popup-race"}`), "200")
	race := execute(call("race-snapshot", "snapshot", `{}`), "200")
	raceRef := snapshotRef(t, race, "Open two")
	if r := execute(call(
		"race-click",
		"click",
		fmt.Sprintf(
			`{"ref":%q,"browserSessionId":%q}`,
			raceRef,
			race.BrowserSessionID,
		),
	), "200"); r.Error != "" {
		t.Fatal(r.Error)
	}
	await(t, "one of the two popup navigations registered", 4*time.Second, func() bool {
		tabs.Tabs = nil
		current := execute(call(fmt.Sprintf("race-tabs-%d", time.Now().UnixNano()), "tabs", `{}`), "200")
		if err := json.Unmarshal(current.Result, &tabs); err != nil || len(tabs.Tabs) > request.Policy.MaxTabs {
			t.Fatalf("popup race exceeded the tab limit: %+v (%v)", current, err)
		}
		return bytes.Contains(current.Result, []byte("/popup-race-"))
	})
	popupRequests := mustDocker(t, "exec", f.name, "cat", "/tmp/popup-race-requests")
	if popupRequests != "/popup-race-1" && popupRequests != "/popup-race-2" {
		t.Fatalf("expected exactly one popup navigation at the origin, got %q", popupRequests)
	}
	t.Logf("one of two simultaneous popup navigations reached the origin (%s)", popupRequests)

	if r := execute(
		call("empty-prefix-page", "navigate", `{"url":"http://example.test/empty-prefix"}`),
		"200",
	); r.Error != "" {
		t.Fatal(r.Error)
	}
	snapshotStart := time.Now()
	emptyPrefix := execute(call("empty-prefix-snapshot", "snapshot", `{}`), "200")
	elapsed := time.Since(snapshotStart)
	if err := json.Unmarshal(emptyPrefix.Result, &text); err != nil || emptyPrefix.Error != "" ||
		elapsed >= 2*time.Second || !text.Truncated || text.Text != "" {
		t.Fatalf(
			"snapshot continued past the empty-node budget: elapsed=%s receipt=%+v decode=%v",
			elapsed,
			emptyPrefix,
			err,
		)
	}
	t.Logf("snapshot stopped before the tail of 15,000 empty elements in %s", elapsed)

	if r := execute(call("sparse-page", "navigate", `{"url":"http://example.test/sparse"}`), "200"); r.Error != "" {
		t.Fatal(r.Error)
	}
	snapshotStart = time.Now()
	sparse := execute(call("sparse-snapshot", "snapshot", `{}`), "200")
	elapsed = time.Since(snapshotStart)
	if err := json.Unmarshal(sparse.Result, &text); err != nil || elapsed >= 3*time.Second || !text.Truncated ||
		len(text.Text) > request.Policy.MaxSnapshotBytes || !strings.Contains(text.Text, "大") ||
		strings.Contains(text.Text, "SKIP_") {
		t.Fatalf("sparse snapshot: elapsed=%s bytes=%d truncated=%v receipt=%+v decode=%v",
			elapsed, len(text.Text), text.Truncated, sparse, err)
	}
	snapshotRef(t, sparse, "First")
	snapshotRef(t, sparse, "Second")
	t.Logf("snapshot of 10,100 filler elements completed in %s (%d bytes, truncated)", elapsed, len(text.Text))

	shot := execute(call("screenshot", "screenshot", `{}`), "200")
	if shot.Artifact == nil ||
		shot.Artifact.Path != "/workspace/.browser-screenshots/screenshot-screenshot.png" ||
		shot.Artifact.RelativePath != ".browser-screenshots/screenshot-screenshot.png" ||
		shot.Artifact.DisplayPath != "/workspace/sub/.browser-screenshots/screenshot-screenshot.png" ||
		shot.Artifact.SizeBytes == 0 {
		t.Fatalf("invalid screenshot receipt: %+v", shot)
	}
	checkHash := func(path, sha256 string) {
		t.Helper()
		got := mustDocker(t, "exec", "--user", "65534:65534", f.name, "sha256sum", path)
		if got != sha256+"  "+path {
			t.Fatalf("screenshot hash mismatch: %s, expected %s", got, sha256)
		}
	}
	checkHash(shot.Artifact.Path, shot.Artifact.SHA256)
	checkHash(shot.Artifact.DisplayPath, shot.Artifact.SHA256)
	if got := mustDocker(
		t,
		"exec",
		f.name,
		"stat",
		"-c",
		"%u:%g %a",
		browserpolicy.ScreenshotDir,
		shot.Artifact.Path,
	); got != "0:65534 750\n0:65534 640" {
		t.Fatalf("screenshot ownership: %s", got)
	}
	mustDocker(t, "exec", "--user", "65534:65534", f.name, "python3", "-c", `
import errno
import os

for source, target, expected in (
    ("/workspace/.browser-screenshots", "/workspace/moved", {errno.EBUSY}),
    ("/workspace", "/moved-workspace", {errno.EBUSY, errno.EROFS, errno.EACCES}),
):
    try:
        os.rename(source, target)
    except OSError as error:
        assert error.errno in expected, (source, error)
    else:
        raise AssertionError(source + " could be renamed")

os.rename("/workspace/sub", "/workspace/moved-sub")
`)
	for _, script := range []string{`touch "$1/extra"`, `echo changed > "$1/$2"`, `rm "$1/$2"`, `mv "$1/$2" "$1/other.png"`} {
		out, err := docker(
			"exec",
			"--user",
			"65534:65534",
			f.name,
			"sh",
			"-ec",
			script,
			"sh",
			browserpolicy.ScreenshotDir,
			"screenshot-screenshot.png",
		)
		if err == nil || !strings.Contains(out, "Permission denied") {
			t.Fatalf("screenshot mutation %q: %q (%v)", script, out, err)
		}
	}
	checkHash(shot.Artifact.Path, shot.Artifact.SHA256)
	t.Log(
		"UID 65534 could read the authoritative screenshot, both mount points rejected rename, and the SHA256 survived the workspace subdirectory rename",
	)
	stale := execute(call("stale", "click", `{"ref":"e1","browserSessionId":"old"}`), "200")
	if !stale.Correctable || !stale.ConfirmedNoSideEffect() {
		t.Fatalf("stale reference: %+v", stale)
	}
	linked := call("linked", "screenshot", `{}`)
	linked.Workspace = "/workspace/linked"
	mustDocker(t, "exec", "--user", "65534:65534", f.name, "ln", "-snf", "/tmp", "/workspace/linked")
	prebuilt := call("prebuilt", "screenshot", `{}`)
	prebuilt.Workspace = "/workspace/prebuilt"
	for _, request := range []browserpolicy.GuardRequest{linked, prebuilt} {
		receipt := execute(request, "200")
		if receipt.Artifact == nil || receipt.Artifact.DisplayPath != "" {
			t.Fatalf("unsafe display path was accepted: %+v", receipt)
		}
		checkHash(receipt.Artifact.Path, receipt.Artifact.SHA256)
	}
	mustDocker(t, "exec", f.name, "test", "!", "-e", "/tmp/.browser-screenshots")
	f.call(t, "/idle", map[string]any{"leaseId": "lease-1", "generation": 1, "podUid": "pod-1"}, 200)
	binding := testBinding()
	binding["leaseId"], binding["generation"], binding["revision"] = "lease-2", 2, 1
	binding["requestKey"], binding["deadline"] = "short-lease", time.Now().Add(3*time.Second)
	f.call(t, "/admission", binding, 200)
	request.LeaseID, request.Generation = "lease-2", 2
	asyncCall := func(req browserpolicy.GuardRequest) <-chan string {
		result := make(chan string, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
			defer cancel()
			out, _ := testBrowserCall(ctx, f, req)
			result <- out
		}()
		return result
	}
	awaitRequest := func(path string) {
		t.Helper()
		await(t, path, 3*time.Second, func() bool {
			_, err := docker("exec", f.name, "test", "-f", "/tmp"+path)
			return err == nil
		})
	}
	result := asyncCall(call("slow-renew", "navigate", `{"url":"http://example.test/slow-renew"}`))
	awaitRequest("/slow-renew")
	binding["revision"], binding["requestKey"], binding["deadline"] = 2, "renew-2", time.Now().Add(12*time.Second)
	f.call(t, "/admission", binding, 200)
	select {
	case out := <-result:
		t.Fatalf("navigation completed before delayed response: %s", out)
	case <-time.After(4 * time.Second):
	}
	binding["revision"], binding["requestKey"], binding["deadline"] = 3, "renew-3", time.Now().Add(48*time.Second)
	f.call(t, "/admission", binding, 200)
	if out := <-result; !strings.HasPrefix(out, "200 ") || strings.Contains(out, `"error"`) {
		t.Fatalf("in-flight action did not survive renewal: %s", out)
	}
	t.Log("navigation received delayed response headers after two lease renewals")
	execute(call("wait-page", "navigate", `{"url":"http://example.test/wait"}`), "200")
	wait := execute(call("wait-snapshot", "snapshot", `{}`), "200")
	ref := snapshotRef(t, wait, "Wait here")
	result = asyncCall(
		call(
			"wait-click",
			"click",
			fmt.Sprintf(`{"ref":%q,"browserSessionId":%q}`, ref, wait.BrowserSessionID),
		),
	)
	await(t, "non-network action dispatch", 3*time.Second, func() bool {
		out, err := docker(
			"exec",
			f.name,
			"sh",
			"-ec",
			`grep -El '"operationId":"wait-click".*"state":"DispatchStarted"' /state/operations/*.json`,
		)
		return err == nil && out != ""
	})
	select {
	case out := <-result:
		t.Fatalf("disabled button did not block click: %s", out)
	case <-time.After(300 * time.Millisecond):
	}
	start := time.Now()
	f.call(t, "/idle", map[string]any{"leaseId": "lease-2", "generation": 2, "podUid": "pod-1"}, 200)
	if out := <-result; !strings.HasPrefix(out, "502 ") || time.Since(start) > 4*time.Second {
		t.Fatalf("idle did not promptly interrupt in-flight action: %s", out)
	}
	mustDocker(t, "exec", f.name, "/opt/browser/venv/bin/python", "-c", `
from pathlib import Path
assert not Path('/tmp/browser-gen-2').exists()
for status in Path('/proc').glob('[0-9]*/status'):
    try:
        uid = next(line for line in status.read_text().splitlines() if line.startswith('Uid:'))
    except (FileNotFoundError, ProcessLookupError):
        continue
    assert '65533' not in uid.split()[1:], status
`)
	t.Logf(
		"idle interrupted a disabled-button click and confirmed browser process and directory cleanup in %s",
		time.Since(start),
	)
}

func snapshotRef(t *testing.T, receipt browserpolicy.Receipt, label string) string {
	t.Helper()
	var result struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(receipt.Result, &result); err == nil {
		for _, line := range strings.Split(result.Text, "\n") {
			ref, value, _ := strings.Cut(line, ": ")
			if value == label {
				return ref
			}
		}
	}
	t.Fatalf("snapshot missing %q: %s (%s)", label, receipt.Result, receipt.Error)
	return ""
}
