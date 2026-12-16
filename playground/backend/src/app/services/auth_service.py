"""AuthService implementation shared by Connect and native gRPC."""

from __future__ import annotations

import os
from dataclasses import dataclass
from typing import TYPE_CHECKING, Any, Self, cast
from urllib.parse import quote, urlencode

import grpc
import httpx
from connectrpc.code import Code
from connectrpc.errors import ConnectError

from app.server.cookies import CookieManager, is_native_grpc_content_type
from app.server.identity import validated_claims
from auth.v1 import auth_pb2
from infra.logging import inject
from infra.oidc import OIDCProvider

if TYPE_CHECKING:
    import grpc.aio
    from connectrpc.request import RequestContext


class _RpcError(Exception):
    _GRPC_MAP: dict[Code, grpc.StatusCode] = {
        Code.UNAUTHENTICATED: grpc.StatusCode.UNAUTHENTICATED,
        Code.UNIMPLEMENTED: grpc.StatusCode.UNIMPLEMENTED,
        Code.INVALID_ARGUMENT: grpc.StatusCode.INVALID_ARGUMENT,
        Code.FAILED_PRECONDITION: grpc.StatusCode.FAILED_PRECONDITION,
        Code.INTERNAL: grpc.StatusCode.INTERNAL,
    }

    def __init__(self, code: Code, message: str) -> None:
        super().__init__(message)
        self.code = code
        self.message = message

    def to_connect(self) -> ConnectError:
        return ConnectError(self.code, self.message)

    def to_grpc_code(self) -> grpc.StatusCode:
        return self._GRPC_MAP.get(self.code, grpc.StatusCode.INTERNAL)


@dataclass(frozen=True, slots=True)
class _TokenPayload:
    token_type: str = ""
    access_token: str = ""
    refresh_token: str = ""
    expires_in: int = 0
    refresh_expires_in: int = 0
    id_token: str = ""
    sub: str = ""

    @classmethod
    def from_json(cls, raw: object) -> Self:
        if not isinstance(raw, dict):
            raise ValueError("expected JSON object")
        data = cast(dict[str, Any], raw)
        return cls(
            token_type=_string_value(data, "token_type"),
            access_token=_string_value(data, "access_token"),
            refresh_token=_string_value(data, "refresh_token"),
            expires_in=_integer_value(data, "expires_in"),
            refresh_expires_in=_integer_value(data, "refresh_expires_in"),
            id_token=_string_value(data, "id_token"),
            sub=_string_value(data, "sub"),
        )


def _string_value(data: dict[str, Any], key: str) -> str:
    value = data.get(key, "")
    if not isinstance(value, str):
        raise ValueError(f"{key} must be a string")
    return value


def _integer_value(data: dict[str, Any], key: str) -> int:
    value = data.get(key, 0)
    if isinstance(value, bool) or not isinstance(value, int):
        raise ValueError(f"{key} must be an integer")
    return value


