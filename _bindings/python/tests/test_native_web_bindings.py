def test_cffi_native_library_exports_web_host_update_waiter():
    from linksocks_ffi import _lib

    assert hasattr(_lib._lib, "linksocks_web_wait_host_update_checked")

    from linksocks_ffi import Web

    raw = Web({
        "url": "ws://127.0.0.1:1",
        "backends": ["http://127.0.0.1:1"],
        "notify_host_updates": True,
        "reconnect_delay_ns": 100_000_000,
    })
    try:
        assert raw.wait_host_update(20) == ""
    finally:
        raw.close()
