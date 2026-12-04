"""Base classes and utilities for linksocks.

This module contains shared functionality used by Server and Client classes.
"""

from __future__ import annotations

import json
import random
import base64
import logging
import threading
import time
from dataclasses import dataclass, field
from datetime import timedelta
from typing import Any, Callable, Dict, List, Optional, Tuple, Union

_BACKEND: str

from linksocks_ffi import cancel_log_waiters as _ffi_cancel_log_waiters
from linksocks_ffi import parse_duration as _ffi_parse_duration
from linksocks_ffi import seconds as _ffi_seconds
from linksocks_ffi import wait_for_log_entries as _ffi_wait_for_log_entries

_BACKEND = "ffi"

_logger = logging.getLogger(__name__)

# Type aliases
DurationLike = Union[int, float, timedelta, str]


def _snake_to_camel(name: str) -> str:
    """Convert snake_case to CamelCase."""
    parts = name.split("_")
    return "".join(p.capitalize() for p in parts if p)


def _camel_to_snake(name: str) -> str:
    """Convert CamelCase to snake_case."""
    out: List[str] = []
    for ch in name:
        if ch.isupper() and out:
            out.append("_")
        out.append(ch.lower())
    return "".join(out)


def _to_duration(value: Optional[DurationLike]) -> Any:
    """Convert seconds/str/timedelta to Go time.Duration via bindings.
    
    - None -> 0
    - int/float -> seconds (supports fractions)
    - timedelta -> total seconds
    - str -> parsed by Go (e.g., "1.5s", "300ms")
    
    Returns an int since Go's time.Duration is int64.
    """
    if value is None:
        return 0
    if isinstance(value, timedelta):
        seconds = value.total_seconds()
        return int(seconds * int(_ffi_seconds()))
    if isinstance(value, (int, float)):
        return int(value * int(_ffi_seconds()))
    if isinstance(value, str):
        try:
            return int(_ffi_parse_duration(value))
        except Exception as exc:
            raise ValueError(f"Invalid duration string: {value}") from exc
    raise TypeError(f"Unsupported duration type: {type(value)!r}")


class _NoopLogger:
    def __call__(self, *args: Any, **kwargs: Any) -> None:
        return None


class _DummyManagedLogger:
    def __init__(self, py_logger: logging.Logger, logger_id: str):
        self.py_logger = py_logger
        self.logger_id = logger_id
        self.go_logger = _NoopLogger()

    def cleanup(self) -> None:
        return None


def _json_key(snake: str) -> str:
    return snake


@dataclass
class AccessRule:
    """Single access control rule pairing address ranges with port ranges.

    All addresses in ``addrs`` are OR-ed together; the address must match AND
    one of the ``ports`` must match for the rule to allow a destination.
    Ports accept single numbers (e.g. ``22``) or inclusive ``(start, end)``
    ranges (e.g. ``(90, 150)``).

    Typical usage: ``entry_access_control=[AccessRule(addrs=[...], ports=[22, (90, 150)])]``
    """
    addrs: List[str] = field(default_factory=list)
    ports: List[Union[int, Tuple[int, int], List[int]]] = field(default_factory=list)

@dataclass
class ReverseTokenOptions:
    token: Optional[str] = None
    port: Optional[int] = None
    username: Optional[str] = None
    password: Optional[str] = None
    allow_manage_connector: Optional[bool] = None
    rules: Optional[Union[List[AccessRule], "AccessControl"]] = None


