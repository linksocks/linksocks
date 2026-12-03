"""Base classes and utilities for linksocks (gopy backend)."""

from __future__ import annotations

import base64
import random
import json
import logging
import threading
import time
from dataclasses import dataclass, field
from datetime import timedelta
from typing import Any, Callable, Dict, List, Optional, Tuple, Union

from linksockslib import linksocks as _gopy_linksocks


_logger = logging.getLogger(__name__)

DurationLike = Union[int, float, timedelta, str]


def _snake_to_camel(name: str) -> str:
    parts = name.split("_")
    return "".join(p.capitalize() for p in parts if p)


def _camel_to_snake(name: str) -> str:
    out: List[str] = []
    for ch in name:
        if ch.isupper() and out:
            out.append("_")
        out.append(ch.lower())
    return "".join(out)


def _to_duration(value: Optional[DurationLike]) -> Any:
    if value is None:
        return 0
    if isinstance(value, timedelta):
        return int(value.total_seconds() * _gopy_linksocks.Second())
    if isinstance(value, (int, float)):
        return int(value * _gopy_linksocks.Second())
    if isinstance(value, str):
        try:
            return int(_gopy_linksocks.ParseDuration(value))
        except Exception as exc:
            raise ValueError(f"Invalid duration string: {value}") from exc
    raise TypeError(f"Unsupported duration type: {type(value)!r}")


def _ech_config_value(value: Optional[Union[str, bytes]]) -> str:
    if value is None:
        return ""
    if isinstance(value, bytes):
        return base64.b64encode(value).decode("ascii")
    return str(value)


@dataclass
class ReverseTokenResult:
    token: str
    port: int


@dataclass
class AccessRule:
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


def _to_gopy_access_rules(rules: List[AccessRule]) -> Any:
    converted = []
    for rule in rules:
        ports = []
        for value in rule.ports:
            if isinstance(value, (tuple, list)):
                ports.append(_gopy_linksocks.PortRange(int(value[0]), int(value[1])))
            else:
                ports.append(_gopy_linksocks.SinglePort(int(value)))
        converted.append(
            _gopy_linksocks.AccessRule(
                _gopy_linksocks.go.Slice_string(list(rule.addrs)),
                _gopy_linksocks.Slice_linksocks_PortSpec(ports),
            )
        )
    return _gopy_linksocks.Slice_linksocks_AccessRule(converted)


class _SnakePassthrough:
    def __getattr__(self, name: str) -> Any:
        try:
            raw_getter = super().__getattribute__("_get_raw")
        except AttributeError:
            raw = super().__getattribute__("_raw")
        else:
            raw = raw_getter()
        return getattr(raw, _snake_to_camel(name))

    def __dir__(self) -> List[str]:
        names = set(super().__dir__())
        try:
            raw = super().__getattribute__("_raw")
            names.update(
                _camel_to_snake(attr)
                for attr in dir(raw)
                if attr and not attr.startswith("_")
            )
        except Exception:
            pass
        return sorted(names)


class _GopyBackend:
    def DefaultServerOption(self) -> Any:
        return _gopy_linksocks.DefaultServerOption()

    def DefaultClientOption(self) -> Any:
        return _gopy_linksocks.DefaultClientOption()

    def DefaultReverseTokenOptions(self) -> Any:
        return _gopy_linksocks.DefaultReverseTokenOptions()

    def AccessRules(self, rules: Any) -> Any:
        if isinstance(rules, _gopy_linksocks.Slice_linksocks_AccessRule):
            return rules
        return _to_gopy_access_rules(list(rules or []))

    def NewAccessControl(self, rules: List[AccessRule]) -> Any:
        return _gopy_linksocks.NewAccessControl(_to_gopy_access_rules(rules))

    def NewPortPool(self, ports: List[int]) -> Any:
        return _gopy_linksocks.NewPortPool(_gopy_linksocks.go.Slice_int(list(ports)))

    def NewPortPoolFromRange(self, start: int, end: int) -> Any:
        return _gopy_linksocks.NewPortPoolFromRange(int(start), int(end))

    def Strings(self, values: List[str]) -> Any:
        return _gopy_linksocks.go.Slice_string(list(values))

    def DefaultWebOption(self) -> Any:
        return _gopy_linksocks.WebOption()

    def NewWeb(self, opt: Any) -> Any:
        return _gopy_linksocks.NewWeb(opt)

    def NewLinkSocksServer(self, opt: Any) -> Any:
        return _gopy_linksocks.NewLinkSocksServer(opt)

    def NewLinkSocksClient(self, token: str, opt: Any) -> Any:
        return _gopy_linksocks.NewLinkSocksClient(token, opt)

    def NewContextWithCancel(self) -> Any:
        return _gopy_linksocks.NewContextWithCancel()

    def NewLoggerWithID(self, logger_id: str) -> Any:
        return _gopy_linksocks.NewLoggerWithID(logger_id)

    def NewLogger(self, callback: Any) -> Any:
        return _gopy_linksocks.NewLogger(callback)

    def WaitForLogEntries(self, milliseconds: int) -> list[Any]:
        return _gopy_linksocks.WaitForLogEntries(milliseconds)

    def CancelLogWaiters(self) -> None:
        return _gopy_linksocks.CancelLogWaiters()


backend = _GopyBackend()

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


_logger_registry: Dict[str, logging.Logger] = {}
_log_listeners: List[Callable[[List], None]] = []
_listener_thread: Optional[threading.Thread] = None
_listener_active: bool = False


def _start_log_listener() -> None:
    global _listener_thread, _listener_active
    if _listener_active and _listener_thread and _listener_thread.is_alive():
        return
    _listener_active = True

    def _run() -> None:
        while _listener_active:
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

    _listener_thread = threading.Thread(target=_run, name="linksocks-go-log-listener", daemon=True)
    _listener_thread.start()


def _stop_log_listener() -> None:
    global _listener_active
    _listener_active = False
    try:
        backend.CancelLogWaiters()
    except Exception:
        pass


class BufferZerologLogger:
    def __init__(self, py_logger: logging.Logger, logger_id: str):
        self.py_logger = py_logger
        self.logger_id = logger_id
        _start_log_listener()
        try:
            self.go_logger = backend.NewLoggerWithID(self.logger_id)
        except Exception:
            def log_callback(line: str) -> None:
                _emit_go_log(py_logger, line)
            self.go_logger = backend.NewLogger(log_callback)
        _logger_registry[logger_id] = py_logger

    def cleanup(self) -> None:
        if self.logger_id in _logger_registry:
            del _logger_registry[self.logger_id]


def set_log_level(level: Union[int, str]) -> None:
    if isinstance(level, str):
        level = getattr(logging, level.upper())
    _logger.setLevel(level)
