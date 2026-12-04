import logging
import queue
import threading

from linksocks import _web as web_module


class FakeLogger:
    def __init__(self, logger, name):
        self.logger_id = name
        self.py_logger = logger or logging.getLogger(name)

    def cleanup(self):
        pass


class FakeWeb:
    def __init__(self, config):
        self.config = config
        self.updates = queue.Queue()
        self.closed = False
        self.close_calls = 0
        self.close_lock = threading.Lock()
        self.close_barrier = None
        self.current_host = "registered.example"

    def wait_host_update(self, timeout_ms):
        try:
            return self.updates.get(timeout=timeout_ms / 1000)
        except queue.Empty:
            return ""

    def close(self):
        with self.close_lock:
            self.close_calls += 1
        if self.close_barrier is not None:
            try:
                self.close_barrier.wait(timeout=0.5)
            except threading.BrokenBarrierError:
                pass
        self.closed = True
        self.updates.put("")

    def host(self):
        return self.current_host

    def wait_registered(self, timeout_ms):
        return self.current_host


def test_web_on_registered_callback_receives_each_host_update(monkeypatch):
    instances = []

    def new_web(config):
        raw = FakeWeb(config)
        instances.append(raw)
        return raw

    monkeypatch.setattr(web_module, "_FFIWeb", new_web)
    monkeypatch.setattr(web_module, "BufferZerologLogger", FakeLogger)

    received = []
    callback_done = threading.Event()

    def on_registered(host):
        received.append(host)
        if len(received) == 2:
            callback_done.set()

    web = web_module.Web(["http://127.0.0.1:8080"], on_registered=on_registered)
    raw = instances[0]
    try:
        assert raw.config["notify_host_updates"] is True
        raw.updates.put("first.example")
        raw.updates.put("second.example")
        assert callback_done.wait(2)
        assert received == ["first.example", "second.example"]
    finally:
        web.close()

    assert raw.closed


def test_web_host_is_cached_after_wait_ready(monkeypatch):
    instances = []

    def new_web(config):
        raw = FakeWeb(config)
        instances.append(raw)
        return raw

    monkeypatch.setattr(web_module, "_FFIWeb", new_web)
    monkeypatch.setattr(web_module, "BufferZerologLogger", FakeLogger)

    web = web_module.Web(["http://127.0.0.1:8080"])
    try:
        assert web.wait_ready(timeout=1) == "registered.example"
    finally:
        web.close()

    assert web.host == "registered.example"


def test_web_wait_ready_reports_concurrent_close(monkeypatch):
    started = threading.Event()
    release = threading.Event()
    instances = []

    class BlockingWeb(FakeWeb):
        def wait_registered(self, timeout_ms):
            started.set()
            release.wait(timeout=2)
            if self.closed:
                raise RuntimeError("closed")
            return self.current_host

    def new_web(config):
        raw = BlockingWeb(config)
        instances.append(raw)
        return raw

    monkeypatch.setattr(web_module, "_FFIWeb", new_web)
    monkeypatch.setattr(web_module, "BufferZerologLogger", FakeLogger)

    web = web_module.Web(["http://127.0.0.1:8080"])
    errors = []

    def wait_ready():
        try:
            web.wait_ready(timeout=1)
        except Exception as exc:
            errors.append(exc)

    thread = threading.Thread(target=wait_ready)
    thread.start()
    assert started.wait(1)
    web.close()
    release.set()
    thread.join(2)

    assert not thread.is_alive()
    assert len(errors) == 1
    assert str(errors[0]) == "web provider is closed"


def test_web_close_is_safe_when_called_concurrently(monkeypatch):
    instances = []

    def new_web(config):
        raw = FakeWeb(config)
        instances.append(raw)
        return raw

    monkeypatch.setattr(web_module, "_FFIWeb", new_web)
    monkeypatch.setattr(web_module, "BufferZerologLogger", FakeLogger)

    web = web_module.Web(["http://127.0.0.1:8080"], on_registered=lambda host: None)
    raw = instances[0]
    raw.close_barrier = threading.Barrier(2)
    start = threading.Event()
    errors = []

    def close_web():
        start.wait()
        try:
            web.close()
        except Exception as exc:
            errors.append(exc)

    threads = [threading.Thread(target=close_web) for _ in range(2)]
    for thread in threads:
        thread.start()
    start.set()
    for thread in threads:
        thread.join(3)

    assert not any(thread.is_alive() for thread in threads)
    assert raw.close_calls == 1
    assert not errors
    assert raw.closed
