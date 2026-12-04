"""Web site provider for publishing a local HTTP(S) backend."""

from __future__ import annotations

import asyncio
import base64
import logging
import threading
from typing import Any, Callable, List, Optional, Union

from linksocks_ffi import Web as _FFIWeb

from ._base import (
    BufferZerologLogger,
    DurationLike,
    _logger,
    _to_duration,
)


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


class Web:
    """Publish a local HTTP(S) site through a LinkSocks.js web relay.

    The relay returns a hostname under its ``WEB_ZONE`` and forwards requests
    to ``backends``. Pass ``domain_prefix`` to publish under a fixed label of
    your own (for example ``blog`` for ``blog.<WEB_ZONE>``) when the relay
    grants the account a permanent hostname.

    Pass ``error_page`` with a path to an HTML file to replace the page
    visitors see when a request fails. The file may use ``{{status}}``,
    ``{{title}}`` and ``{{message}}`` placeholders.

    Pass ``on_registered`` to receive the assigned hostname after registration
    and whenever the relay rotates it. The callback runs on a background thread.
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
        cfg: dict[str, Any] = {
            "url": url,
            "token": token,
            "host_prefix": domain_prefix or "",
            "error_page": error_page or "",
            "backends": list(backends),
            "insecure": bool(insecure),
            "no_reconnect": bool(no_reconnect),
            "reconnect_delay_ns": _to_duration(reconnect_delay),
            "ech": ech or "",
            "ech_config": base64.b64encode(ech_config).decode("ascii") if isinstance(ech_config, bytes) else (ech_config or ""),
            "logger_id": self._managed_logger.logger_id,
            "notify_host_updates": on_registered is not None,
        }
        self._host = ""
        self._raw = _FFIWeb(cfg)
        if on_registered is not None:
            self._callback_thread = threading.Thread(
                target=_dispatch_host_updates,
                args=(self._raw.wait_host_update, on_registered, self._callback_stop, self.log),
                name=f"linksocks-web-callback-{id(self)}",
                daemon=True,
            )
            self._callback_thread.start()

    @property
    def log(self) -> logging.Logger:
        """Access the Python logger for this web provider."""
        return self._managed_logger.py_logger

    def _get_raw(self):
        with self._close_lock:
            raw = self._raw
            if raw is None:
                raise RuntimeError("web provider is closed")
            return raw

    @property
    def host(self) -> str:
        """The current remote hostname, updated when a temporary URL rotates."""
        try:
            raw = self._get_raw()
        except RuntimeError:
            return self._host
        try:
            self._host = raw.host()
        except Exception:
            with self._close_lock:
                if self._raw is None:
                    return self._host
            raise
        return self._host

    def wait_ready(self, timeout: Optional[DurationLike] = None) -> str:
        """Block until the site is registered and return its hostname."""
        timeout_ms = 0
        if timeout is not None:
            timeout_ns = _to_duration(timeout)
            if timeout_ns > 0:
                timeout_ms = (timeout_ns + 999_999) // 1_000_000
        raw = self._get_raw()
        try:
            host = raw.wait_registered(timeout_ms)
        except Exception:
            with self._close_lock:
                if self._raw is None:
                    raise RuntimeError("web provider is closed")
            raise
        self._host = host
        return self._host

    async def async_wait_ready(self, timeout: Optional[DurationLike] = None) -> str:
        """Asynchronously wait for registration and return the hostname."""
        try:
            return await asyncio.to_thread(self.wait_ready, timeout)
        except asyncio.CancelledError:
            await asyncio.shield(asyncio.to_thread(self.close))
            raise

    def close(self) -> None:
        """Stop the provider and release its relay registration."""
        close_lock = getattr(self, "_close_lock", None)
        if close_lock is None:
            return
        with close_lock:
            if self._close_started:
                owner = False
                raw = None
            else:
                self._close_started = True
                owner = True
                raw = getattr(self, "_raw", None)
                self._raw = None
        if not owner:
            if threading.current_thread() is not getattr(self, "_callback_thread", None):
                self._close_done.wait()
            return

        stop_event = getattr(self, "_callback_stop", None)
        if stop_event is not None:
            stop_event.set()
        try:
            if raw is not None:
                raw.close()
        finally:
            try:
                thread = getattr(self, "_callback_thread", None)
                if thread is not None and thread is not threading.current_thread() and thread.is_alive():
                    thread.join(timeout=1)
            finally:
                managed_logger = getattr(self, "_managed_logger", None)
                if managed_logger is not None:
                    try:
                        managed_logger.cleanup()
                    except Exception:
                        pass
                self._close_done.set()
    async def async_close(self) -> None:
        """Stop the provider asynchronously."""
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
