#!/usr/bin/env python3
"""Read init and browser actions from stdin and return one NDJSON reply per action."""

import asyncio
import json
import re
import sys
from urllib.parse import parse_qsl, urlsplit

from playwright.async_api import Error


LABEL = re.compile(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\Z")
NUMBER = re.compile(r"(?:[0-9]+|0x[0-9a-f]*)\Z")
SECRET = re.compile(r"sk-[A-Za-z0-9]{16,}")
BAD_ESCAPE = re.compile(r"%(?![a-fA-F0-9]{2})")
RESERVED = ("localhost", "local", "internal", "svc", "cluster.local", "home.arpa", "kubernetes.default")
SENSITIVE = frozenset("api_key apikey access_token auth_token token secret password passwd credential session_id".split())


def matches(host, rule):
    return host == rule or (rule.startswith("*.") and host.partition(".")[2] == rule[2:])


def allowed_url(raw, policy):
    if not isinstance(raw, str) or any(ord(char) < 32 or char == "\\" for char in raw):
        return False
    try:
        url = urlsplit(raw)
        host = (url.hostname or "").lower().removesuffix(".")
        valid_scheme = url.scheme == "https" and url.port in (None, 443)
        if policy.get("allowHTTP"):
            valid_scheme |= url.scheme == "http" and url.port in (None, 80)
        if (not valid_scheme or url.username is not None or url.netloc.endswith(":") or
                "[" in url.netloc or ";" in url.query or BAD_ESCAPE.search(url.query)):
            return False
        labels = host.split(".")
        if len(host) > 253 or len(labels) < 2 or NUMBER.fullmatch(labels[-1]) or any(not LABEL.fullmatch(label) for label in labels):
            return False
        if any(host == suffix or host.endswith("." + suffix) for suffix in RESERVED):
            return False
        if any(matches(host, rule) for rule in policy.get("blockedDomains", [])):
            return False
        allowed = policy.get("allowedDomains", [])
        return (not allowed or any(matches(host, rule) for rule in allowed)) and all(
            key.strip().lower() not in SENSITIVE and not SECRET.search(value)
            for key, value in parse_qsl(url.query, keep_blank_values=True)
        )
    except (ValueError, UnicodeError):
        return False


def bounded_text(text, size):
    encoded = text.encode("utf-8", errors="replace")
    return encoded[:size].decode("utf-8", errors="ignore"), len(encoded) > size


class InputError(Exception):
    pass


class Browser:
    def __init__(self, init):
        self.policy = init["policy"]
        self.proxy = {
            "server": init["proxyServer"], "username": init["proxyUsername"],
            "password": init["proxyPassword"], "bypass": "<-loopback>",
        }
        self.id = init["browserSessionId"]
        self.pages = []
        self.pending_popups = set()
        self.pending_explicit_tabs = 0
        self.unassigned_pages = []
        self.page = None
        self.refs = {}
        self.next_ref = 1
        self.side_effect = False

    async def start(self, playwright):
        self.browser = await playwright.chromium.launch(proxy=self.proxy, args=[
            "--disable-dev-shm-usage", "--no-first-run", "--disable-background-networking",
            "--disable-sync", "--disable-extensions", "--disable-quic",
            "--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
            "--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1",
            "--disable-features=DnsOverHttps,UseDnsHttpsSvcbAlpn",
        ])
        self.context = await self.browser.new_context(
            ignore_https_errors=False, accept_downloads=False, service_workers="block", permissions=[],
        )
        await self.context.route("**/*", self.route)
        await self.context.route_web_socket("**/*", self.block_socket)
        self.context.on("page", self.add_page)
        self.context.on("requestfailed", lambda request: self.pending_popups.discard(request))
        self.context.on("response", self.settle_popup_response)
        self.page = await self.new_page()

    async def block_socket(self, socket):
        await socket.close(code=1008, reason="WebSocket blocked by browser policy")

    def add_page(self, page):
        # Playwright links the pending navigation's frame to its Page before
        # emitting this event. Transfer its reservation in the same callback.
        matched = {request for request in self.pending_popups if self.request_page(request) == page}
        self.pending_popups.difference_update(matched)
        if not matched and self.pending_explicit_tabs:
            # The Page event can precede the new_page() reply. Only that reply
            # tells us which page owns the explicit reservation.
            self.unassigned_pages.append(page)
            return
        self.admit_page(page)

    def admit_page(self, page):
        if page.is_closed() or page in self.pages:
            return
        if self.tab_limit_reached():
            asyncio.create_task(page.close())
            return
        self.pages.append(page)
        page.on("close", lambda: self.remove_page(page))
        page.on("framenavigated", lambda frame: self.observe_navigation(page, frame))
        self.observe_navigation(page, page.main_frame)

    async def new_page(self):
        if self.tab_limit_reached():
            raise InputError("tab limit reached")
        self.pending_explicit_tabs += 1
        page = None
        try:
            page = await self.context.new_page()
        finally:
            self.pending_explicit_tabs -= 1
            if page is not None:
                self.admit_page(page)
                if page in self.unassigned_pages:
                    self.unassigned_pages.remove(page)
            if not self.pending_explicit_tabs:
                unassigned, self.unassigned_pages = self.unassigned_pages, []
                for candidate in unassigned:
                    self.admit_page(candidate)
        if page not in self.live_pages():
            raise InputError("new tab closed before it could be selected")
        return page

    def settle_popup_response(self, response):
        # These statuses finish a navigation without committing a document.
        # Keep reservations for redirects and documents until the next hop or Page event.
        if response.status in (204, 205):
            self.pending_popups.discard(response.request)

    def remove_page(self, page):
        if page in self.pages:
            self.pages.remove(page)
        if self.page == page:
            self.page = next(iter(self.live_pages()), None)
        self.invalidate_page_refs(page)

    def invalidate_page_refs(self, page):
        handles = [self.refs.pop(ref)[1] for ref, entry in list(self.refs.items()) if entry[0] == page]
        if handles:
            asyncio.create_task(self.dispose_handles(handles))

    @staticmethod
    async def dispose_handles(handles):
        await asyncio.gather(*(handle.dispose() for handle in handles), return_exceptions=True)

    def observe_navigation(self, page, frame):
        if frame != page.main_frame:
            return
        self.invalidate_page_refs(page)
        if frame.url not in ("about:blank", "chrome-error://chromewebdata/", "") and not allowed_url(frame.url, self.policy):
            asyncio.create_task(page.close())

    def live_pages(self):
        return [page for page in self.pages if not page.is_closed()]

    def tab_limit_reached(self):
        return len(self.live_pages()) + len(self.pending_popups) + self.pending_explicit_tabs >= self.policy["maxTabs"]

    @staticmethod
    def request_page(request):
        try:
            return request.frame.page
        except Error:
            return None

    async def route(self, route):
        request = route.request
        try:
            previous = request.redirected_from
            reserved = previous in self.pending_popups
            if reserved:
                self.pending_popups.remove(previous)
                self.pending_popups.add(request)
            if not allowed_url(request.url, self.policy) or request.resource_type == "websocket":
                await route.abort("blockedbyclient")
                return
            if self.request_page(request) not in self.live_pages():
                if not request.is_navigation_request() or (not reserved and self.tab_limit_reached()):
                    await route.abort("blockedbyclient")
                    return
                self.pending_popups.add(request)
            await route.continue_()
        except Exception:
            self.pending_popups.discard(request)
            # A navigation without a verified target must fail closed.
            try:
                await route.abort("blockedbyclient")
            except Exception:
                pass

    def current_page(self):
        if self.page is None or self.page.is_closed():
            raise InputError("select an open tab first")
        return self.page

    @staticmethod
    def text(params, key, allow_empty=False):
        value = params.get(key)
        if not isinstance(value, str) or (not allow_empty and not value):
            raise InputError(f"invalid {key}")
        return value

    def element(self, params):
        if params.get("browserSessionId") != self.id:
            raise InputError("browser session changed, take a new snapshot")
        ref = self.text(params, "ref")
        entry = self.refs.get(ref)
        if entry is None or entry[0] != self.current_page():
            raise InputError("element reference expired, take a new snapshot")
        return entry[1]

    async def snapshot(self, page):
        old, self.refs = self.refs, {}
        await self.dispose_handles(element for _, element in old.values())
        budget = self.policy["maxSnapshotBytes"]
        snapshot = await page.evaluate_handle("""limit => {
            const elements = [], labelParts = [];
            const body = document.body;
            if (!body) return {elements, labels: [], text: "", truncated: false};
            const selector = "a[href], button, input:not([type=hidden]), textarea, select, [role=button], [contenteditable=true]";
            const MAX_VISITED_NODES = 4000, MAX_ELEMENTS = 200, MAX_LABEL_BYTES = 160;
            const encoder = new TextEncoder(), decoder = new TextDecoder("utf-8", {ignoreBOM: true});
            const skipTags = new Set(["script", "style", "noscript", "template"]);
            const text = {chunks: [], remaining: limit};
            const stack = [{node: body, label: null}];
            let visited = 0;
            let truncated = false;

            const append = (part, bytes) => {
                if (part.remaining) {
                    const prefix = bytes.subarray(0, part.remaining);
                    part.chunks.push(decoder.decode(prefix, {stream: true}));
                    // Drop any incomplete UTF-8 character at the cut.
                    decoder.decode();
                    part.remaining -= prefix.length;
                }
            };

            while (stack.length) {
                let {node, label} = stack.pop();
                if (++visited > MAX_VISITED_NODES) {
                    truncated = true;
                    break;
                }
                if (node !== body && node.nextSibling) stack.push({node: node.nextSibling, label});
                if (node.nodeType === Node.ELEMENT_NODE) {
                    if (skipTags.has(node.localName)) continue;
                    const style = getComputedStyle(node);
                    if (style.display === "none" || style.contentVisibility === "hidden" ||
                        style.visibility === "hidden" || style.visibility === "collapse") continue;
                    if (node.matches(selector) && node.checkVisibility()) {
                        const rect = node.getBoundingClientRect();
                        if (rect.width && rect.height) {
                            if (elements.length === MAX_ELEMENTS) {
                                truncated = true;
                            } else {
                                elements.push(node);
                                const ariaLabel = node.getAttribute("aria-label");
                                const fallback = node.getAttribute("placeholder") ||
                                    node.getAttribute("name") || node.localName;
                                const part = {chunks: [], remaining: MAX_LABEL_BYTES, ariaLabel, fallback, parent: label};
                                labelParts.push(part);
                                if (!ariaLabel) label = part;
                            }
                        }
                    }
                    if (node.firstChild) stack.push({node: node.firstChild, label});
                } else if (node.nodeType === Node.TEXT_NODE && node.length) {
                    // One extra UTF-16 unit is enough to detect a truncated prefix.
                    const chars = Math.max(text.remaining, label ? MAX_LABEL_BYTES : 0) + 1;
                    const bytes = encoder.encode(node.substringData(0, chars));
                    if (bytes.length > text.remaining) truncated = true;
                    append(text, bytes);
                    for (let part = label; part; part = part.parent) append(part, bytes);
                }
            }
            const labels = labelParts.map(part =>
                (part.ariaLabel || part.chunks.join("") || part.fallback).slice(0, MAX_LABEL_BYTES));
            return {elements, labels, text: text.chunks.join(""), truncated};
        }""", budget)
        handles = {}
        try:
            data = await snapshot.evaluate("({labels, text, truncated}) => ({labels, text, truncated})")
            elements = await snapshot.get_property("elements")
            try:
                handles = await elements.get_properties()
            finally:
                await elements.dispose()
        finally:
            await snapshot.dispose()
        lines = []
        try:
            for index, label in enumerate(data["labels"]):
                label, _ = bounded_text(" ".join(label.split()), 160)
                ref = f"e{self.next_ref}"
                line = f"{ref}: {label}\n"
                size = len(line.encode("utf-8"))
                if size > budget:
                    break
                self.next_ref += 1
                self.refs[ref] = (page, handles.pop(str(index)).as_element())
                lines.append(line)
                budget -= size
            text, truncated = bounded_text(data["text"], budget)
            return {"text": "".join(lines) + text,
                    "truncated": truncated or data["truncated"] or len(lines) < len(data["labels"])}
        finally:
            await self.dispose_handles(handles.values())

    async def navigate(self, page, url):
        try:
            response = await page.goto(url, wait_until="domcontentloaded")
        except Error as error:
            if "net::ERR_BLOCKED_BY_CLIENT" in str(error):
                raise InputError("navigation blocked by browser policy") from None
            if "net::ERR_TUNNEL_CONNECTION_FAILED" in str(error):
                raise InputError("navigation failed to establish a proxy tunnel") from None
            raise
        if response is None or urlsplit(response.url).scheme != "http":
            return
        reason = await response.header_value("x-agentic-browser-proxy-error")
        if reason is not None:
            message = {
                "policy": "navigation blocked by proxy policy",
                "timeout": "browser egress proxy timed out",
                "authentication": "browser egress proxy authentication failed",
            }.get(reason, "browser egress proxy could not reach the upstream")
            raise InputError(message)

    async def tabs(self, params):
        command = params.get("command", "list")
        pages = self.live_pages()
        if command == "new":
            if self.tab_limit_reached():
                raise InputError("tab limit reached")
            url = params.get("url")
            if url is not None and not allowed_url(url, self.policy):
                raise InputError("navigation URL blocked by browser policy")
            self.side_effect = True
            self.page = await self.new_page()
            if url is not None:
                await self.navigate(self.page, url)
        elif command in ("switch", "close"):
            index = params.get("index")
            if type(index) is not int or not 0 <= index < len(pages):
                raise InputError("invalid tab index")
            self.side_effect = True
            if command == "switch":
                self.page = pages[index]
            else:
                await pages[index].close()
        elif command != "list":
            raise InputError("invalid tab command")
        return {"tabs": [{"index": index, "url": page.url, "active": page == self.page}
                         for index, page in enumerate(self.live_pages())]}

    async def perform(self, request):
        action = request["action"]
        params = request.get("params") or {}
        if not isinstance(params, dict):
            raise InputError("action params must be an object")
        self.context.set_default_timeout(request["timeoutSeconds"] * 1000)
        if action == "tabs":
            return await self.tabs(params)
        page = self.current_page()
        if action == "snapshot":
            return await self.snapshot(page)
        if action == "navigate":
            url = self.text(params, "url")
            if not allowed_url(url, self.policy):
                raise InputError("navigation URL blocked by browser policy")
            self.side_effect = True
            await self.navigate(page, url)
            return {"url": page.url}
        if action == "screenshot":
            operation = request["operationId"]
            if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._:-]{0,63}", operation):
                raise InputError("invalid screenshot operation")
            await page.screenshot(path=f"shot-{operation}.png", type="png")
            return {"captured": True}
        if action == "scroll":
            x = params.get("x", 0)
            y = params.get("y", 0)
            if any(type(n) not in (float, int) or not -10000 <= n <= 10000 for n in (x, y)):
                raise InputError("invalid scroll delta")
            self.side_effect = True
            await page.mouse.wheel(x, y)
            return {}
        if action not in ("click", "type", "press_key", "select"):
            raise InputError("invalid browser action")
        element = self.element(params) if action != "press_key" or "ref" in params else None
        if element is not None and not await element.evaluate("el => el.isConnected"):
            raise InputError("element reference expired, take a new snapshot")
        if action == "click":
            self.side_effect = True
            await element.click()
        elif action == "type":
            text = self.text(params, "text", allow_empty=True)
            self.side_effect = True
            await element.fill(text)
        elif action == "press_key":
            key = self.text(params, "key")
            self.side_effect = True
            await (element or page.keyboard).press(key)
        else:
            value = self.text(params, "value", allow_empty=True)
            self.side_effect = True
            await element.select_option(value=value)
        return {"url": page.url}

    async def dispatch(self, request):
        self.side_effect = False
        reply = {"browserSessionId": self.id}
        try:
            reply["result"] = await self.perform(request)
        except InputError as error:
            reply.update(error=str(error), correctable=not self.side_effect)
        except Exception:
            # Playwright errors may include URLs, page text or form values.
            reply.update(error="browser action failed", correctable=False)
        reply["sideEffect"] = self.side_effect
        return reply


def emit(reply):
    print(json.dumps(reply, ensure_ascii=False, separators=(",", ":")), flush=True)


async def read_message():
    line = await asyncio.to_thread(sys.stdin.buffer.readline, (64 << 10) + 1)
    if not line:
        return None
    if len(line) > 64 << 10:
        raise ValueError("NDJSON message too large")
    message = json.loads(line)
    if not isinstance(message, dict):
        raise ValueError("NDJSON message must be an object")
    return message


async def main():
    from playwright.async_api import async_playwright

    init = await read_message()
    if not init or init.get("action") != "init":
        return
    async with async_playwright() as playwright:
        browser = Browser(init)
        await browser.start(playwright)
        emit({"ready": True})
        while (request := await read_message()) is not None:
            emit(await browser.dispatch(request))


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except Exception:
        # Avoid printing initialization data or browser command diagnostics.
        sys.exit(1)