@dataclass(frozen=True)
class PortPool:
    """Thread-safe port allocator matching the Go PortPool API."""

    ports: Tuple[int, ...]
    _used_ports: set[int] = field(default_factory=set, init=False, repr=False, compare=False)
    _lock: Any = field(default_factory=threading.Lock, init=False, repr=False, compare=False)

    def __init__(self, ports: List[int]):
        values = tuple(int(port) for port in ports)
        if any(port < 1 or port > 65535 for port in values):
            raise ValueError("port pool entries must be between 1 and 65535")
        if len(set(values)) != len(values):
            raise ValueError("port pool entries must be unique")
        object.__setattr__(self, "ports", values)
        object.__setattr__(self, "_used_ports", set())
        object.__setattr__(self, "_lock", threading.Lock())

    @classmethod
    def from_range(cls, start: int, end: int) -> "PortPool":
        if start < 1 or end > 65535 or end < start:
            raise ValueError("invalid port pool range")
        return cls(list(range(start, end + 1)))

    def get(self, requested_port: int = 0) -> int:
        requested_port = int(requested_port)
        if requested_port < 0 or requested_port > 65535:
            return 0
        with self._lock:
            if requested_port:
                if requested_port in self._used_ports:
                    return 0
                self._used_ports.add(requested_port)
                return requested_port
            if not self.ports:
                return 0
            start = random.randrange(len(self.ports))
            for offset in range(len(self.ports)):
                port = self.ports[(start + offset) % len(self.ports)]
                if port not in self._used_ports:
                    self._used_ports.add(port)
                    return port
            return 0

    def put(self, port: int) -> None:
        with self._lock:
            self._used_ports.discard(int(port))



def _access_rules_to_dicts(rules: List[AccessRule]) -> List[Dict[str, Any]]:
    """Serialize AccessRule objects to the JSON shape the Go shim expects."""
    out: List[Dict[str, Any]] = []
    for rule in rules:
        ports: List[Any] = []
        for p in rule.ports:
            if isinstance(p, (tuple, list)):
                ports.append([int(p[0]), int(p[1])])
            else:
                ports.append(int(p))
        out.append({"addrs": list(rule.addrs), "ports": ports})
    return out


class _FFIReverseTokenOptions:
    def __init__(self) -> None:
        self.Token = ""
        self.Port: Optional[int] = None
        self.Username = ""
        self.Password = ""
        self.AllowManageConnector: Optional[bool] = None
        self.Rules: Optional[List[AccessRule]] = None


class _FFIServerOption:
    def __init__(self) -> None:
        self._cfg: Dict[str, Any] = {}

    def WithLogger(self, logger: Any) -> None:
        logger_id: Optional[str] = None
        if isinstance(logger, str):
            logger_id = logger
        else:
            logger_id = getattr(logger, "logger_id", None)
        if logger_id:
            self._cfg[_json_key("logger_id")] = str(logger_id)

    def WithWSHost(self, v: str) -> None:
        self._cfg[_json_key("ws_host")] = v

    def WithWSPort(self, v: int) -> None:
        self._cfg[_json_key("ws_port")] = int(v)

    def WithSocksHost(self, v: str) -> None:
        self._cfg[_json_key("socks_host")] = v

    def WithSocksWaitClient(self, v: bool) -> None:
        self._cfg[_json_key("socks_wait_client")] = bool(v)

    def WithPortPool(self, value: Optional[PortPool]) -> None:
        if value is not None:
            self._cfg[_json_key("port_pool")] = list(value.ports)

    def WithBufferSize(self, v: int) -> None:
        self._cfg[_json_key("buffer_size")] = int(v)

    def WithAPI(self, v: str) -> None:
        self._cfg[_json_key("api_key")] = v

    def WithAPIKeys(self, keys: List[str]) -> None:
        self._cfg[_json_key("api_keys")] = list(keys or [])

    def WithChannelTimeout(self, v: int) -> None:
        self._cfg[_json_key("channel_timeout_ns")] = int(v)

    def WithConnectTimeout(self, v: int) -> None:
        self._cfg[_json_key("connect_timeout_ns")] = int(v)

    def WithTransportGrace(self, v: int) -> None:
        self._cfg[_json_key("transport_grace_ns")] = int(v)


    def WithConnectorWait(self, v: int) -> None:
        self._cfg[_json_key("connector_wait_ns")] = int(v)

    def WithPingInterval(self, v: int) -> None:
        self._cfg[_json_key("ping_interval_ns")] = int(v)


    def WithFastOpen(self, v: bool) -> None:
        self._cfg[_json_key("fast_open")] = bool(v)

    def WithUpstreamProxy(self, v: str) -> None:
        self._cfg[_json_key("upstream_proxy")] = v

    def WithUpstreamProxyType(self, v: str) -> None:
        self._cfg[_json_key("upstream_proxy_type")] = str(v)

    def WithDirectEnable(self, v: bool) -> None:
        self._cfg[_json_key("direct_enable")] = bool(v)

    def WithDirectRendezvousUDP(self, v: bool) -> None:
        self._cfg[_json_key("direct_rendezvous_udp")] = bool(v)

    def WithDirectRendezvousHost(self, v: str) -> None:
        self._cfg[_json_key("direct_rendezvous_host")] = v

    def WithDirectRendezvousPort(self, v: int) -> None:
        self._cfg[_json_key("direct_rendezvous_port")] = int(v)


    def WithUpstreamAuth(self, username: str, password: str) -> None:
        self._cfg[_json_key("upstream_username")] = username
        self._cfg[_json_key("upstream_password")] = password

    def WithEntryAccessControl(self, rules: List[AccessRule]) -> None:
        self._cfg[_json_key("entry_access_control")] = _access_rules_to_dicts(rules)

    def WithDialAccessControl(self, rules: List[AccessRule]) -> None:
        self._cfg[_json_key("dial_access_control")] = _access_rules_to_dicts(rules)

    def to_cfg(self) -> Dict[str, Any]:
        return dict(self._cfg)


