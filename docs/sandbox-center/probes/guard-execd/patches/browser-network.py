"""Adapt the pinned Chromium CDP request interceptor for the browser runtime."""

import sys
from pathlib import Path


manager = Path(sys.argv[1])
source = manager.read_text()

# Route each redirect through the same Playwright/CDP interception session. A
# second Fetch session can stall requests while Playwright handles proxy auth.
# Browser proxy credentials must never satisfy an origin challenge.
replacements = (
    ('const shouldProvideCredentials = this._shouldProvideCredentials(event.request.url);',
     'const shouldProvideCredentials = event.authChallenge.source === "Proxy" && '
     'this._shouldProvideCredentials(event.request.url);'),
    ('if (redirectedFrom || !this._userRequestInterceptionEnabled && this._protocolRequestInterceptionEnabled) {',
     'if (!this._userRequestInterceptionEnabled && this._protocolRequestInterceptionEnabled) {'),
    ('      session.send("Network.enable"),',
     '      session.send("Network.enable"),\n'
     '      session.send("Network.setBlockedURLs", { urls: ["ws://*", "wss://*", "file://*", "ftp://*"] }),'),
    ('    if (!frame && !this._serviceWorker) {\n      if (requestPausedEvent)\n'
     '        requestPausedSessionInfo.session._sendMayFail("Fetch.continueRequest", { requestId: requestPausedEvent.requestId });',
     '    if (!frame && !this._serviceWorker) {\n      if (requestPausedEvent)\n'
     '        requestPausedSessionInfo.session._sendMayFail("Fetch.failRequest", '
     '{ requestId: requestPausedEvent.requestId, errorReason: "BlockedByClient" });'),
)
for original, replacement in replacements:
    if source.count(original) != 1:
        raise SystemExit("unexpected Playwright Chromium network handler")
    source = source.replace(original, replacement)
manager.write_text(source)
