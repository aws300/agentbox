"""The agent's own browser driver: Playwright on a cloud browser, through agentbox.

agentbox has no click or type tools. An agent drives a cloud browser with its own tooling
over the Chrome DevTools Protocol (CDP), and the CDP address agentbox hands out is its own
WebSocket proxy, which authenticates the upgrade request like any other call:

    BrowserService/StartBrowser      start a browser (by name: the same one again)
    BrowserService/ConnectBrowser    the proxy address, wss://<agentbox>/v1/browsers/<id>/cdp
    playwright connect_over_cdp(address, headers={"Authorization": "Bearer <delegated token>"})

No browser runs in the playground's pod (Playwright is installed without one). A
conversation has at most one cloud browser. The CDP connection is dropped at the end of
every turn; the browser itself stays for the next turn and is stopped through agentbox when
the conversation's boxes are closed (boxes.py) or it has not been used for a while. A
browser that agentbox ended first (its idle timeout) is noticed at the next use and a new
one is started in its place.
"""

from __future__ import annotations

import contextlib
import time
from collections.abc import Awaitable, Callable
from typing import Protocol
from urllib.parse import urlsplit

from app.playground.agentbox import AgentboxClient, AgentboxError

NAVIGATION_TIMEOUT_MS = 45_000
SETTLE_TIMEOUT_MS = 8_000
MAX_PAGE_TEXT_CHARS = 20_000


class BrowserError(Exception):
    """Something the model can be told: a bad address, a page that did not load."""


class RemotePage(Protocol):
    """What the tools need of a page. Playwright's ``Page`` behind ``PlaywrightPage``."""

    async def open(self, url: str) -> tuple[str, str]: ...
    async def text(self) -> str: ...
    async def screenshot(self) -> bytes: ...
    async def close(self) -> None: ...


type Connector = Callable[[str, str], Awaitable[RemotePage]]

# Refusals that say nothing about the browser itself: a retry under a new name would not help.
_NOT_ABOUT_THE_BROWSER = ("unavailable", "unauthenticated", "permission_denied", "resource_exhausted")


class PlaywrightPage:
    """One tab of a cloud browser, driven over CDP."""

    def __init__(self, playwright: object, browser: object, page: object) -> None:
        self._playwright = playwright
        self._browser = browser
        self._page = page

    async def open(self, url: str) -> tuple[str, str]:
        from playwright.async_api import Error, Page

        page: Page = self._page  # type: ignore[assignment]
        try:
            await page.goto(url, wait_until="domcontentloaded", timeout=NAVIGATION_TIMEOUT_MS)
        except Error as exc:
            raise BrowserError(f"the page did not load: {str(exc).splitlines()[0][:200]}") from None
        # The document is there; give its styles and pictures a moment, so that a screenshot
        # taken next is of the page and not of a white sheet. A page that never finishes
        # loading (a long poll, a slow advertisement) is used as it is.
        with contextlib.suppress(Error):
            await page.wait_for_load_state("load", timeout=SETTLE_TIMEOUT_MS)
        return await page.title(), page.url

    async def text(self) -> str:
        from playwright.async_api import Page

        page: Page = self._page  # type: ignore[assignment]
        return await page.inner_text("body", timeout=NAVIGATION_TIMEOUT_MS)

    async def screenshot(self) -> bytes:
        from playwright.async_api import Page

        page: Page = self._page  # type: ignore[assignment]
        return await page.screenshot(type="png", timeout=NAVIGATION_TIMEOUT_MS)

    async def close(self) -> None:
        from playwright.async_api import Browser, Playwright

        browser: Browser = self._browser  # type: ignore[assignment]
        playwright: Playwright = self._playwright  # type: ignore[assignment]
        try:
            # Ends the CDP connection; the cloud browser itself is stopped through agentbox.
            await browser.close()
        finally:
            await playwright.stop()


async def connect_with_playwright(cdp_url: str, authorization: str) -> RemotePage:
    """Attach Playwright to the cloud browser behind agentbox's CDP proxy."""
    from playwright.async_api import async_playwright

    playwright = await async_playwright().start()
    try:
        browser = await playwright.chromium.connect_over_cdp(cdp_url, headers={"Authorization": authorization})
        context = browser.contexts[0] if browser.contexts else await browser.new_context()
        page = context.pages[0] if context.pages else await context.new_page()
    except BaseException:
        await playwright.stop()
        raise
    return PlaywrightPage(playwright, browser, page)


