import asyncio
import inspect
import socket
import threading
import time
from types import SimpleNamespace

import pytest

from linksocks import AccessControl, AccessRule, Client, PortPool, ReverseTokenOptions, Server, Web
from linksocks import _client as client_module
from linksocks import _server as server_module


def _free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def test_client_optional_arguments_match_backend_contract():
    assert inspect.signature(Client).parameters["token"].default is None
    assert inspect.signature(Client.add_connector).parameters["connector_token"].default is None
    assert inspect.signature(Client.async_add_connector).parameters["connector_token"].default is None
    assert inspect.signature(Client.channel_path).parameters["channel_id"].annotation == "str"

    client = Client(ws_url="ws://127.0.0.1:1", socks_port=0, no_env_proxy=True)
    try:
        assert client._raw is not None
    finally:
        client.close()

    client = Client.__new__(Client)
    client._state_lock = threading.Lock()
    client._raw = SimpleNamespace(AddConnector=lambda token: token)
    assert client.add_connector() == ""
    assert asyncio.run(client.async_add_connector()) == ""


def _assert_wait_ready_close_race(wrapper_module, wrapper, monkeypatch):
    context_read = threading.Event()
    release_context = threading.Event()
    close_done = threading.Event()
    errors = []
    created_contexts = []

    class FakeContext:
        def Context(self):
            return object()

        def Cancel(self):
            return None

    class FakeRaw:
        def __init__(self):
            self.closed = False

        def WaitReady(self, *, ctx=None, timeout=0):
            if self.closed:
                raise RuntimeError("closed")

        def Close(self):
            self.closed = True

    def new_context():
        context = FakeContext()
        created_contexts.append(context)
        return context

    monkeypatch.setattr(wrapper_module.backend, "NewContextWithCancel", new_context)

    class BlockingWrapper(wrapper):
        def __getattribute__(self, name):
            if name == "_ctx" and threading.current_thread().name == "wait-ready":
                reads = object.__getattribute__(self, "_ctx_reads")
                object.__setattr__(self, "_ctx_reads", reads + 1)
                if reads == 0:
                    context_read.set()
                    if not release_context.wait(2):
                        raise RuntimeError("context snapshot timed out")
            return super().__getattribute__(name)

    instance = BlockingWrapper.__new__(BlockingWrapper)
    instance._ctx_reads = 0
    instance._state_lock = threading.Lock()
    instance._closed = False
    instance._ctx = FakeContext()
    instance._raw = FakeRaw()
    instance._managed_logger = SimpleNamespace(cleanup=lambda: None)

    def wait_ready():
        try:
            instance.wait_ready(timeout=1)
        except Exception as exc:
            errors.append(exc)

    def close():
        try:
            instance.close()
        finally:
            close_done.set()

    wait_thread = threading.Thread(target=wait_ready, name="wait-ready")
    wait_thread.start()
    assert context_read.wait(2)

    close_thread = threading.Thread(target=close, name="close")
    close_thread.start()
    close_done.wait(0.05)
    release_context.set()

    wait_thread.join(3)
    close_thread.join(3)

    assert not wait_thread.is_alive()
    assert not close_thread.is_alive()
    assert close_done.is_set()
    assert not any(isinstance(exc, AttributeError) for exc in errors), errors
    assert created_contexts == []


@pytest.mark.parametrize(
    "wrapper_module,wrapper",
    [(client_module, Client), (server_module, Server)],
    ids=["client", "server"],
)
def test_wait_ready_is_safe_when_close_races_context_snapshot(wrapper_module, wrapper, monkeypatch):
    _assert_wait_ready_close_race(wrapper_module, wrapper, monkeypatch)