class _FFIClientOption:
    def __init__(self) -> None:
        self._cfg: Dict[str, Any] = {}

    def WithLogger(self, logger: Any) -> None:
        logger_id: Optional[str] = None
        if isinstance(logger, str):
            logger_id = logger
        else:
            logger_id = getattr(logger, "logger_id", None)
        if logger_id:
            self._cfg[_json_key("logger_id")] = str(logger_id)

    def WithWSURL(self, v: str) -> None:
        self._cfg[_json_key("ws_url")] = v

    def WithReverse(self, v: bool) -> None:
        self._cfg[_json_key("reverse")] = bool(v)

    def WithSocksHost(self, v: str) -> None:
        self._cfg[_json_key("socks_host")] = v

    def WithSocksPort(self, v: int) -> None:
        self._cfg[_json_key("socks_port")] = int(v)

    def WithSocksUsername(self, v: str) -> None:
        self._cfg[_json_key("socks_username")] = v

    def WithSocksPassword(self, v: str) -> None:
        self._cfg[_json_key("socks_password")] = v

    def WithSocksWaitServer(self, v: bool) -> None:
        self._cfg[_json_key("socks_wait_server")] = bool(v)

    def WithReconnect(self, v: bool) -> None:
        self._cfg[_json_key("reconnect")] = bool(v)

    def WithRetryAuthFailure(self, v: bool) -> None:
        self._cfg[_json_key("retry_auth_failure")] = bool(v)


    def WithReconnectDelay(self, v: int) -> None:
        self._cfg[_json_key("reconnect_delay_ns")] = int(v)

    def WithBufferSize(self, v: int) -> None:
        self._cfg[_json_key("buffer_size")] = int(v)

    def WithChannelTimeout(self, v: int) -> None:
        self._cfg[_json_key("channel_timeout_ns")] = int(v)

    def WithConnectTimeout(self, v: int) -> None:
        self._cfg[_json_key("connect_timeout_ns")] = int(v)
    def WithTransportGrace(self, v: int) -> None:
        self._cfg[_json_key("transport_grace_ns")] = int(v)

    def WithChannelCleanupDelay(self, v: int) -> None:
        self._cfg[_json_key("channel_cleanup_delay_ns")] = int(v)


    def WithThreads(self, v: int) -> None:
        self._cfg[_json_key("threads")] = int(v)

    def WithFastOpen(self, v: bool) -> None:
        self._cfg[_json_key("fast_open")] = bool(v)

    def WithUpstreamProxy(self, v: str) -> None:
        self._cfg[_json_key("upstream_proxy")] = v

    def WithUpstreamProxyType(self, v: str) -> None:
        self._cfg[_json_key("upstream_proxy_type")] = str(v)


    def WithUpstreamAuth(self, username: str, password: str) -> None:
        self._cfg[_json_key("upstream_username")] = username
        self._cfg[_json_key("upstream_password")] = password

    def WithNoEnvProxy(self, v: bool) -> None:
        self._cfg[_json_key("no_env_proxy")] = bool(v)

    def WithProtocolVersion(self, v: str) -> None:
        self._cfg[_json_key("protocol_version")] = str(v)

    def WithECH(self, v: str) -> None:
        self._cfg[_json_key("ech")] = str(v)

    def WithECHConfig(self, v: Union[str, bytes]) -> None:
        self._cfg[_json_key("ech_config")] = (
            base64.b64encode(v).decode("ascii") if isinstance(v, bytes) else str(v)
        )

    def WithConnectorTokenSecret(self, v: str) -> None:
        self._cfg[_json_key("connector_token_secret")] = v

    def WithStunTimeout(self, v: int) -> None:
        self._cfg[_json_key("stun_timeout_ns")] = int(v)

    def WithDirectProbeBackoffBase(self, v: int) -> None:
        self._cfg[_json_key("direct_probe_backoff_base_ns")] = int(v)

    def WithDirectQUICHandshakeTimeout(self, v: int) -> None:
        self._cfg[_json_key("direct_quic_handshake_timeout_ns")] = int(v)


    def WithDirectMode(self, v: str) -> None:
        self._cfg[_json_key("direct_mode")] = str(v)

    def WithDirectDiscovery(self, v: str) -> None:
        self._cfg[_json_key("direct_discovery")] = str(v)

    def WithStunServers(self, v: List[str]) -> None:
        self._cfg[_json_key("stun_servers")] = list(v)

    def WithDirectOnlyAction(self, v: str) -> None:
        self._cfg[_json_key("direct_only_action")] = str(v)

    def WithDirectHostCandidatesMode(self, v: str) -> None:
        self._cfg[_json_key("direct_host_candidates")] = str(v)

    def WithDirectUPnP(self, v: bool) -> None:
        self._cfg[_json_key("direct_upnp")] = bool(v)

    def WithDirectUPnPLease(self, v: int) -> None:
        self._cfg[_json_key("direct_upnp_lease_ns")] = int(v)

    def WithDirectUPnPKeep(self, v: bool) -> None:
        self._cfg[_json_key("direct_upnp_keep")] = bool(v)

    def WithDirectUPnPExtPort(self, v: int) -> None:
        self._cfg[_json_key("direct_upnp_external_port")] = int(v)


    def WithEntryAccessControl(self, rules: List[AccessRule]) -> None:
        self._cfg[_json_key("entry_access_control")] = _access_rules_to_dicts(rules)

    def WithDialAccessControl(self, rules: List[AccessRule]) -> None:
        self._cfg[_json_key("dial_access_control")] = _access_rules_to_dicts(rules)

    def to_cfg(self) -> Dict[str, Any]:
        return dict(self._cfg)


