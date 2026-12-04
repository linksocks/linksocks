import logging
import threading

from linksocks import _base


def test_log_listener_is_singleton_and_stops_after_last_logger(monkeypatch):
    _base._stop_log_listener()
    original_registry = _base._logger_registry
    cancelled = threading.Event()
    started = threading.Event()
    calls = 0
    calls_lock = threading.Lock()

    def wait_for_entries(timeout_ms):
        nonlocal calls
        with calls_lock:
            calls += 1
        started.set()
        cancelled.wait(timeout_ms / 1000)
        return []

    def cancel_waiters():
        cancelled.set()

    monkeypatch.setattr(_base, "_logger_registry", {})
    monkeypatch.setattr(_base, "_listener_thread", None)
    monkeypatch.setattr(_base, "_listener_active", False)
    monkeypatch.setattr(_base.backend, "WaitForLogEntries", wait_for_entries)
    monkeypatch.setattr(_base.backend, "CancelLogWaiters", cancel_waiters)
    monkeypatch.setattr(_base.backend, "NewLoggerWithID", lambda logger_id: object())

    loggers = []
    errors = []
    result_lock = threading.Lock()

    def create_logger(index):
        try:
            logger = _base.BufferZerologLogger(logging.getLogger(f"linksocks.test.{index}"), f"test-{index}")
            with result_lock:
                loggers.append(logger)
        except Exception as exc:
            with result_lock:
                errors.append(exc)

    try:
        threads = [threading.Thread(target=create_logger, args=(index,)) for index in range(12)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()

        assert not errors
        assert len(loggers) == len(threads)
        assert started.wait(1)

        listener = _base._listener_thread
        assert listener is not None
        assert listener.is_alive()
        assert calls == 1

        loggers[0].cleanup()
        assert listener.is_alive()

        for logger in loggers[1:]:
            logger.cleanup()

        assert not listener.is_alive()
        assert _base._listener_thread is None
        assert not _base._listener_active
        assert not _base._logger_registry
    finally:
        for logger in loggers:
            logger.cleanup()
        _base._stop_log_listener()
        monkeypatch.undo()
        if original_registry:
            _base._start_log_listener()

def test_logger_can_start_while_previous_logger_is_closing(monkeypatch):
    _base._stop_log_listener()
    original_registry = _base._logger_registry
    entered = threading.Event()
    release = threading.Event()
    cancelled = threading.Event()
    delivered = False
    loggers = []
    errors = []
    close_thread = None
    start_thread = None

    def wait_for_entries(timeout_ms):
        nonlocal delivered
        if not delivered:
            delivered = True
            return [{"LoggerID": "old-logger", "Message": "slow log"}]
        cancelled.wait(timeout_ms / 1000)
        return []

    def emit_log(logger, message):
        entered.set()
        release.wait(10)

    monkeypatch.setattr(_base, "_logger_registry", {})
    monkeypatch.setattr(_base, "_listener_thread", None)
    monkeypatch.setattr(_base, "_listener_active", False)
    monkeypatch.setattr(_base.backend, "WaitForLogEntries", wait_for_entries)
    monkeypatch.setattr(_base.backend, "CancelLogWaiters", cancelled.set)
    monkeypatch.setattr(_base.backend, "NewLoggerWithID", lambda logger_id: object())
    monkeypatch.setattr(_base, "_emit_go_log", emit_log)

    def start_logger():
        try:
            loggers.append(_base.BufferZerologLogger(logging.getLogger("new-logger"), "new-logger"))
        except Exception as exc:
            errors.append(exc)

    try:
        old_logger = _base.BufferZerologLogger(logging.getLogger("old-logger"), "old-logger")
        loggers.append(old_logger)
        assert entered.wait(1)
        close_thread = threading.Thread(target=old_logger.cleanup)
        close_thread.start()
        assert cancelled.wait(1)

        start_thread = threading.Thread(target=start_logger)
        start_thread.start()
        start_thread.join(1)
        assert not start_thread.is_alive(), "new logger was blocked by an unrelated log callback"
        assert not errors
        assert len(loggers) == 2
        assert _base._listener_active
    finally:
        release.set()
        if close_thread is not None:
            close_thread.join(6)
        if start_thread is not None:
            start_thread.join(6)
        for logger in loggers:
            logger.cleanup()
        _base._stop_log_listener()
        monkeypatch.undo()
        if original_registry:
            _base._start_log_listener()
