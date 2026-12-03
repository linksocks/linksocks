from concurrent.futures import ThreadPoolExecutor
import socket
import time

import pytest

from linksocks import Client, Server, Web
from linksocks_ffi import LinkSocksError

from .utils import get_free_port


def test_client_connection_state_matches_live_server():
    ws_port = get_free_port()
    with Server(ws_host="127.0.0.1", ws_port=ws_port) as server:
        token = server.add_reverse_token(allow_manage_connector=True).token
        client = Client(
            token,
            ws_url=f"ws://127.0.0.1:{ws_port}",
            reverse=True,
            direct_mode="relay-only",
            no_env_proxy=True,
        )
        try:
            assert not client.is_connected
            client.wait_ready(timeout=3)
            deadline = time.monotonic() + 2
            while server.get_client_count() != 1 and time.monotonic() < deadline:
                time.sleep(0.01)
            assert server.get_client_count() == 1
            assert client.is_connected, "ready client reported itself disconnected"
        finally:
            client.close()
        assert not client.is_connected


def test_connector_connection_state_is_independent_of_provider():
    ws_port = get_free_port()
    url = f"ws://127.0.0.1:{ws_port}"
    with Server(ws_host="127.0.0.1", ws_port=ws_port) as server:
        reverse = server.add_reverse_token(port=get_free_port()).token
        token = server.add_connector_token("local-connector", reverse)
        with Client(token, ws_url=url, socks_port=0, direct_mode="relay-only", no_env_proxy=True) as client:
            client.wait_ready(timeout=3)
            assert client.is_connected
            assert client.get_partners_count() == 0
            assert client.socks_port and client.socks_port > 0
            with socket.create_connection(("127.0.0.1", client.socks_port), timeout=1):
                pass
            provider = Client(reverse, ws_url=url, reverse=True, direct_mode="relay-only", no_env_proxy=True)
            try:
                provider.wait_ready(timeout=3)
                deadline = time.monotonic() + 3
                while client.get_partners_count() != 1 and time.monotonic() < deadline:
                    time.sleep(0.01)
                assert client.get_partners_count() == 1
                assert client.is_connected
                assert provider.socks_port is None
            finally:
                provider.close()
            deadline = time.monotonic() + 3
            while client.get_partners_count() != 0 and time.monotonic() < deadline:
                time.sleep(0.01)
            assert client.get_partners_count() == 0
            assert client.is_connected
            server.close()
            deadline = time.monotonic() + 3
            while client.is_connected and time.monotonic() < deadline:
                time.sleep(0.01)
            assert not client.is_connected


def test_client_reports_default_socks_port():
    client = Client("local-test", direct_mode="relay-only", no_env_proxy=True)
    try:
        assert client.socks_port == 9870
    finally:
        client.close()


def test_channel_path_rejects_invalid_channel_id():
    client = Client("local-test", direct_mode="relay-only", no_env_proxy=True)
    try:
        with pytest.raises((LinkSocksError, ValueError)):
            client.channel_path("invalid-channel-id")
        assert client.channel_path("00000000-0000-0000-0000-000000000000") == ""
    finally:
        client.close()


def test_web_positive_submillisecond_timeout_is_bounded():
    with socket.socket() as reserved:
        reserved.bind(("127.0.0.1", 0))
        port = reserved.getsockname()[1]
        with Web(
            ["http://127.0.0.1:1"],
            url=f"ws://127.0.0.1:{port}",
            reconnect_delay=1,
        ) as web, ThreadPoolExecutor(max_workers=1) as executor:
            future = executor.submit(web.wait_ready, "500us")
            try:
                with pytest.raises(LinkSocksError, match="timed out waiting for web registration"):
                    future.result(timeout=0.5)
            finally:
                web.close()