class _FFIRawServer:
    def __init__(self, cfg: Dict[str, Any]):
        from linksocks_ffi import Server as FFIServer

        self._srv = FFIServer(cfg)

    def WaitReady(self, *, ctx: Any = None, timeout: int = 0) -> None:
        self._srv.wait_ready(int(timeout))

    def Close(self) -> None:
        self._srv.close()

    def AddForwardToken(self, token: str = "") -> str:
        return self._srv.add_forward_token(token or "")

    def AddReverseToken(self, opts: Any) -> Any:
        payload: Dict[str, Any] = {}
        token = getattr(opts, "Token", "")
        if token:
            payload["token"] = token
        port = getattr(opts, "Port", None)
        if port is not None:
            payload["port"] = int(port)
        username = getattr(opts, "Username", "")
        if username:
            payload["username"] = username
        password = getattr(opts, "Password", "")
        if password:
            payload["password"] = password
        allow = getattr(opts, "AllowManageConnector", None)
        if allow is not None:
            payload["allow_manage_connector"] = bool(allow)
        rules = getattr(opts, "Rules", None)
        if rules is not None:
            payload["rules"] = _access_rules_to_dicts(rules)
        return self._srv.add_reverse_token(payload)

    def RemoveToken(self, token: str) -> bool:
        return bool(self._srv.remove_token(token))

    def AddConnectorToken(self, connector: str, reverse_token: str) -> str:
        return self._srv.add_connector_token(connector, reverse_token)

    def AddForwardTokenWithRules(self, token: str, rules: List[AccessRule]) -> str:
        return self._srv.add_forward_token_with_rules(token, _access_rules_to_dicts(rules))

    def AddConnectorTokenWithRules(self, connector: str, reverse_token: str, rules: List[AccessRule]) -> str:
        return self._srv.add_connector_token_with_rules(connector, reverse_token, _access_rules_to_dicts(rules))

    def GetConnectorWaitCount(self, token: str) -> int:
        return self._srv.connector_wait_count(token)

    def GetClientCount(self) -> int:
        return self._srv.client_count()

    def HasClients(self) -> bool:
        return self._srv.has_clients()

    def GetTokenClientCount(self, token: str) -> int:
        return self._srv.token_client_count(token)


