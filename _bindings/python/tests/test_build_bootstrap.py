import importlib.util
import io
import os
import tarfile
import zipfile
from pathlib import Path

import pytest
import setuptools


@pytest.fixture
def build_setup(monkeypatch):
    setup_path = Path(__file__).resolve().parents[1] / "setup.py"
    if not setup_path.is_file():
        pytest.skip("requires the source distribution or checkout")
    monkeypatch.setattr(setuptools, "setup", lambda **kwargs: None)
    monkeypatch.setenv("GOFLAGS", os.environ.get("GOFLAGS", ""))
    spec = importlib.util.spec_from_file_location("linksocks_build_setup", setup_path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


@pytest.mark.parametrize("system", ["Linux", "Darwin", "Windows"])
@pytest.mark.parametrize("build_fails", [False, True])
def test_temporary_toolchain_is_isolated_and_cleaned(build_setup, monkeypatch, system, build_fails):
    monkeypatch.setattr(build_setup, "check_go_installation", lambda env: False)
    monkeypatch.setattr(build_setup.platform, "system", lambda: system)
    monkeypatch.setattr(build_setup.platform, "machine", lambda: "x86_64")

    def download(url, destination):
        if system == "Windows":
            with zipfile.ZipFile(destination, "w") as archive:
                archive.writestr("go/bin/go.exe", b"test")
        else:
            with tarfile.open(destination, "w:gz") as archive:
                info = tarfile.TarInfo("go/bin/go")
                info.size = 4
                archive.addfile(info, io.BytesIO(b"test"))

    monkeypatch.setattr(build_setup, "download_file", download)
    original = os.environ.copy()

    def build():
        with build_setup.go_build_environment() as env:
            nonlocal temp_root
            temp_root = Path(env["GOROOT"]).parent
            assert temp_root.is_dir()
            assert Path(env["GOMODCACHE"]).is_relative_to(temp_root)
            assert Path(env["GOCACHE"]).is_relative_to(temp_root)
            assert env["GOTOOLCHAIN"] == "local"
            assert env["GOWORK"] == "off"

            assert "-modcacherw" in env["GOFLAGS"]
            Path(env["GOCACHE"]).mkdir()
            (Path(env["GOCACHE"]) / "test").write_text("cache")
            assert os.environ == original
            if build_fails:
                raise RuntimeError("simulated build failure")

    temp_root = None
    if build_fails:
        with pytest.raises(RuntimeError, match="simulated build failure"):
            build()
    else:
        build()
    assert temp_root is not None and not temp_root.exists()
    assert os.environ == original


def test_installed_toolchain_is_not_modified(build_setup, monkeypatch, tmp_path):
    monkeypatch.setattr(build_setup, "check_go_installation", lambda env: True)
    monkeypatch.setenv("GOCACHE", str(tmp_path))
    monkeypatch.setattr(build_setup, "download_file", lambda *args: pytest.fail("unexpected download"))
    with build_setup.go_build_environment() as env:
        assert env["GOCACHE"] == str(tmp_path)
    assert tmp_path.exists()


def test_failed_download_cleans_temporary_directory(build_setup, monkeypatch):
    monkeypatch.setattr(build_setup, "check_go_installation", lambda env: False)
    seen = []

    def download(url, destination):
        seen.append(destination.parent)
        destination.write_bytes(b"partial archive")
        raise OSError("simulated download failure")

    monkeypatch.setattr(build_setup, "download_file", download)
    with pytest.raises(OSError, match="simulated download failure"):
        with build_setup.go_build_environment():
            pytest.fail("unexpected build")
    assert len(seen) == 1 and not seen[0].exists()
