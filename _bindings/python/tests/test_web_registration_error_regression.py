import socket

import pytest

from linksocks import Web
from linksocks_ffi import LinkSocksError


def test_web_wait_ready_reports_invalid_domain_prefix():
    with Web(
        ["http://127.0.0.1:1"],
        url="ws://127.0.0.1:1",
        domain_prefix="invalid.example",
        no_reconnect=True,
    ) as web:
        with pytest.raises(LinkSocksError, match="invalid domain prefix"):
            web.wait_ready(timeout=1)
        assert not web.host


def test_web_wait_ready_reports_registration_timeout():
    with socket.socket() as reserved:
        reserved.bind(("127.0.0.1", 0))
        port = reserved.getsockname()[1]
        with Web(
            ["http://127.0.0.1:1"],
            url=f"ws://127.0.0.1:{port}",
            reconnect_delay=1,
        ) as web:
            with pytest.raises(LinkSocksError, match="timed out waiting for web registration"):
                web.wait_ready(timeout=0.05)
            assert not web.host
