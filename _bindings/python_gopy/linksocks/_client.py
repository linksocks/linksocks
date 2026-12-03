"""WebSocket SOCKS5 proxy client implementation (gopy backend)."""

from __future__ import annotations

import asyncio
import base64
import logging
import threading
from typing import List, Optional, Union

from ._base import (
    _SnakePassthrough,
    _to_duration,
    _ech_config_value,
    _access_rules,
    _logger,
    BufferZerologLogger,
    AccessControl,
    AccessRule,
    DurationLike,
    backend,
)


class Client(_SnakePassthrough):
    def __init__(
        self,
        token: Optional[str] = None,
        *,
        logger: Optional[logging.Logger] = None,
        ws_url: Optional[str] = None,
        reverse: Optional[bool] = None,
        socks_host: Optional[str] = None,
        socks_port: Optional[int] = None,
        socks_username: Optional[str] = None,
        socks_password: Optional[str] = None,
        socks_wait_server: Optional[bool] = None,
        reconnect: Optional[bool] = None,
        retry_auth_failure: Optional[bool] = None,
        reconnect_delay: Optional[DurationLike] = None,
        buffer_size: Optional[int] = None,
        channel_timeout: Optional[DurationLike] = None,
        connect_timeout: Optional[DurationLike] = None,
        transport_grace: Optional[DurationLike] = None,
        channel_cleanup_delay: Optional[DurationLike] = None,
        threads: Optional[int] = None,
        fast_open: Optional[bool] = None,
        upstream_proxy: Optional[str] = None,
        upstream_proxy_type: Optional[str] = None,
        upstream_username: Optional[str] = None,
        upstream_password: Optional[str] = None,
        no_env_proxy: Optional[bool] = None,
        protocol_version: Optional[str] = None,
        ech: Optional[str] = None,
        ech_config: Optional[Union[str, bytes]] = None,
        connector_token_secret: Optional[str] = None,
        direct_mode: Optional[str] = None,
        direct_discovery: Optional[str] = None,
        direct_host_candidates: Optional[str] = None,
        stun_servers: Optional[List[str]] = None,
        stun_timeout: Optional[DurationLike] = None,
        direct_only_action: Optional[str] = None,
        direct_upnp: Optional[bool] = None,
        direct_upnp_lease: Optional[DurationLike] = None,
        direct_upnp_keep: Optional[bool] = None,
        direct_upnp_external_port: Optional[int] = None,
        direct_probe_backoff_base: Optional[DurationLike] = None,
        direct_quic_handshake_timeout: Optional[DurationLike] = None,
        entry_access_control: Optional[Union[List[AccessRule], AccessControl]] = None,
        dial_access_control: Optional[Union[List[AccessRule], AccessControl]] = None,
    ) -> None:
        self._state_lock = threading.Lock()
        self._closed = False
        opt = backend.DefaultClientOption()
        if logger is None:
            logger = _logger
        self._managed_logger = BufferZerologLogger(logger, f"client_{id(self)}")
        opt.WithLogger(self._managed_logger.go_logger)
        if ws_url is not None:
            opt.WithWSURL(ws_url)
        if reverse is not None:
            opt.WithReverse(bool(reverse))
        if socks_host is not None:
            opt.WithSocksHost(socks_host)
        if socks_port is not None:
            opt.WithSocksPort(int(socks_port))
        if socks_username is not None:
            opt.WithSocksUsername(socks_username)
        if socks_password is not None:
            opt.WithSocksPassword(socks_password)
        if socks_wait_server is not None:
            opt.WithSocksWaitServer(bool(socks_wait_server))
        if reconnect is not None:
            opt.WithReconnect(bool(reconnect))
        if retry_auth_failure is not None:
            opt.WithRetryAuthFailure(bool(retry_auth_failure))
        if reconnect_delay is not None:
            opt.WithReconnectDelay(_to_duration(reconnect_delay))
        if buffer_size is not None:
            opt.WithBufferSize(int(buffer_size))
        if channel_timeout is not None:
            opt.WithChannelTimeout(_to_duration(channel_timeout))
        if connect_timeout is not None:
            opt.WithConnectTimeout(_to_duration(connect_timeout))
        if transport_grace is not None:
            opt.WithTransportGrace(_to_duration(transport_grace))
        if channel_cleanup_delay is not None:
            opt.WithChannelCleanupDelay(_to_duration(channel_cleanup_delay))
        if threads is not None:
            opt.WithThreads(int(threads))
        if fast_open is not None:
            opt.WithFastOpen(bool(fast_open))
        if upstream_proxy is not None:
            opt.WithUpstreamProxy(upstream_proxy)
        if upstream_proxy_type is not None:
            opt.WithUpstreamProxyType(upstream_proxy_type)
        if upstream_username or upstream_password:
            opt.WithUpstreamAuth(upstream_username or "", upstream_password or "")
        if no_env_proxy is not None:
            opt.WithNoEnvProxy(bool(no_env_proxy))
        if protocol_version is not None:
            opt.WithProtocolVersion(str(protocol_version))
        if ech is not None:
            opt.WithECH(ech)
        if ech_config is not None:
            opt.WithECHConfig(base64.b64encode(ech_config).decode("ascii") if isinstance(ech_config, bytes) else str(ech_config))
        if connector_token_secret is not None:
            opt.WithConnectorTokenSecret(connector_token_secret)
        if direct_mode is not None:
            opt.WithDirectMode(direct_mode)
        if direct_discovery is not None:
            opt.WithDirectDiscovery(direct_discovery)
        if direct_host_candidates is not None:
            opt.WithDirectHostCandidatesMode(direct_host_candidates)
        if stun_servers is not None:
            opt.WithStunServers(backend.Strings(list(stun_servers)))
        if stun_timeout is not None:
            opt.WithStunTimeout(_to_duration(stun_timeout))
        if direct_only_action is not None:
            opt.WithDirectOnlyAction(direct_only_action)
        if direct_upnp is not None:
            opt.WithDirectUPnP(bool(direct_upnp))
        if direct_upnp_lease is not None:
            opt.WithDirectUPnPLease(_to_duration(direct_upnp_lease))
        if direct_upnp_keep is not None:
            opt.WithDirectUPnPKeep(bool(direct_upnp_keep))
        if direct_upnp_external_port is not None:
            opt.WithDirectUPnPExtPort(int(direct_upnp_external_port))
        if direct_probe_backoff_base is not None:
            opt.WithDirectProbeBackoffBase(_to_duration(direct_probe_backoff_base))
        if direct_quic_handshake_timeout is not None:
            opt.WithDirectQUICHandshakeTimeout(_to_duration(direct_quic_handshake_timeout))
        if entry_access_control is not None:
            opt.WithEntryAccessControl(backend.AccessRules(_access_rules(entry_access_control)))
        if dial_access_control is not None:
            opt.WithDialAccessControl(backend.AccessRules(_access_rules(dial_access_control)))

        self._raw = backend.NewLinkSocksClient(token or "", opt)
        self._ctx = None

    @property
    def log(self) -> logging.Logger:
        return self._managed_logger.py_logger

    def _get_raw(self):
        state_lock = object.__getattribute__(self, "_state_lock")
        with state_lock:
            raw = object.__getattribute__(self, "_raw")
            if raw is None:
                raise RuntimeError("client is closed")
            return raw

    def wait_ready(self, timeout: Optional[DurationLike] = None) -> None:
        timeout_ns = _to_duration(timeout)
        with self._state_lock:
            raw = self._raw
            if raw is None:
                raise RuntimeError("client is closed")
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

    def add_connector(self, connector_token: Optional[str] = None) -> str:
        return self._get_raw().AddConnector(connector_token or "")

    async def async_add_connector(self, connector_token: Optional[str] = None) -> str:
        return await asyncio.to_thread(self.add_connector, connector_token)

    def add_connector_secret(self, secret: Optional[str] = None) -> str:
        return self._get_raw().AddConnectorSecret(secret or "")

    async def async_add_connector_secret(self, secret: Optional[str] = None) -> str:
        return await asyncio.to_thread(self.add_connector_secret, secret)

    def remove_connector(self, connector_token: str) -> None:
        return self._get_raw().RemoveConnector(connector_token)

    async def async_remove_connector(self, connector_token: str) -> None:
        await asyncio.to_thread(self.remove_connector, connector_token)


    def data_path(self) -> str:
        return self._get_raw().DataPath()

    def channel_path(self, channel_id: str) -> str:
        return self._get_raw().ChannelPath(channel_id)

    def get_server_token(self) -> str:
        return self._get_raw().GetServerToken()

    def get_rtt(self) -> int:
        return int(self._get_raw().GetRTT())

    def get_direct_rtt(self) -> int:
        return int(self._get_raw().GetDirectRTT())

    def get_partners_count(self) -> int:
        return int(self._get_raw().GetPartnersCount())

    @property
    def is_connected(self) -> bool:
        try:
            value = self._get_raw().IsConnected
            return bool(value() if callable(value) else value)
        except Exception:
            return False

    def get_remote_protocol_version(self) -> int:
        return int(self._get_raw().GetRemoteProtocolVersion())

    @property
    def socks_port(self) -> Optional[int]:
        try:
            port = getattr(self._get_raw(), "SocksPort", None)
            port = port() if callable(port) else port
            return int(port) if port is not None and int(port) > 0 else None
        except Exception:
            return None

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
    def __enter__(self) -> "Client":
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        self.close()

    async def __aenter__(self) -> "Client":
        await self.async_wait_ready()
        return self

    async def __aexit__(self, exc_type, exc, tb) -> None:
        await self.async_close()

    def __del__(self):
        try:
            self.close()
        except Exception:
            pass
