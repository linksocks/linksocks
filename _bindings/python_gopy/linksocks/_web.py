"""Web publishing provider for the gopy backend."""

from __future__ import annotations

import asyncio
import logging
import threading
from functools import partial
from typing import Callable, List, Optional, Union

from ._base import (
    _SnakePassthrough,
    _ech_config_value,
    _logger,
    _to_duration,
    BufferZerologLogger,
    DurationLike,
    backend,
)


def _wait_host_update(raw, timeout_ms: int) -> str:
    return raw.WaitHostUpdate(timeout_ms * 1_000_000)


def _dispatch_host_updates(wait_host_update, callback, stop_event, logger) -> None:
    while not stop_event.is_set():
        try:
            host = wait_host_update(1000)
        except Exception:
            if not stop_event.is_set():
                logger.exception("Web registration event stream stopped")
            return
        if not host:
            continue
        try:
            callback(host)
        except Exception:
            logger.exception("Web registration callback failed")


class Web(_SnakePassthrough):
    """Publish a local HTTP(S) backend through the LinkSocks web relay.

    ``on_registered`` receives the assigned hostname after registration and
    whenever the relay rotates it. The callback runs on a background thread.
    """

    def __init__(
        self,
        backends: List[str],
        *,
        url: str = "ws://localhost:8765",
        token: str = "",
        domain_prefix: Optional[str] = None,
        error_page: Optional[str] = None,
        insecure: bool = False,
        no_reconnect: bool = False,
        reconnect_delay: Optional[DurationLike] = None,
        ech: Optional[str] = None,
        ech_config: Optional[Union[str, bytes]] = None,
        logger: Optional[logging.Logger] = None,
        on_registered: Optional[Callable[[str], None]] = None,
    ) -> None:
        if not backends:
            raise ValueError("at least one backend is required")
        if on_registered is not None and not callable(on_registered):
            raise TypeError("on_registered must be callable")
        if logger is None:
            logger = _logger
        self._callback_stop = threading.Event()
        self._close_lock = threading.Lock()
        self._close_done = threading.Event()
        self._close_started = False
        self._callback_thread: Optional[threading.Thread] = None
        self._managed_logger = BufferZerologLogger(logger, f"web_{id(self)}")
        opt = backend.DefaultWebOption()
        opt.URL = url
        opt.Token = token
        opt.HostPrefix = domain_prefix or ""
        opt.ErrorPage = error_page or ""
        opt.Backends = backend.Strings(list(backends))
        opt.Insecure = bool(insecure)
        opt.NoReconnect = bool(no_reconnect)
        opt.ReconnectDelay = _to_duration(reconnect_delay)
        opt.ECH = ech or ""
        opt.ECHConfig = _ech_config_value(ech_config)
        opt.LoggerID = self._managed_logger.logger_id
        opt.NotifyHostUpdates = on_registered is not None
        self._raw = backend.NewWeb(opt)
        self._host = ""
        if on_registered is not None:
            waiter = partial(_wait_host_update, self._raw)
            self._callback_thread = threading.Thread(
                target=_dispatch_host_updates,
                args=(waiter, on_registered, self._callback_stop, self.log),
                name=f"linksocks-web-callback-{id(self)}",
                daemon=True,
            )
            self._callback_thread.start()

    @property
    def log(self) -> logging.Logger:
        return self._managed_logger.py_logger

    def _get_optional(self, name: str):
        try:
            return object.__getattribute__(self, name)
        except AttributeError:
            return None

    def _get_raw(self):
        close_lock = self._get_optional("_close_lock")
        if close_lock is None:
            raise RuntimeError("web provider is closed")
        with close_lock:
            raw = self._get_optional("_raw")
            if raw is None:
                raise RuntimeError("web provider is closed")
            return raw

    @property
    def host(self) -> str:
        try:
            raw = self._get_raw()
        except RuntimeError:
            return self._host
        try:
            self._host = raw.Host()
        except Exception:
            with self._close_lock:
                if self._raw is None:
                    return self._host
            raise
        return self._host

    def wait_ready(self, timeout: Optional[DurationLike] = None) -> str:
        raw = self._get_raw()
        try:
            host = raw.WaitRegistered(_to_duration(timeout))
        except Exception:
            with self._close_lock:
                if self._raw is None:
                    raise RuntimeError("web provider is closed")
            raise
        self._host = host
        return self._host

    async def async_wait_ready(self, timeout: Optional[DurationLike] = None) -> str:
        try:
            return await asyncio.to_thread(self.wait_ready, timeout)
        except asyncio.CancelledError:
            await asyncio.shield(asyncio.to_thread(self.close))
            raise

    def close(self) -> None:
        close_lock = self._get_optional("_close_lock")
        if close_lock is None:
            return
        with close_lock:
            if self._get_optional("_close_started"):
                owner = False
                raw = None
            else:
                object.__setattr__(self, "_close_started", True)
                owner = True
                raw = self._get_optional("_raw")
                object.__setattr__(self, "_raw", None)
        if not owner:
            callback_thread = self._get_optional("_callback_thread")
            close_done = self._get_optional("_close_done")
            if threading.current_thread() is not callback_thread and close_done is not None:
                close_done.wait()
            return

        stop_event = self._get_optional("_callback_stop")
        if stop_event is not None:
            stop_event.set()
        try:
            if raw is not None:
                raw.Close()
        finally:
            try:
                thread = self._get_optional("_callback_thread")
                if thread is not None and thread is not threading.current_thread() and thread.is_alive():
                    thread.join(timeout=1)
            finally:
                managed_logger = self._get_optional("_managed_logger")
                if managed_logger is not None:
                    try:
                        managed_logger.cleanup()
                    except Exception:
                        pass
                close_done = self._get_optional("_close_done")
                if close_done is not None:
                    close_done.set()
    async def async_close(self) -> None:
        await asyncio.to_thread(self.close)

    def __enter__(self) -> "Web":
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        self.close()

    async def __aenter__(self) -> "Web":
        await self.async_wait_ready()
        return self

    async def __aexit__(self, exc_type, exc, tb) -> None:
        await self.async_close()

    def __del__(self) -> None:
        try:
            self.close()
        except Exception:
            pass
