import pytest

from linksocks_ffi import LinkSocksError, Server


@pytest.mark.parametrize("operation", ["duplicate-forward", "missing-provider", "invalid-reverse-port", "invalid-forward-rule"])
def test_token_creation_reports_errors(operation):
    server = Server({})
    try:
        if operation == "duplicate-forward":
            assert server.add_forward_token("duplicate") == "duplicate"
            with pytest.raises(LinkSocksError):
                server.add_forward_token("duplicate")
        elif operation == "missing-provider":
            with pytest.raises(LinkSocksError):
                server.add_connector_token("missing", "nonexistent-provider")
        elif operation == "invalid-reverse-port":
            with pytest.raises(LinkSocksError):
                server.add_reverse_token({"token": "invalid-port", "port": 70000})
        else:
            with pytest.raises(LinkSocksError):
                server.add_forward_token_with_rules("invalid-rule", [{"addrs": ["not-an-ip"], "ports": [80]}])
    finally:
        server.close()