class AuthService:
    """ConnectRPC + gRPC AuthService implementation.

    Predates ``app.server.rpc``: besides the snake_case methods every service has, it keeps
    a second, PascalCase set that native gRPC calls with the raw grpc context. New services
    write each RPC once; see NoteService.
    """

    def __init__(
        self,
        provider: OIDCProvider | None = None,
        cookies: CookieManager | None = None,
    ) -> None:
        self._provider = provider
        self._cookies = cookies
        self._http = httpx.AsyncClient(timeout=30.0)

    async def close(self) -> None:
        await self._http.aclose()

    async def _validate_bearer(self, auth_header: str) -> auth_pb2.UserInfo:
        if self._provider is None:
            inject(auth_mode="guest")
            return auth_pb2.UserInfo(sub="guest")
        if not auth_header.startswith("Bearer "):
            raise ValueError("missing authorization header")
        token = auth_header[7:]
        # Normally the auth interceptor has validated this token moments ago.
        claims = validated_claims(token) or await self._provider.validate_token(token)
        inject(email=claims.email)
        return auth_pb2.UserInfo(
            sub=claims.sub,
            name=claims.name,
            email=claims.email,
            picture=claims.picture,
            project_id=claims.project_id,
            groups=claims.groups,
        )

    def _do_authorize(self, redirect_uri: str, code_challenge: str, state: str) -> auth_pb2.AuthorizeResponse:
        if self._provider is None:
            raise _RpcError(Code.UNIMPLEMENTED, "auth is disabled")
        discovery = self._provider.get_discovery()
        params = {
            "response_type": "code",
            "client_id": self._provider.client_id,
            "redirect_uri": redirect_uri,
            "code_challenge": code_challenge,
            "code_challenge_method": "S256",
            "state": state,
            "scope": self._provider.scopes,
        }
        return auth_pb2.AuthorizeResponse(authorize_url=discovery.authorization_endpoint + "?" + urlencode(params))

    async def _do_token(
        self,
        grant_type: str,
        code: str = "",
        redirect_uri: str = "",
        code_verifier: str = "",
        refresh_token: str = "",
    ) -> _TokenPayload:
        if self._provider is None:
            raise _RpcError(Code.UNIMPLEMENTED, "auth is disabled")
        inject(grant_type=grant_type)
        discovery = self._provider.get_discovery()
        form = {"grant_type": grant_type, "client_id": self._provider.client_id}
        if self._provider.client_secret:
            form["client_secret"] = self._provider.client_secret
        if grant_type == "authorization_code":
            form.update(code=code, redirect_uri=redirect_uri, code_verifier=code_verifier)
        elif grant_type == "refresh_token":
            form["refresh_token"] = refresh_token
        else:
            raise _RpcError(Code.INVALID_ARGUMENT, f"unsupported grant_type: {grant_type}")

        try:
            response = await self._http.post(
                discovery.token_endpoint,
                data=form,
                headers={"Content-Type": "application/x-www-form-urlencoded"},
            )
        except httpx.HTTPError as exc:
            raise _RpcError(Code.INTERNAL, f"do token request: {exc}") from exc
        if response.status_code != 200:
            raise _RpcError(Code.UNAUTHENTICATED, f"token endpoint: {response.text}")
        try:
            payload: object = response.json()
            return _TokenPayload.from_json(payload)
        except (TypeError, ValueError) as exc:
            raise _RpcError(Code.INTERNAL, f"decode token response: {exc}") from exc

    def _token_response(self, payload: _TokenPayload, *, hide_tokens: bool = False) -> auth_pb2.TokenResponse:
        return auth_pb2.TokenResponse(
            token_type=payload.token_type,
            access_token="" if hide_tokens else payload.access_token,
            refresh_token="" if hide_tokens else payload.refresh_token,
            expires_in=payload.expires_in,
            id_token="" if hide_tokens else payload.id_token,
            sub=payload.sub,
        )

    def _do_logout(self, redirect_uri: str, id_token_hint: str = "") -> auth_pb2.LogoutResponse:
        if self._provider is None:
            raise _RpcError(Code.UNIMPLEMENTED, "auth is disabled")
        discovery = self._provider.get_discovery()
        if not discovery.end_session_endpoint:
            raise _RpcError(Code.FAILED_PRECONDITION, "end_session_endpoint not available")

        if self._provider.oidc_logout:
            url = (
                f"{discovery.end_session_endpoint}"
                f"?client_id={quote(self._provider.client_id)}"
                f"&post_logout_redirect_uri={quote(redirect_uri)}"
            )
            if id_token_hint:
                url += f"&id_token_hint={quote(id_token_hint)}"
        else:
            url = (
                f"{discovery.end_session_endpoint}"
                f"?client_id={quote(self._provider.client_id)}"
                f"&logout_uri={quote(redirect_uri)}"
            )
        return auth_pb2.LogoutResponse(logout_url=url)

    async def get_user_info(
        self,
        request: auth_pb2.GetUserInfoRequest,
        ctx: RequestContext[auth_pb2.GetUserInfoRequest, auth_pb2.UserInfo],
    ) -> auth_pb2.UserInfo:
        auth_header: str = ctx.request_headers.get("authorization") or ""
        try:
            return await self._validate_bearer(auth_header)
        except ValueError as exc:
            raise ConnectError(Code.UNAUTHENTICATED, str(exc)) from exc
        except Exception as exc:
            raise ConnectError(Code.INTERNAL, f"get user info: {exc}") from exc

    async def authorize(
        self,
        request: auth_pb2.AuthorizeRequest,
        ctx: RequestContext[auth_pb2.AuthorizeRequest, auth_pb2.AuthorizeResponse],
    ) -> auth_pb2.AuthorizeResponse:
        try:
            return self._do_authorize(request.redirect_uri, request.code_challenge, request.state)
        except _RpcError as exc:
            raise exc.to_connect() from exc
        except Exception as exc:
            raise ConnectError(Code.INTERNAL, f"authorize: {exc}") from exc

    async def token(
        self,
        request: auth_pb2.TokenRequest,
        ctx: RequestContext[auth_pb2.TokenRequest, auth_pb2.TokenResponse],
    ) -> auth_pb2.TokenResponse:
        try:
            payload = await self._do_token(
                grant_type=request.grant_type,
                code=request.code,
                redirect_uri=request.redirect_uri,
                code_verifier=request.code_verifier,
                refresh_token=request.refresh_token,
            )
        except _RpcError as exc:
            raise exc.to_connect() from exc
        except Exception as exc:
            raise ConnectError(Code.INTERNAL, f"token: {exc}") from exc

        try:
            cookies = self._cookies
            cookie_mode = cookies is not None and not is_native_grpc_content_type(
                ctx.request_headers.get("content-type") or ""
            )
            if not cookie_mode or cookies is None:
                return self._token_response(payload)

            host = _connect_host(ctx)
            secure = _connect_is_https(ctx)
            refresh_cookie = cookies.build_refresh_cookie(
                payload.refresh_token,
                host,
                payload.refresh_expires_in,
                secure,
            )
            token_cookie = cookies.build_token_cookie(
                payload.id_token,
                payload.access_token,
                host,
                payload.expires_in,
                secure,
            )
            if token_cookie is None:
                raise ValueError("token response does not contain a JWT suitable for the credentials cookie")
            ctx.response_headers.add("Set-Cookie", refresh_cookie)
            ctx.response_headers.add("Set-Cookie", token_cookie)
            return self._token_response(payload, hide_tokens=True)
        except Exception as exc:
            raise ConnectError(Code.INTERNAL, f"set token cookies: {exc}") from exc

    async def logout(
        self,
        request: auth_pb2.LogoutRequest,
        ctx: RequestContext[auth_pb2.LogoutRequest, auth_pb2.LogoutResponse],
    ) -> auth_pb2.LogoutResponse:
        try:
            response = self._do_logout(request.redirect_uri, request.id_token_hint)
        except _RpcError as exc:
            raise exc.to_connect() from exc
        except Exception as exc:
            raise ConnectError(Code.INTERNAL, f"logout: {exc}") from exc

        try:
            cookies = self._cookies
            cookie_mode = cookies is not None and not is_native_grpc_content_type(
                ctx.request_headers.get("content-type") or ""
            )
            if cookie_mode and cookies is not None:
                for cookie in cookies.clear_cookies(_connect_host(ctx), _connect_is_https(ctx)):
                    ctx.response_headers.add("Set-Cookie", cookie)
            return response
        except Exception as exc:
            raise ConnectError(Code.INTERNAL, f"clear token cookies: {exc}") from exc

    async def GetUserInfo(
        self,
        request: auth_pb2.GetUserInfoRequest,
        context: grpc.aio.ServicerContext[auth_pb2.GetUserInfoRequest, auth_pb2.UserInfo],
    ) -> auth_pb2.UserInfo | None:
        try:
            metadata = dict(context.invocation_metadata())
            return await self._validate_bearer(metadata.get("authorization", ""))
        except ValueError as exc:
            await context.abort(grpc.StatusCode.UNAUTHENTICATED, str(exc))
            return None
        except Exception as exc:
            await context.abort(grpc.StatusCode.INTERNAL, f"get user info: {exc}")
            return None

    async def Authorize(
        self,
        request: auth_pb2.AuthorizeRequest,
        context: grpc.aio.ServicerContext[auth_pb2.AuthorizeRequest, auth_pb2.AuthorizeResponse],
    ) -> auth_pb2.AuthorizeResponse | None:
        try:
            return self._do_authorize(request.redirect_uri, request.code_challenge, request.state)
        except _RpcError as exc:
            await context.abort(exc.to_grpc_code(), exc.message)
            return None
        except Exception as exc:
            await context.abort(grpc.StatusCode.INTERNAL, f"authorize: {exc}")
            return None

    async def Token(
        self,
        request: auth_pb2.TokenRequest,
        context: grpc.aio.ServicerContext[auth_pb2.TokenRequest, auth_pb2.TokenResponse],
    ) -> auth_pb2.TokenResponse | None:
        try:
            payload = await self._do_token(
                grant_type=request.grant_type,
                code=request.code,
                redirect_uri=request.redirect_uri,
                code_verifier=request.code_verifier,
                refresh_token=request.refresh_token,
            )
            return self._token_response(payload)
        except _RpcError as exc:
            await context.abort(exc.to_grpc_code(), exc.message)
            return None
        except Exception as exc:
            await context.abort(grpc.StatusCode.INTERNAL, f"token: {exc}")
            return None

    async def Logout(
        self,
        request: auth_pb2.LogoutRequest,
        context: grpc.aio.ServicerContext[auth_pb2.LogoutRequest, auth_pb2.LogoutResponse],
    ) -> auth_pb2.LogoutResponse | None:
        try:
            return self._do_logout(request.redirect_uri, request.id_token_hint)
        except _RpcError as exc:
            await context.abort(exc.to_grpc_code(), exc.message)
            return None
        except Exception as exc:
            await context.abort(grpc.StatusCode.INTERNAL, f"logout: {exc}")
            return None


def _connect_host(ctx: RequestContext[Any, Any]) -> str:
    return ctx.request_headers.get("host") or ctx.request_headers.get("x-forwarded-host") or ctx.server_address or ""


def _connect_is_https(ctx: RequestContext[Any, Any]) -> bool:
    headers = ctx.request_headers
    if (headers.get("x-forwarded-proto") or "").lower() == "https":
        return True
    if (headers.get("x-forwarded-scheme") or "").lower() == "https":
        return True
    if "proto=https" in (headers.get("forwarded") or "").lower():
        return True
    return os.environ.get("DEV_INSECURE_COOKIES") != "1"
