"""Thin client for agentbox: get a token, call the API.

    import agentbox

    with agentbox.Client("https://agentbox.example.com", token=my_token_provider) as ab:
        box = ab.create_box("code", name="demo")
        print(ab.execute_code(box.box_id, "print(1 + 1)").collect().stdout)

The client never obtains, stores or logs tokens, and no method takes a user, organisation or
tenant: the caller is whoever the access token names.
"""

from ._client import (
    VERSION,
    AgentStream,
    AsyncAgentStream,
    AsyncClient,
    AsyncExecStream,
    Client,
    ExecStream,
)
from ._errors import (
    AgentboxError,
    AlreadyExistsError,
    FailedPreconditionError,
    InvalidArgumentError,
    NotFoundError,
    PermissionDeniedError,
    ResourceExhaustedError,
    StreamIncompleteError,
    UnauthenticatedError,
    UnavailableError,
    UnimplementedError,
)
from ._streams import AsyncCommandStream, AsyncShell, CommandStream, Shell, is_stdin_not_supported
from ._tokens import AsyncCachedToken, AsyncTokenProvider, CachedToken, StaticToken, TokenProvider
from ._types import (
    Agent,
    AgentEvent,
    AgentReply,
    Box,
    BoxCapabilities,
    Browser,
    CDPConnection,
    ExecEvent,
    ExecExit,
    ExecResult,
    File,
    FileInfo,
    LiveViewLink,
    SearchResult,
    Ticket,
    Toolset,
)

__version__ = VERSION

__all__ = [
    "Agent",
    "AgentEvent",
    "AgentReply",
    "AgentStream",
    "AgentboxError",
    "AlreadyExistsError",
    "AsyncAgentStream",
    "AsyncCachedToken",
    "AsyncClient",
    "AsyncCommandStream",
    "AsyncExecStream",
    "AsyncShell",
    "AsyncTokenProvider",
    "Box",
    "BoxCapabilities",
    "Browser",
    "CDPConnection",
    "CachedToken",
    "Client",
    "CommandStream",
    "ExecEvent",
    "ExecExit",
    "ExecResult",
    "ExecStream",
    "FailedPreconditionError",
    "File",
    "FileInfo",
    "InvalidArgumentError",
    "LiveViewLink",
    "NotFoundError",
    "PermissionDeniedError",
    "ResourceExhaustedError",
    "SearchResult",
    "Shell",
    "StaticToken",
    "StreamIncompleteError",
    "Ticket",
    "TokenProvider",
    "Toolset",
    "UnauthenticatedError",
    "UnavailableError",
    "UnimplementedError",
    "__version__",
    "is_stdin_not_supported",
]