class _FFIRawClient:
    def __init__(self, token: str, cfg: Dict[str, Any]):
        from linksocks_ffi import Client as FFIClient

        self._cli = FFIClient(token, cfg)

    @property
    def IsConnected(self) -> bool:
        return self._cli.is_connected()

    @property
    def SocksPort(self) -> Optional[int]:
        return self._cli.socks_port()

    def WaitReady(self, *, ctx: Any = None, timeout: int = 0) -> None:
        self._cli.wait_ready(int(timeout))

    def Close(self) -> None:
        self._cli.close()

    def AddConnector(self, token: str) -> str:
        return self._cli.add_connector(token)

    def AddConnectorSecret(self, secret: str) -> str:
        return self._cli.add_connector_secret(secret)

    def RemoveConnector(self, token: str) -> None:
        self._cli.remove_connector(token)

    def DataPath(self) -> str:
        return self._cli.data_path()

    def ChannelPath(self, channel_id: str) -> str:
        return self._cli.channel_path(channel_id)

    def GetServerToken(self) -> str:
        return self._cli.server_token()

    def GetRTT(self) -> int:
        return self._cli.rtt()

    def GetDirectRTT(self) -> int:
        return self._cli.direct_rtt()

    def GetPartnersCount(self) -> int:
        return self._cli.partners_count()

    def GetRemoteProtocolVersion(self) -> int:
        return self._cli.remote_protocol_version()


class _FFIContextWithCancel:
    def __init__(self) -> None:
        self._cancelled = False

    def Context(self) -> None:
        return None

    def Cancel(self) -> None:
        self._cancelled = True


class _FFIBackend:
    def DefaultServerOption(self) -> Any:
        return _FFIServerOption()

    def DefaultClientOption(self) -> Any:
        return _FFIClientOption()

    def DefaultReverseTokenOptions(self) -> Any:
        return _FFIReverseTokenOptions()
    def NewAccessControl(self, rules: List[AccessRule]) -> Any:
        from linksocks_ffi._lib import AccessControl as FFIAccessControl
        return FFIAccessControl(_access_rules_to_dicts(rules))


    def NewLinkSocksServer(self, opt: Any) -> Any:
        return _FFIRawServer(opt.to_cfg())

    def NewLinkSocksClient(self, token: str, opt: Any) -> Any:
        return _FFIRawClient(token, opt.to_cfg())

    def NewContextWithCancel(self) -> Any:
        return _FFIContextWithCancel()

    def NewLoggerWithID(self, _logger_id: str) -> Any:
        return str(_logger_id)

    def NewLogger(self, _cb: Any) -> Any:
        return f"logger_{id(_cb)}"

    def WaitForLogEntries(self, ms: int) -> list[Any]:
        try:
            entries = _ffi_wait_for_log_entries(int(ms))  # type: ignore[misc]
            if not entries:
                return []
            out: List[Any] = []
            for entry in entries:
                if isinstance(entry, dict):
                    out.append({
                        "LoggerID": entry.get("LoggerID") or entry.get("logger_id") or "",
                        "Message": entry.get("Message") or entry.get("message") or "",
                        "Time": entry.get("Time") or entry.get("time") or 0,
                    })
            return out
        except Exception:
            time.sleep(max(int(ms), 1) / 1000.0)
            return []
    def CancelLogWaiters(self) -> None:
        try:
            _ffi_cancel_log_waiters()
        except Exception:
            pass

    def ParseDuration(self, value: str) -> int:
        return int(_ffi_parse_duration(value))  # type: ignore[misc]


