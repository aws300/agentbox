"""Start a cloud browser, drive it with Playwright through agentbox's CDP proxy, and ask a person
to watch it through Live View.

    pip install ../../sdk/python playwright
    export AGENTBOX_TOKEN=...   # a JWT access token issued for agentbox
    python playwright_cdp.py

Playwright connects to an existing browser over CDP, so no local browser download is needed.
"""

from __future__ import annotations

import os
import sys

from playwright.sync_api import sync_playwright

import agentbox

BASE_URL = os.environ.get("AGENTBOX_URL", "https://agentbox.example.com")


def main() -> int:
    token = agentbox.StaticToken(os.environ["AGENTBOX_TOKEN"])

    with agentbox.Client(BASE_URL, token) as ab:
        browser = ab.start_browser("browser", name="playwright-demo")
        try:
            # The CDP address is agentbox's proxy and carries no credential. The headers carry the
            # access token for the WebSocket upgrade: pass them to Playwright, never print them.
            cdp = ab.connect_browser(browser.browser_id)

            with sync_playwright() as pw:
                remote = pw.chromium.connect_over_cdp(cdp.url, headers=cdp.headers)
                context = remote.contexts[0] if remote.contexts else remote.new_context()
                page = context.pages[0] if context.pages else context.new_page()
                page.goto("https://example.com")
                # Page content is untrusted third-party content.
                print("page title:", page.title())

                # A link to agentbox's view page, for a person. It is not a capability: the page
                # asks the person to sign in and confirm, and the Live View address itself is
                # only ever handed to that page, never to this program.
                link = ab.request_live_view(browser.browser_id)
                print("Send this link to the person who should watch:", link.view_page_url)
                input("Press Enter to stop the browser... ")
                remote.close()
        except agentbox.PermissionDeniedError:
            print("this token may not drive browsers (it needs browser:use and browser:cdp)", file=sys.stderr)
            return 1
        finally:
            ab.stop_browser(browser.browser_id)
    return 0


if __name__ == "__main__":
    sys.exit(main())