def _assert_raw_operation_close_race(wrapper, method_name):
    raw_read = threading.Event()
    release_raw = threading.Event()
    close_done = threading.Event()
    errors = []

    class FakeContext:
        def Cancel(self):
            return None

    class FakeRaw:
        def __init__(self):
            self.closed = False

        def AddConnector(self, token):
            if self.closed:
                raise RuntimeError("closed")
            return token

        def AddForwardToken(self, token):
            if self.closed:
                raise RuntimeError("closed")
            return token

        def Close(self):
            self.closed = True

    class BlockingWrapper(wrapper):
        def _get_raw(self):
            with object.__getattribute__(self, "_state_lock"):
                raw = object.__getattribute__(self, "_raw")
                raw_read.set()
                if not release_raw.wait(2):
                    raise RuntimeError("raw snapshot timed out")
                if raw is None:
                    raise RuntimeError("closed")
                return raw
    instance = BlockingWrapper.__new__(BlockingWrapper)
    instance._state_lock = threading.Lock()
    instance._closed = False
    instance._ctx = FakeContext()
    instance._raw = FakeRaw()
    instance._managed_logger = SimpleNamespace(cleanup=lambda: None)
    def run_operation():
        try:
            getattr(instance, method_name)()
        except Exception as exc:
            errors.append(exc)

    def close():
        try:
            instance.close()
        finally:
            close_done.set()

    operation_thread = threading.Thread(target=run_operation, name="raw-operation")
    operation_thread.start()
    assert raw_read.wait(2)

    close_thread = threading.Thread(target=close, name="close")
    close_thread.start()
    close_done.wait(0.05)
    release_raw.set()

    operation_thread.join(3)
    close_thread.join(3)

    assert not operation_thread.is_alive()
    assert not close_thread.is_alive()
    assert close_done.is_set()
    assert not any(isinstance(exc, AttributeError) for exc in errors), errors


@pytest.mark.parametrize(
    "wrapper,method_name",
    [(Client, "add_connector"), (Server, "add_forward_token")],
    ids=["client", "server"],
)
def test_raw_operations_are_safe_when_close_races_raw_snapshot(wrapper, method_name):
    _assert_raw_operation_close_race(wrapper, method_name)


def test_access_control_allow_matches_go_rules():
    access = AccessControl([AccessRule(addrs=["127.0.0.1"], ports=[80, (8000, 8010)])])
    assert not access.empty
    assert access.allow("127.0.0.1", 80)
    assert access.allow("127.0.0.1", 8005)
    assert not access.allow("127.0.0.1", 443)
    assert not access.allow("127.0.0.2", 80)
    assert AccessControl([]).empty
    assert AccessControl([]).allow("192.0.2.1", 443)


def test_access_control_rules_are_snapshot_isolated():
    source = AccessRule(addrs=["192.0.2.0/24"], ports=[443])
    access = AccessControl([source])
    source.addrs[0] = "203.0.113.0/24"
    exposed = access.rules[0]
    exposed.addrs[0] = "198.51.100.0/24"
    assert access.allow("192.0.2.1", 443)
    assert not access.allow("203.0.113.1", 443)
    assert not access.allow("198.51.100.1", 443)
    assert access.raw_rules()[0].addrs == ["192.0.2.0/24"]
    assert AccessControl([AccessRule()]).allow("192.0.2.1", 443)


def test_access_control_rejects_invalid_rules():
    with pytest.raises(Exception):
        AccessControl([AccessRule(addrs=["not-an-ip"], ports=[80])])


def test_server_and_client_reject_invalid_access_rules():
    invalid = [AccessRule(addrs=["not-an-ip"], ports=[80])]
    with pytest.raises(Exception):
        Server(entry_access_control=invalid)
    with pytest.raises(Exception):
        Client("token", entry_access_control=invalid)


def test_port_pool_allocation_and_release():
    pool = PortPool.from_range(20000, 20002)
    first = pool.get()
    assert first in pool.ports
    assert pool.get(first) == 0
    remaining = {pool.get(), pool.get()}
    assert first not in remaining
    assert 0 not in remaining
    assert pool.get() == 0
    pool.put(first)
    assert pool.get(first) == first


def test_port_pool_range_validation():
    with pytest.raises(ValueError):
        PortPool.from_range(20002, 20000)


def test_is_connected_means_relay_link_not_provider_availability():
    ws_port = _free_port()
    server = Server(ws_host="127.0.0.1", ws_port=ws_port)
    client = None
    try:
        token = server.add_forward_token("connection-state")
        server.wait_ready(timeout=3)
        client = Client(
            token,
            ws_url=f"ws://127.0.0.1:{ws_port}",
            socks_port=0,
            direct_mode="relay-only",
            no_env_proxy=True,
        )
        client.wait_ready(timeout=3)
        assert client.is_connected
        assert client.get_partners_count() == 0
    finally:
        if client is not None:
            client.close()
        server.close()