backend = _FFIBackend()

def _clone_access_rule(rule: AccessRule) -> AccessRule:
    ports = [tuple(value) if isinstance(value, (tuple, list)) else int(value) for value in rule.ports]
    return AccessRule(addrs=list(rule.addrs), ports=ports)


class AccessControl:
    """Immutable collection of destination allow rules with Go-equivalent matching."""

    def __init__(self, rules: List[AccessRule]):
        self._rules = tuple(_clone_access_rule(rule) for rule in rules)
        self._raw = backend.NewAccessControl(list(self._rules))

    @property
    def rules(self) -> Tuple[AccessRule, ...]:
        return tuple(_clone_access_rule(rule) for rule in self._rules)

    def allow(self, host: str, port: int) -> bool:
        return bool(self._raw.Allow(host, int(port)))

    @property
    def empty(self) -> bool:
        return bool(self._raw.Empty())

    def raw_rules(self) -> List[AccessRule]:
        return [_clone_access_rule(rule) for rule in self._rules]


def _access_rules(value: Optional[Union[List[AccessRule], AccessControl]]) -> List[AccessRule]:
    if value is None:
        return []
    if isinstance(value, AccessControl):
        return value.raw_rules()
    return list(value)





# Shared Go->Python log dispatcher
_def_level_map = {
    "trace": logging.DEBUG,
    "debug": logging.DEBUG,
    "info": logging.INFO,
    "warn": logging.WARNING,
    "warning": logging.WARNING,
    "error": logging.ERROR,
    "fatal": logging.CRITICAL,
    "panic": logging.CRITICAL,
}


def _emit_go_log(py_logger: logging.Logger, line: str) -> None:
    """Process a Go log line and emit it to the Python logger."""
    try:
        obj = json.loads(line)
    except Exception:
        py_logger.info(line)
        return
    level = str(obj.get("level", "")).lower()
    message = obj.get("message") or obj.get("msg") or ""
    extras: Dict[str, Any] = {}
    for k, v in obj.items():
        if k in ("level", "time", "message", "msg"):
            continue
        extras[k] = v
    py_logger.log(_def_level_map.get(level, logging.INFO), message, extra={"go": extras})


# Global registry for logger instances
_logger_registry: Dict[str, logging.Logger] = {}

# Event-driven log monitoring system
_log_listeners: List[Callable[[List], None]] = []
_listener_thread: Optional[threading.Thread] = None
_listener_active: bool = False
_listener_lock = threading.RLock()
_listener_changed = threading.Condition(_listener_lock)


