import asyncio
import errno
from concurrent.futures import Future
from contextlib import contextmanager
import threading
import time
import pytest
import socket
import sys
import os

from .utils import *

# Windows-specific asyncio event loop policy for UDP compatibility
if sys.platform.startswith('win'):
    import selectors
    
    class WindowsUDPEventLoopPolicy(asyncio.DefaultEventLoopPolicy):
        """Custom event loop policy for Windows to handle UDP properly"""
        def new_event_loop(self):
            # Use SelectorEventLoop on Windows for better UDP support
            selector = selectors.SelectSelector()
            return asyncio.SelectorEventLoop(selector)
    
    # Set the policy globally for all tests
    asyncio.set_event_loop_policy(WindowsUDPEventLoopPolicy())

SKIP_DEFAULT_FLAGS = ["integration_tests"]


def pytest_addoption(parser):
    for flag in SKIP_DEFAULT_FLAGS:
        parser.addoption(
            "--{}".format(flag.replace("_", "-")),
            action="store_true",
            default=False,
            help="run {} tests".format(flag),
        )


def pytest_configure(config):
    for flag in SKIP_DEFAULT_FLAGS:
        config.addinivalue_line("markers", flag)


def pytest_collection_modifyitems(config, items):
    for flag in SKIP_DEFAULT_FLAGS:
        if config.getoption("--{}".format(flag.replace("_", "-"))):
            return

        skip_mark = pytest.mark.skip(reason="need --{} option to run".format(flag))
        for item in items:
            if flag in item.keywords:
                item.add_marker(skip_mark)


class _EchoProtocol(asyncio.DatagramProtocol):
    def connection_made(self, transport):
        self.transport = transport

    def datagram_received(self, data, addr):
        self.transport.sendto(data, addr)


def _bind_udp_sockets(hosts):
    for _ in range(32):
        sockets = []
        port = 0
        try:
            for family, host in hosts:
                sock = socket.socket(family, socket.SOCK_DGRAM)
                sockets.append(sock)
                if family == socket.AF_INET6:
                    sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
                sock.bind((host, port))
                port = sock.getsockname()[1]
            return sockets, port
        except OSError as exc:
            for sock in sockets:
                sock.close()
            if exc.errno not in (errno.EADDRINUSE, 10048):
                raise
    raise OSError("Unable to reserve a shared UDP port")


@contextmanager
def _udp_echo_server(hosts):
    sockets, port = _bind_udp_sockets(hosts)
    ready = Future()

    def run_server():
        loop = asyncio.new_event_loop()
        asyncio.set_event_loop(loop)
        transports = []

        async def start():
            for sock in sockets:
                transport, _ = await loop.create_datagram_endpoint(
                    _EchoProtocol, sock=sock
                )
                transports.append(transport)

        try:
            loop.run_until_complete(start())
            ready.set_result(loop)
            loop.run_forever()
        except BaseException as exc:
            if not ready.done():
                ready.set_exception(exc)
            else:
                raise
        finally:
            for transport in transports:
                transport.close()
            loop.run_until_complete(asyncio.sleep(0))
            loop.close()
            for sock in sockets:
                sock.close()

    server_thread = threading.Thread(target=run_server, daemon=True)
    server_thread.start()
    try:
        loop = ready.result(timeout=10)
        yield port
    finally:
        if ready.done() and ready.exception() is None:
            loop = ready.result()
            loop.call_soon_threadsafe(loop.stop)
        server_thread.join(timeout=10)
        assert not server_thread.is_alive(), "UDP echo server did not stop"


@pytest.fixture(scope="session", name="udp_server")
def local_udp_echo_server():
    """Create a local UDP echo server."""
    with _udp_echo_server([(socket.AF_INET, "127.0.0.1")]) as port:
        yield f"127.0.0.1:{port}"


@pytest.fixture(scope="session", name="udp_server_v6")
def local_udp_echo_server_v6():
    """Create a local IPv6 UDP echo server."""
    with _udp_echo_server([(socket.AF_INET6, "::1")]) as port:
        yield f"[::1]:{port}"


@pytest.fixture(scope="session", name="udp_server_domain")
def local_udp_echo_server_domain():
    """Create a UDP echo server reachable through either localhost family."""
    hosts = [(socket.AF_INET, "127.0.0.1")]
    if has_ipv6_support():
        hosts.append((socket.AF_INET6, "::1"))
    with _udp_echo_server(hosts) as port:
        yield f"localhost:{port}"


@pytest.fixture(scope="session", name="website")
def local_http_server():
    """Create a local ipv4 http server"""
    http_port = get_free_port()

    async def handle_request(reader, writer):
        try:
            request = await reader.read(1024)
            request_str = request.decode()

            # Check if request is empty
            if not request_str:
                response = "HTTP/1.1 400 Bad Request\r\n\r\n"
            else:
                # Split request into lines and check format
                request_lines = request_str.split("\n")
                if not request_lines:
                    response = "HTTP/1.1 400 Bad Request\r\n\r\n"
                else:
                    try:
                        method, path, _ = request_lines[0].split(" ")
                        if path == "/generate_204":
                            response = "HTTP/1.1 204 No Content\r\n\r\n"
                        else:
                            response = "HTTP/1.1 404 Not Found\r\n\r\n"
                    except ValueError:
                        # Invalid request line format
                        response = "HTTP/1.1 400 Bad Request\r\n\r\n"
        except Exception as e:
            # Handle any other unexpected errors
            response = "HTTP/1.1 500 Internal Server Error\r\n\r\n"
        finally:
            try:
                writer.write(response.encode())
                await writer.drain()
                writer.close()
                await writer.wait_closed()
            except Exception:
                # Ensure writer is closed even if writing fails
                if not writer.is_closing():
                    writer.close()

    def run_server():
        loop = asyncio.new_event_loop()
        asyncio.set_event_loop(loop)
        server = loop.run_until_complete(asyncio.start_server(handle_request, "127.0.0.1", http_port))
        loop.run_forever()

    server_thread = threading.Thread(target=run_server)
    server_thread.daemon = True
    server_thread.start()

    time.sleep(1)

    yield f"http://127.0.0.1:{http_port}/generate_204"


@pytest.fixture(scope="session", name="website_v6")
def local_http_server_v6():
    """Create a local ipv6 http server"""
    http_port = get_free_port(ipv6=True)

    async def handle_request(reader, writer):
        request = await reader.read(1024)

        request_line = request.decode().split("\n")[0]
        method, path, _ = request_line.split(" ")

        if path == "/generate_204":
            response = "HTTP/1.1 204 No Content\r\n\r\n"
        else:
            response = "HTTP/1.1 404 Not Found\r\n\r\n"

        writer.write(response.encode())
        await writer.drain()
        writer.close()
        await writer.wait_closed()

    def run_server():
        loop = asyncio.new_event_loop()
        asyncio.set_event_loop(loop)
        server = loop.run_until_complete(
            asyncio.start_server(handle_request, "::1", http_port, family=socket.AF_INET6)
        )
        loop.run_forever()

    server_thread = threading.Thread(target=run_server)
    server_thread.daemon = True
    server_thread.start()

    time.sleep(1)

    yield f"http://[::1]:{http_port}/generate_204"