def test_extended_server_and_client_sdk_options():
    ws_port = _free_port()
    socks_port = _free_port()
    rule = AccessRule(addrs=["127.0.0.1"], ports=[80, (8000, 8010)])
    server = Server(
        ws_host="127.0.0.1",
        ws_port=ws_port,
        port_pool=PortPool([socks_port]),
        socks_wait_client=True,
        api_key="primary",
        api_keys=["secondary"],
        transport_grace=2,
        ping_interval=1,
        upstream_proxy_type="http",
        direct_enable=False,
        direct_rendezvous_udp=False,
        entry_access_control=[rule],
        dial_access_control=[rule],
    )
    provider = None
    connector = None
    try:
        server.wait_ready(timeout=3)
        regular = server.add_reverse_token(ReverseTokenOptions(token="gopy-regular-provider", rules=[rule]))
        assert regular.port == socks_port
        managed = server.add_reverse_token(ReverseTokenOptions(token="gopy-managed-provider", allow_manage_connector=True))
        assert managed.port == -1
        provider = Client(
            managed.token,
            ws_url=f"ws://127.0.0.1:{ws_port}",
            reverse=True,
            direct_mode="relay-only",
            direct_discovery="stun",
            direct_host_candidates="auto",
            stun_servers=["127.0.0.1:3478"],
            stun_timeout="100ms",
            direct_only_action="exit",
            direct_upnp=False,
            direct_upnp_lease="1m",
            direct_upnp_keep=False,
            direct_upnp_external_port=0,
            direct_probe_backoff_base="100ms",
            direct_quic_handshake_timeout="1s",
            ech="off",
            retry_auth_failure=False,
            transport_grace=2,
            channel_cleanup_delay=0.1,
            upstream_proxy_type="http",
            no_env_proxy=True,
            dial_access_control=[rule],
        )
        provider.wait_ready(timeout=3)
        secret = provider.add_connector_secret("gopy-sdk-shared-secret")
        assert secret == "gopy-sdk-shared-secret"
        connector = Client(
            secret,
            ws_url=f"ws://127.0.0.1:{ws_port}",
            socks_port=0,
            connector_token_secret=secret,
            direct_mode="relay-only",
            no_env_proxy=True,
            entry_access_control=[rule],
        )
        connector.wait_ready(timeout=3)
        assert connector.is_connected
        assert connector.socks_port and connector.socks_port > 0
        provider.remove_connector(secret)
    finally:
        if connector is not None:
            connector.close()
        if provider is not None:
            provider.close()
        server.close()


def test_token_creation_errors_are_raised():
    server = Server()
    try:
        assert server.add_forward_token("duplicate-token") == "duplicate-token"
        with pytest.raises(Exception, match="already exists"):
            server.add_forward_token("duplicate-token")
        with pytest.raises(Exception, match="reverse token does not exist"):
            server.add_connector_token("missing-connector", "missing-provider")
        with pytest.raises(Exception, match="invalid port"):
            server.add_reverse_token(ReverseTokenOptions(token="invalid-port", port=70000))
        with pytest.raises(Exception, match="invalid address"):
            server.add_forward_token_with_rules(
                "invalid-rule", [AccessRule(addrs=["not-an-ip"], ports=[80])]
            )
        reverse = server.add_reverse_token(ReverseTokenOptions(token="rules-provider"))
        with pytest.raises(Exception, match="connector tokens do not support access rules"):
            server.add_connector_token_with_rules(
                "rules-connector", reverse.token, [AccessRule(addrs=["127.0.0.1"], ports=[80])]
            )
        assert server.add_connector_token_with_rules("ordinary-connector", reverse.token, []) == "ordinary-connector"
    finally:
        server.close()


def test_client_rejects_invalid_protocol_version():
    with pytest.raises(Exception, match="invalid protocol version"):
        Client("token", protocol_version="v99")


def test_web_rejects_invalid_ech_mode():
    with pytest.raises(Exception, match="invalid ech mode"):
        Web(["http://127.0.0.1:1"], url="ws://127.0.0.1:1", ech="invalid")


def test_web_async_wait_cancellation_closes_provider():
    class RawWeb:
        def __init__(self):
            self.closed = threading.Event()

        def WaitRegistered(self, timeout):
            self.closed.wait()
            return ""

        def Close(self):
            self.closed.set()

    web = Web.__new__(Web)
    web._close_lock = threading.Lock()
    web._close_done = threading.Event()
    web._close_started = False
    web._callback_stop = threading.Event()
    web._callback_thread = None
    web._raw = RawWeb()
    web._managed_logger = SimpleNamespace(cleanup=lambda: None)

    async def cancel_wait():
        task = asyncio.create_task(web.async_wait_ready())
        await asyncio.sleep(0.02)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task

    asyncio.run(cancel_wait())
    assert web._raw is None


def _open_tcp_target():
    listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    listener.bind(("127.0.0.1", 0))
    listener.listen(8)
    return listener, listener.getsockname()[1]


