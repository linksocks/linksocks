def test_gopy_native_binding_exposes_web_host_update_api():
    from linksockslib import linksocks
    from linksocks._base import backend

    assert hasattr(linksocks.Web, "WaitHostUpdate")
    assert hasattr(linksocks.WebOption(), "NotifyHostUpdates")

    option = backend.DefaultWebOption()
    option.URL = "ws://127.0.0.1:1"
    option.Backends = backend.Strings(["http://127.0.0.1:1"])
    option.NotifyHostUpdates = True
    option.ReconnectDelay = 100_000_000
    raw = backend.NewWeb(option)
    try:
        assert raw.WaitHostUpdate(20_000_000) == ""
    finally:
        raw.Close()