class CloudBrowser:
    """The cloud browser of one conversation, started on first use."""

    def __init__(self, environment: str, name: str, connect: Connector = connect_with_playwright) -> None:
        self._environment = environment
        self._base_name = name
        self._connect = connect
        # Every start gets a name of its own: agentbox keeps the name of a stopped browser
        # for a while. The name is set before the start is asked for and the id when it has
        # answered, so a start that was interrupted in between can be found again by name.
        self._starts = 0
        self._name = ""
        self._browser_id = ""
        self._page: RemotePage | None = None
        self._opened = False
        # Screenshots taken in this conversation: their names count on across turns.
        self.screenshots = 0
        self.last_used = time.monotonic()
        # time.time() at which the running browser was started.
        self.opened_at = 0.0

    @property
    def started(self) -> bool:
        return bool(self._browser_id)

    @property
    def browser_id(self) -> str:
        return self._browser_id

    @property
    def environment(self) -> str:
        return self._environment

    @property
    def pending_name(self) -> str:
        """The name of a start whose answer never arrived; "" when there is none."""
        return "" if self._browser_id else self._name

    def adopt(self, browser_id: str) -> None:
        """The browser of an interrupted start, found again by its name."""
        self._browser_id, self.opened_at = browser_id, time.time()

    async def _ensure(self, agentbox: AgentboxClient) -> RemotePage:
        self.last_used = time.monotonic()
        if self._page is None:
            # The first use in a turn. A browser of an earlier turn may have been ended by
            # agentbox since (its idle timeout): then this conversation has none.
            if self._browser_id and not await self._alive(agentbox):
                await self.release()
            if not self._browser_id:
                await self._start(agentbox)
            cdp_url = await agentbox.connect_browser(self._browser_id)
            try:
                self._page = await self._connect(cdp_url, agentbox.authorization)
            except Exception as exc:
                # The exception of a WebSocket client can quote the request; its type is enough.
                raise BrowserError(f"could not connect to the cloud browser ({type(exc).__name__})") from None
        return self._page

    async def _alive(self, agentbox: AgentboxClient) -> bool:
        return any(b.resource_id == self._browser_id and b.usable for b in await agentbox.list_browsers())

    async def _start(self, agentbox: AgentboxClient) -> None:
        retried = bool(self._name)
        if not retried:
            self._new_name()
        try:
            browser_id = await agentbox.start_browser(self._environment, self._name)
        except AgentboxError as exc:
            if not retried or exc.code in _NOT_ABOUT_THE_BROWSER:
                raise
            # The browser of the interrupted start has ended and still holds its name.
            self._new_name()
            browser_id = await agentbox.start_browser(self._environment, self._name)
        self._browser_id, self.opened_at = browser_id, time.time()

    def _new_name(self) -> None:
        self._starts += 1
        self._name = f"{self._base_name}-b{self._starts}"

    async def open(self, agentbox: AgentboxClient, url: str) -> tuple[str, str]:
        """Navigate; returns the page's title and its final address."""
        parts = urlsplit(url)
        if parts.scheme not in ("http", "https") or not parts.hostname:
            raise BrowserError("only http and https addresses can be opened")
        page = await self._ensure(agentbox)
        result = await page.open(url)
        self._opened = True
        return result

    async def text(self, agentbox: AgentboxClient) -> str:
        page = await self._opened_page(agentbox)
        text = await page.text()
        if len(text) > MAX_PAGE_TEXT_CHARS:
            return text[:MAX_PAGE_TEXT_CHARS] + "\n[the page continues; the text was cut here]"
        return text

    async def screenshot(self, agentbox: AgentboxClient) -> bytes:
        data = await (await self._opened_page(agentbox)).screenshot()
        self.screenshots += 1
        return data

    async def watch_link(self, agentbox: AgentboxClient) -> str:
        """A view page link for the person; starts the browser if there is none yet."""
        await self._ensure(agentbox)
        return await agentbox.request_live_view(self._browser_id)

    async def _opened_page(self, agentbox: AgentboxClient) -> RemotePage:
        if not self._opened:
            raise BrowserError("no page is open yet: call browser_open first")
        return await self._ensure(agentbox)

    async def disconnect(self) -> None:
        """Drop the CDP connection (the delegated token it was opened with does not outlive a turn)."""
        page, self._page = self._page, None
        if page is not None:
            # The connection may be gone already.
            with contextlib.suppress(Exception):
                await page.close()

    async def release(self) -> None:
        """This conversation has no browser any more: it was stopped, or agentbox ended it."""
        await self.disconnect()
        self._name, self._browser_id, self._opened, self.opened_at = "", "", False, 0.0