def _read_exact(conn, size):
    chunks = bytearray()
    while len(chunks) < size:
        data = conn.recv(size - len(chunks))
        if not data:
            raise EOFError("SOCKS proxy closed the connection")
        chunks.extend(data)
    return bytes(chunks)


def _socks_connect_code(proxy_port, target_port):
    with socket.create_connection(("127.0.0.1", proxy_port), timeout=3) as conn:
        conn.settimeout(3)
        conn.sendall(b"\x05\x01\x00")
        if _read_exact(conn, 2) != b"\x05\x00":
            raise AssertionError("SOCKS5 no-auth negotiation failed")
        request = b"\x05\x01\x00\x01\x7f\x00\x00\x01" + int(target_port).to_bytes(2, "big")
        conn.sendall(request)
        reply = _read_exact(conn, 4)
        if reply[1] != 0:
            return reply[1]
        if reply[3] == 1:
            _read_exact(conn, 6)
        elif reply[3] == 4:
            _read_exact(conn, 18)
        elif reply[3] == 3:
            length = _read_exact(conn, 1)[0]
            _read_exact(conn, length + 2)
        else:
            raise AssertionError(f"unsupported SOCKS5 reply address type: {reply[3]}")
        return 0


def test_forward_token_access_rules_are_enforced_over_python_tunnel():
    ws_port = _free_port()
    allowed, allowed_port = _open_tcp_target()
    blocked, blocked_port = _open_tcp_target()
    server = Server(ws_host="127.0.0.1", ws_port=ws_port)
    client = None
    try:
        token = server.add_forward_token_with_rules(
            "python-forward-acl",
            [AccessRule(addrs=["127.0.0.1"], ports=[allowed_port])],
        )
        server.wait_ready(timeout=3)
        client = Client(
            token,
            ws_url=f"ws://127.0.0.1:{ws_port}",
            socks_port=0,
            direct_mode="relay-only",
            no_env_proxy=True,
        )
        client.wait_ready(timeout=3)
        assert _socks_connect_code(client.socks_port, allowed_port) == 0
        assert _socks_connect_code(client.socks_port, blocked_port) == 4
    finally:
        if client is not None:
            client.close()
        server.close()
        allowed.close()
        blocked.close()


def test_client_entry_and_provider_dial_rules_are_enforced_over_python_tunnel():
    ws_port = _free_port()
    allowed, allowed_port = _open_tcp_target()
    dial_blocked, dial_blocked_port = _open_tcp_target()
    entry_blocked, entry_blocked_port = _open_tcp_target()
    server = Server(ws_host="127.0.0.1", ws_port=ws_port)
    provider = None
    connector = None
    try:
        reverse = server.add_reverse_token(ReverseTokenOptions(token="python-ac-provider"))
        server.add_connector_token("python-ac-connector", reverse.token)
        server.wait_ready(timeout=3)
        provider = Client(
            reverse.token,
            ws_url=f"ws://127.0.0.1:{ws_port}",
            reverse=True,
            direct_mode="relay-only",
            no_env_proxy=True,
            dial_access_control=AccessControl([
                AccessRule(addrs=["127.0.0.1"], ports=[allowed_port, entry_blocked_port])
            ]),
        )
        provider.wait_ready(timeout=3)
        connector = Client(
            "python-ac-connector",
            ws_url=f"ws://127.0.0.1:{ws_port}",
            socks_port=0,
            direct_mode="relay-only",
            no_env_proxy=True,
            entry_access_control=AccessControl([
                AccessRule(addrs=["127.0.0.1"], ports=[allowed_port, dial_blocked_port])
            ]),
        )
        connector.wait_ready(timeout=3)
        deadline = time.monotonic() + 3
        while connector.get_partners_count() < 1 and time.monotonic() < deadline:
            await_partners = min(0.02, max(0.0, deadline - time.monotonic()))
            if await_partners:
                time.sleep(await_partners)
        assert connector.get_partners_count() >= 1
        assert _socks_connect_code(connector.socks_port, allowed_port) == 0
        assert _socks_connect_code(connector.socks_port, dial_blocked_port) == 4
        assert _socks_connect_code(connector.socks_port, entry_blocked_port) == 2
    finally:
        if connector is not None:
            connector.close()
        if provider is not None:
            provider.close()
        server.close()
        allowed.close()
        dial_blocked.close()
        entry_blocked.close()


def test_web_rejects_empty_backend_list():
    with pytest.raises(ValueError, match="backend"):
        Web([], url="ws://127.0.0.1:1")
