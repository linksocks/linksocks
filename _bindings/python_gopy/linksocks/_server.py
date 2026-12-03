"""WebSocket SOCKS5 proxy server implementation (gopy backend)."""

from __future__ import annotations

import asyncio
import logging
import threading
from typing import Any, List, Optional

from ._base import (
    _SnakePassthrough,
    _to_duration,
    _access_rules,
    _logger,
    BufferZerologLogger,
    ReverseTokenResult,
    ReverseTokenOptions,
    AccessControl,
    AccessRule,
    PortPool,
    DurationLike,
    backend,
)


def _rules_to_gopy(rules: Any) -> Any:
    return backend.AccessRules(_access_rules(rules))


class Server(_SnakePassthrough):
    def __init__(
        self,
        *,
        logger: Optional[logging.Logger] = None,
        ws_host: Optional[str] = None,
        ws_port: Optional[int] = None,
        socks_host: Optional[str] = None,
        port_pool: Optional[PortPool] = None,
        socks_wait_client: Optional[bool] = None,
        buffer_size: Optional[int] = None,
        api_key: Optional[str] = None,
        api_keys: Optional[List[str]] = None,
        channel_timeout: Optional[DurationLike] = None,
        connect_timeout: Optional[DurationLike] = None,
        connector_wait_provider: Optional[DurationLike] = None,
        transport_grace: Optional[DurationLike] = None,
        ping_interval: Optional[DurationLike] = None,
        fast_open: Optional[bool] = None,
        upstream_proxy: Optional[str] = None,
        upstream_proxy_type: Optional[str] = None,
        upstream_username: Optional[str] = None,
        upstream_password: Optional[str] = None,
        direct_enable: Optional[bool] = None,
        direct_rendezvous_udp: Optional[bool] = None,
        direct_rendezvous_host: Optional[str] = None,
        direct_rendezvous_port: Optional[int] = None,
        entry_access_control: Optional[Union[List[AccessRule], AccessControl]] = None,
        dial_access_control: Optional[Union[List[AccessRule], AccessControl]] = None,
    ) -> None:
        self._state_lock = threading.Lock()
        self._closed = False
        opt = backend.DefaultServerOption()
        if logger is None:
            logger = _logger
        self._managed_logger = BufferZerologLogger(logger, f"server_{id(self)}")
        opt.WithLogger(self._managed_logger.go_logger)
        if ws_host is not None:
            opt.WithWSHost(ws_host)
        if ws_port is not None:
            opt.WithWSPort(ws_port)
        if socks_host is not None:
            opt.WithSocksHost(socks_host)
        if port_pool is not None:
            opt.WithPortPool(backend.NewPortPool(list(port_pool.ports)))
        if socks_wait_client is not None:
            opt.WithSocksWaitClient(bool(socks_wait_client))
        if buffer_size is not None:
            opt.WithBufferSize(int(buffer_size))
        if api_key is not None:
            opt.WithAPI(api_key)
        if api_keys is not None:
            opt.WithAPIKeys(backend.Strings(list(api_keys)))
        if channel_timeout is not None:
            opt.WithChannelTimeout(_to_duration(channel_timeout))
        if connect_timeout is not None:
            opt.WithConnectTimeout(_to_duration(connect_timeout))
        if connector_wait_provider is not None:
            opt.WithConnectorWait(_to_duration(connector_wait_provider))
        if transport_grace is not None:
            opt.WithTransportGrace(_to_duration(transport_grace))
        if ping_interval is not None:
            opt.WithPingInterval(_to_duration(ping_interval))
        if fast_open is not None:
            opt.WithFastOpen(bool(fast_open))
        if upstream_proxy is not None:
            opt.WithUpstreamProxy(upstream_proxy)
        if upstream_proxy_type is not None:
            opt.WithUpstreamProxyType(upstream_proxy_type)
        if upstream_username or upstream_password:
            opt.WithUpstreamAuth(upstream_username or "", upstream_password or "")
        if direct_enable is not None:
            opt.WithDirectEnable(bool(direct_enable))
        if direct_rendezvous_udp is not None:
            opt.WithDirectRendezvousUDP(bool(direct_rendezvous_udp))
        if direct_rendezvous_host is not None:
            opt.WithDirectRendezvousHost(direct_rendezvous_host)
        if direct_rendezvous_port is not None:
            opt.WithDirectRendezvousPort(int(direct_rendezvous_port))
        if entry_access_control is not None:
            opt.WithEntryAccessControl(_rules_to_gopy(entry_access_control))
        if dial_access_control is not None:
            opt.WithDialAccessControl(_rules_to_gopy(dial_access_control))

        self._raw = backend.NewLinkSocksServer(opt)
        self._ctx = None

    @property
    def log(self) -> logging.Logger:
        return self._managed_logger.py_logger

    def _get_raw(self):
        state_lock = object.__getattribute__(self, "_state_lock")
        with state_lock:
            raw = object.__getattribute__(self, "_raw")
            if raw is None:
                raise RuntimeError("server is closed")
            return raw

    def add_forward_token(self, token: Optional[str] = None) -> str:
        return self._get_raw().AddForwardToken(token or "")

    async def async_add_forward_token(self, token: Optional[str] = None) -> str:
        return await asyncio.to_thread(self.add_forward_token, token)

    def add_forward_token_with_rules(
        self,
        token: Optional[str] = None,
        rules: Optional[Union[List[AccessRule], AccessControl]] = None,
    ) -> str:
        return self._get_raw().AddForwardTokenWithRules(token or "", _rules_to_gopy(rules))

    async def async_add_forward_token_with_rules(
        self,
        token: Optional[str] = None,
        rules: Optional[Union[List[AccessRule], AccessControl]] = None,
    ) -> str:
        return await asyncio.to_thread(self.add_forward_token_with_rules, token, rules)

    def add_reverse_token(
        self,
        options: Optional[ReverseTokenOptions] = None,
        *,
        token: Optional[str] = None,
        port: Optional[int] = None,
        username: Optional[str] = None,
        password: Optional[str] = None,
        allow_manage_connector: Optional[bool] = None,
        rules: Optional[Union[List[AccessRule], AccessControl]] = None,
    ) -> ReverseTokenResult:
        if options is not None:
            token = options.token if token is None else token
            port = options.port if port is None else port
            username = options.username if username is None else username
            password = options.password if password is None else password
            allow_manage_connector = options.allow_manage_connector if allow_manage_connector is None else allow_manage_connector
            rules = options.rules if rules is None else rules
        opts = backend.DefaultReverseTokenOptions()
        if token:
            opts.Token = token
        if port is not None:
            opts.Port = int(port)
        if username is not None:
            opts.Username = username
        if password is not None:
            opts.Password = password
        if allow_manage_connector is not None:
            opts.AllowManageConnector = bool(allow_manage_connector)
        if rules is not None:
            opts.Rules = _rules_to_gopy(rules)
        result = self._get_raw().AddReverseToken(opts)
        return ReverseTokenResult(token=result.Token, port=result.Port)

    async def async_add_reverse_token(
        self,
        options: Optional[ReverseTokenOptions] = None,
        *,
        token: Optional[str] = None,
        port: Optional[int] = None,
        username: Optional[str] = None,
        password: Optional[str] = None,
        allow_manage_connector: Optional[bool] = None,
        rules: Optional[Union[List[AccessRule], AccessControl]] = None,
    ) -> ReverseTokenResult:
        return await asyncio.to_thread(
            self.add_reverse_token,
            options,
            token=token,
            port=port,
            username=username,
            password=password,
            allow_manage_connector=allow_manage_connector,
            rules=rules,
        )

    def add_connector_token(self, connector_token: Optional[str], reverse_token: str) -> str:
        return self._get_raw().AddConnectorToken(connector_token or "", reverse_token)

    async def async_add_connector_token(self, connector_token: Optional[str], reverse_token: str) -> str:
        return await asyncio.to_thread(self.add_connector_token, connector_token, reverse_token)

    def add_connector_token_with_rules(
        self,
        connector_token: Optional[str],
        reverse_token: str,
        rules: Optional[Union[List[AccessRule], AccessControl]] = None,
    ) -> str:
        return self._get_raw().AddConnectorTokenWithRules(
            connector_token or "", reverse_token, _rules_to_gopy(rules)
        )

    async def async_add_connector_token_with_rules(
        self,
        connector_token: Optional[str],
        reverse_token: str,
        rules: Optional[Union[List[AccessRule], AccessControl]] = None,
    ) -> str:
        return await asyncio.to_thread(
            self.add_connector_token_with_rules,
            connector_token,
            reverse_token,
            rules,
        )

    def remove_token(self, token: str) -> bool:
        return self._get_raw().RemoveToken(token)

    async def async_remove_token(self, token: str) -> bool:
        return await asyncio.to_thread(self.remove_token, token)

    def get_connector_wait_count(self, token: str) -> int:
        return int(self._get_raw().GetConnectorWaitCount(token))

    def get_client_count(self) -> int:
        return int(self._get_raw().GetClientCount())

    def has_clients(self) -> bool:
        return bool(self._get_raw().HasClients())

    def get_token_client_count(self, token: str) -> int:
        return int(self._get_raw().GetTokenClientCount(token))

    def wait_ready(self, timeout: Optional[DurationLike] = None) -> None:
        timeout_ns = _to_duration(timeout)
        with self._state_lock:
            raw = self._raw
            if raw is None:
                raise RuntimeError("server is closed")
            ctx = self._ctx
            if ctx is None:
                ctx = backend.NewContextWithCancel()
                self._ctx = ctx
        raw.WaitReady(ctx=ctx.Context(), timeout=timeout_ns)

    async def async_wait_ready(self, timeout: Optional[DurationLike] = None) -> None:
        try:
            await asyncio.to_thread(self.wait_ready, timeout)
        except asyncio.CancelledError:
            await asyncio.shield(asyncio.to_thread(self.close))
            raise

    def close(self) -> None:
        try:
            state_lock = object.__getattribute__(self, "_state_lock")
        except AttributeError:
            return
        with state_lock:
            try:
                closed = object.__getattribute__(self, "_closed")
            except AttributeError:
                closed = False
            if closed:
                return
            object.__setattr__(self, "_closed", True)
            try:
                ctx = object.__getattribute__(self, "_ctx")
            except AttributeError:
                ctx = None
            object.__setattr__(self, "_ctx", None)
            try:
                raw = object.__getattribute__(self, "_raw")
            except AttributeError:
                raw = None
            object.__setattr__(self, "_raw", None)
        if ctx is not None:
            ctx.Cancel()
        try:
            if raw is not None:
                raw.Close()
        finally:
            try:
                managed_logger = object.__getattribute__(self, "_managed_logger")
            except AttributeError:
                managed_logger = None
            if managed_logger is not None:
                managed_logger.cleanup()
    async def async_close(self) -> None:
        await asyncio.to_thread(self.close)

    def __enter__(self) -> "Server":
        self.wait_ready()
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        self.close()

    async def __aenter__(self) -> "Server":
        await self.async_wait_ready()
        return self

    async def __aexit__(self, exc_type, exc, tb) -> None:
        await self.async_close()

    def __del__(self):
        try:
            self.close()
        except Exception:
            pass
