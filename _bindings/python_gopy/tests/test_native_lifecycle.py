import socket

import pytest

from linksocks import Client, Server


def test_native_client_wait_ready_error_keeps_interpreter_usable():
    with socket.socket() as unavailable:
        unavailable.bind(("127.0.0.1", 0))
        port = unavailable.getsockname()[1]
        client = Client(
            "test-token",
            ws_url=f"ws://127.0.0.1:{port}",
            socks_port=0,
            no_env_proxy=True,
            reconnect=False,
        )
        try:
            for _ in range(3):
                with pytest.raises(RuntimeError):
                    client.wait_ready(timeout=0.2)
                assert not client.is_connected
        finally:
            client.close()


def test_native_server_wait_ready_reports_listener_failure():
    with socket.socket() as occupied:
        occupied.bind(("127.0.0.1", 0))
        occupied.listen()
        port = occupied.getsockname()[1]
        server = Server(ws_host="127.0.0.1", ws_port=port)
        try:
            for _ in range(3):
                with pytest.raises(RuntimeError):
                    server.wait_ready(timeout=1)
        finally:
            server.close()

    server = Server(ws_host="127.0.0.1", ws_port=port)
    try:
        server.wait_ready(timeout=3)
    finally:
        server.close()