def _start_log_listener_locked() -> None:
    global _listener_thread, _listener_active
    if _listener_thread is not None and _listener_thread.is_alive():
        _listener_active = True
        _listener_changed.notify_all()
        return

    def _run() -> None:
        global _listener_thread, _listener_active
        try:
            while True:
                with _listener_lock:
                    if not _listener_active:
                        _listener_thread = None
                        _listener_changed.notify_all()
                        return

                entries = backend.WaitForLogEntries(2000)
                if not entries:
                    continue

                for entry in entries:
                    try:
                        logger_id = getattr(entry, "LoggerID", None)
                        if logger_id is None and isinstance(entry, dict):
                            logger_id = entry.get("LoggerID")

                        message = getattr(entry, "Message", None)
                        if message is None and isinstance(entry, dict):
                            message = entry.get("Message")

                        if not message:
                            continue

                        py_logger = _logger_registry.get(str(logger_id)) or _logger
                        _emit_go_log(py_logger, str(message))
                    except Exception:
                        continue
        finally:
            with _listener_lock:
                if _listener_thread is threading.current_thread():
                    _listener_thread = None
                    _listener_active = False
                    _listener_changed.notify_all()

    _listener_active = True
    thread = threading.Thread(target=_run, name="linksocks-go-log-listener", daemon=True)
    _listener_thread = thread
    try:
        thread.start()
    except BaseException:
        _listener_active = False
        _listener_thread = None
        raise


def _start_log_listener() -> None:
    with _listener_lock:
        _start_log_listener_locked()


def _stop_log_listener_locked() -> Optional[threading.Thread]:
    global _listener_active
    _listener_active = False
    try:
        backend.CancelLogWaiters()
    except Exception:
        pass
    return _listener_thread


def _wait_for_log_listener_stop(thread: Optional[threading.Thread]) -> None:
    if thread is None or thread is threading.current_thread():
        return
    with _listener_changed:
        _listener_changed.wait_for(
            lambda: _listener_thread is not thread or _listener_active,
            timeout=2.5,
        )
        stopped = _listener_thread is not thread
    if stopped:
        thread.join()


def _stop_log_listener() -> None:
    with _listener_lock:
        thread = _stop_log_listener_locked()
    _wait_for_log_listener_stop(thread)


class BufferZerologLogger:
    """Buffer-based logger system for Go bindings."""

    def __init__(self, py_logger: logging.Logger, logger_id: str):
        self.py_logger = py_logger
        self.logger_id = logger_id
        with _listener_lock:
            _logger_registry[logger_id] = py_logger
            try:
                _start_log_listener_locked()
            except BaseException:
                _logger_registry.pop(logger_id, None)
                if not _logger_registry:
                    _stop_log_listener_locked()
                raise

        try:
            try:
                self.go_logger = backend.NewLoggerWithID(self.logger_id)
            except Exception:
                try:
                    def log_callback(line: str) -> None:
                        _emit_go_log(py_logger, line)

                    self.go_logger = backend.NewLogger(log_callback)
                except Exception:
                    self.go_logger = backend.NewLoggerWithID(self.logger_id)
        except BaseException:
            self.cleanup()
            raise

    def cleanup(self) -> None:
        thread = None
        with _listener_lock:
            _logger_registry.pop(self.logger_id, None)
            if not _logger_registry:
                thread = _stop_log_listener_locked()
        _wait_for_log_listener_stop(thread)


@dataclass
class ReverseTokenResult:
    """Result of adding a reverse token."""
    token: str
    port: int


class _SnakePassthrough:
    """Mixin to map snake_case attribute access to underlying CamelCase.
    
    Only used when an explicit Pythonic method/attribute is not defined.
    """

    def __getattr__(self, name: str) -> Any:
        try:
            raw_getter = super().__getattribute__("_get_raw")
        except AttributeError:
            raw = super().__getattribute__("_raw")  # type: ignore[attr-defined]
        else:
            raw = raw_getter()
        camel = _snake_to_camel(name)
        try:
            return getattr(raw, camel)
        except AttributeError:
            raise

    def __dir__(self) -> List[str]:
        # Expose snake_case versions of underlying CamelCase for IDEs
        names = set(super().__dir__())
        try:
            raw = super().__getattribute__("_raw")  # type: ignore[attr-defined]
            for attr in dir(raw):
                if not attr or attr.startswith("_"):
                    continue
                names.add(_camel_to_snake(attr))
        except Exception:
            pass
        return sorted(names)


def set_log_level(level: Union[int, str]) -> None:
    """Set the global log level for linksocks."""
    if isinstance(level, str):
        level = getattr(logging, level.upper())
    _logger.setLevel(level)