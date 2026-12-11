#!/usr/bin/env python3
"""
Setup script for linksocks Python bindings.

LinkSocks is a SOCKS proxy implementation over WebSocket protocol.
This package provides Python bindings for the Go implementation.
"""

import os
import sys
import shutil
import subprocess
import platform
import tempfile
import tarfile
import zipfile
from contextlib import contextmanager
from pathlib import Path
from setuptools import setup, find_packages
import setuptools
from urllib.request import urlretrieve
from setuptools.command.sdist import sdist as _sdist
from setuptools.command.build_py import build_py as _build_py
from setuptools.command.develop import develop as _develop

from typing import Optional

# Get the current directory
here = Path(__file__).parent.absolute()

# Global variables

_temp_py_venv_dir = None

def _read_go_directive_from_mod() -> Optional[str]:
    """Read the `go` version line from go.mod (project root or nearby copies)."""
    candidates = [
        here / "go.mod",
        here.parent.parent / "go.mod",
    ]
    for candidate in candidates:
        try:
            for line in candidate.read_text(encoding="utf-8").splitlines():
                stripped = line.strip()
                if stripped.startswith("go "):
                    version = stripped[3:].strip()
                    if version:
                        return version
        except OSError:
            continue
    return None


def _parse_go_directive(version: str) -> tuple[int, int, int]:
    parts: list[int] = []
    for part in version.split("."):
        digits = "".join(ch for ch in part if ch.isdigit())
        if not digits:
            break
        parts.append(int(digits))
    while len(parts) < 3:
        parts.append(0)
    return tuple(parts[:3])  # type: ignore[return-value]


_GO_DIRECTIVE = _read_go_directive_from_mod() or "1.26.11"
GO_MIN_VERSION = _parse_go_directive(_GO_DIRECTIVE)
GO_MIN_VERSION_TEXT = _GO_DIRECTIVE
# Bootstrap downloads need a concrete toolchain; prefer the go.mod directive.
GO_BOOTSTRAP_VERSION = _GO_DIRECTIVE

# Ensure Go builds do not require VCS (git) metadata; avoids errors on minimal images
current_goflags = os.environ.get("GOFLAGS", "").strip()
if "-buildvcs=false" not in current_goflags:
    os.environ["GOFLAGS"] = (current_goflags + (" " if current_goflags else "") + "-buildvcs=false").strip()

# Platform-specific configurations
install_requires = [
    "setuptools>=40.0",
    "click>=8.0",
    "loguru",
    "rich",
    "cffi>=1.15",
]

# Development dependencies
extras_require = {
    "dev": [
        "pytest>=6.0",
        "pytest-cov>=2.10",
        "pytest-mock>=3.0",
        "pytest-xdist",
        "black>=21.0",
        "flake8>=3.8",
        "mypy>=0.800",
        "httpx[socks]",
        "requests",
        "pysocks",
    ],
}

def go_source_layout():
    project_root = here.parent.parent
    repo_sources = project_root / "linksocks"
    if (project_root / "go.mod").exists() and (repo_sources / "_python.go").exists():
        return repo_sources, project_root
    embedded_sources = here / "linksocks_go"
    if (here / "go.mod").exists() and (embedded_sources / "_python.go").exists():
        return embedded_sources, here
    raise RuntimeError("Cannot find Go source files; use a pre-built wheel or the source distribution.")



def prepare_ffi_go_sources() -> Path:
    """Ensure the Go FFI shim sources exist in linksocks_go_ffi directory."""
    ffi_src_dir = here / "linksocks_go_ffi"
    if ffi_src_dir.exists() and any(ffi_src_dir.glob("*.go")):
        return ffi_src_dir

    project_root = here.parent.parent
    candidate = project_root / "_bindings" / "python" / "linksocks_go_ffi"
    if candidate.exists() and any(candidate.glob("*.go")):
        if ffi_src_dir.exists():
            shutil.rmtree(ffi_src_dir)
        shutil.copytree(candidate, ffi_src_dir)
        return ffi_src_dir

    raise FileNotFoundError("Cannot find linksocks_go_ffi sources")


def run_command(cmd, cwd=None, env=None):
    """Run a command and return the result."""
    print(f"Running: {' '.join(cmd)}")
    try:
        # Use current environment if no env is provided
        if env is None:
            env = os.environ.copy()
        result = subprocess.run(
            cmd, 
            cwd=cwd, 
            env=env, 
            capture_output=True, 
            text=True, 
            check=True
        )
        return result.stdout.strip()
    except subprocess.CalledProcessError as e:
        print(f"Command failed: {e}")
        print(f"stdout: {e.stdout}")
        print(f"stderr: {e.stderr}")
        raise

def parse_go_version(output: str) -> Optional[tuple[int, int, int]]:
    """Parse `go version` output into a comparable version tuple."""
    for token in output.split():
        if token == "devel" or token.startswith("devel"):
            return (999, 0, 0)
        if token.startswith("go") and len(token) > 2 and token[2].isdigit():
            raw_version = token[2:]
            parts = []
            for part in raw_version.split("."):
                digits = "".join(ch for ch in part if ch.isdigit())
                if not digits:
                    break
                parts.append(int(digits))
            while len(parts) < 3:
                parts.append(0)
            return tuple(parts[:3])
    return None

def has_minimum_go_version(version: Optional[tuple[int, int, int]]) -> bool:
    """Return whether the parsed Go version satisfies the minimum required version."""
    if version is None:
        return False
    return version >= GO_MIN_VERSION

def check_go_installation(env=None):
    """Check if Go is installed and meets the minimum required version."""
    try:
        result = run_command(["go", "version"], env=env)
        print(f"Found Go: {result}")
        parsed_version = parse_go_version(result)
        if has_minimum_go_version(parsed_version):
            return True
        print(
            f"Installed Go version is too old; requires Go {GO_MIN_VERSION_TEXT} or newer."
        )
        return False
    except (subprocess.CalledProcessError, FileNotFoundError):
        return False

def download_file(url, destination):
    """Download a file from URL to destination."""
    print(f"Downloading {url} to {destination}")
    urlretrieve(url, destination)

# (globals moved to top)

def _venv_scripts_dir(venv_dir: Path) -> Path:
    system = platform.system().lower()
    if system == "windows":
        return venv_dir / "Scripts"
    return venv_dir / "bin"

def create_temp_virtualenv() -> tuple[Path, Path]:
    """Create a temporary Python virtual environment and return (venv_dir, python_exe)."""
    global _temp_py_venv_dir
    _temp_py_venv_dir = Path(tempfile.mkdtemp(prefix="linksocks_pyvenv_"))
    venv_dir = _temp_py_venv_dir / "venv"
    try:
        # Prefer stdlib venv
        run_command([sys.executable, "-m", "venv", str(venv_dir)])
    except Exception:
        # Fallback: install and use virtualenv from PyPI
        try:
            pip_cmd = get_pip_invocation()
            run_command(pip_cmd + ["install", "--upgrade", "pip"])
            run_command(pip_cmd + ["install", "virtualenv"])
            run_command([sys.executable, "-m", "virtualenv", str(venv_dir)])
        except Exception as e:
            raise RuntimeError(
                f"Failed to create a virtual environment using both venv and virtualenv: {e}"
            )
    scripts_dir = _venv_scripts_dir(venv_dir)
    python_exe = scripts_dir / ("python.exe" if platform.system().lower() == "windows" else "python")
    return venv_dir, python_exe

def ensure_pip_for_python(python_executable: Path) -> list[str]:
    """Ensure pip is available for the given Python interpreter and return invocation list.

    It tries `-m pip`, bootstraps via `ensurepip` if necessary, and falls back to pip executables
    within the venv's scripts directory if present.
    """
    # Try module form
    try:
        run_command([str(python_executable), "-m", "pip", "--version"])
        return [str(python_executable), "-m", "pip"]
    except Exception:
        pass

    # Bootstrap via ensurepip
    try:
        run_command([str(python_executable), "-m", "ensurepip", "--upgrade"])
        run_command([str(python_executable), "-m", "pip", "--version"])
        return [str(python_executable), "-m", "pip"]
    except Exception:
        pass

    # Fallback to pip executable in the same venv
    scripts_dir = Path(python_executable).parent
    for candidate in ("pip3", "pip"):
        pip_exe = scripts_dir / (candidate + (".exe" if platform.system().lower() == "windows" else ""))
        if pip_exe.exists():
            try:
                run_command([str(pip_exe), "--version"])
                return [str(pip_exe)]
            except Exception:
                continue

    raise RuntimeError(
        f"pip is not available for interpreter {python_executable} and could not be bootstrapped via ensurepip."
    )

def get_pip_invocation() -> list[str]:
    """Return a command list to invoke pip reliably in diverse environments.

    Strategy:
    1) Prefer `sys.executable -m pip` if available
    2) If missing, bootstrap via `ensurepip` and retry
    3) Fallback to a `pip` executable on PATH (pip3, then pip)
    """
    # 1) Try module form first
    try:
        run_command([sys.executable, "-m", "pip", "--version"])
        return [sys.executable, "-m", "pip"]
    except Exception:
        pass

    # 2) Try bootstrapping pip via ensurepip
    try:
        run_command([sys.executable, "-m", "ensurepip", "--upgrade"])
        run_command([sys.executable, "-m", "pip", "--version"])
        return [sys.executable, "-m", "pip"]
    except Exception:
        pass

    # 3) Fallback to a pip executable on PATH
    for candidate in ("pip3", "pip"):
        pip_exe = shutil.which(candidate)
        if pip_exe:
            try:
                run_command([pip_exe, "--version"])
                return [pip_exe]
            except Exception:
                continue

    raise RuntimeError(
        "pip is not available and could not be bootstrapped via ensurepip. "
        "Please ensure pip is installed for this Python interpreter."
    )

@contextmanager
def go_build_environment():
    """Use an installed toolchain or a temporary isolated Go environment."""
    env = os.environ.copy()
    env["GOTOOLCHAIN"] = "local"
    env["GOWORK"] = "off"

    if check_go_installation(env):
        yield env
        return

    print("Go not found or outdated, downloading a temporary toolchain...")
    system = platform.system().lower()
    machine = platform.machine().lower()
    arch_map = {
        "x86_64": "amd64",
        "amd64": "amd64",
        "i386": "386",
        "i686": "386",
        "arm64": "arm64",
        "aarch64": "arm64",
    }
    arch = arch_map.get(machine, "amd64")
    version = GO_BOOTSTRAP_VERSION
    extension = "zip" if system == "windows" else "tar.gz"
    go_filename = f"go{version}.{system}-{arch}.{extension}"
    go_url = f"https://dl.google.com/go/{go_filename}"

    with tempfile.TemporaryDirectory(prefix="linksocks_go_install_") as tmpdir:
        temp_dir = Path(tmpdir)
        go_archive = temp_dir / go_filename
        download_file(go_url, go_archive)
        if system == "windows":
            with zipfile.ZipFile(go_archive, "r") as archive:
                archive.extractall(temp_dir)
        else:
            with tarfile.open(go_archive, "r:gz") as archive:
                try:
                    archive.extractall(temp_dir, filter="data")
                except TypeError:
                    archive.extractall(temp_dir)
        go_archive.unlink()

        go_root = temp_dir / "go"
        workspace = temp_dir / "workspace"
        env["PATH"] = str(go_root / "bin") + os.pathsep + env.get("PATH", "")
        env["GOROOT"] = str(go_root)
        env["GOPATH"] = str(workspace)
        env["GOMODCACHE"] = str(workspace / "pkg" / "mod")
        env["GOCACHE"] = str(temp_dir / "cache")
        env["GOFLAGS"] = (env.get("GOFLAGS", "") + " -modcacherw").strip()
        print(f"Using temporary Go toolchain: {go_root}")
        yield env


def ffi_library_name():
    system = platform.system().lower()
    if system == "windows":
        return "linksocks_ffi.dll"
    if system == "darwin":
        return "liblinksocks_ffi.dylib"
    return "liblinksocks_ffi.so"


def ensure_python_bindings():
    """Build the C-ABI FFI shared library for the current source and platform."""
    ffi_dir = here / "linksocks_ffi"
    go_src_dir, module_dir = go_source_layout()

    try:
        ffi_src_dir = prepare_ffi_go_sources()
        out_name = ffi_library_name()
        with go_build_environment() as env, tempfile.TemporaryDirectory(prefix="linksocks_ffi_build_") as tmpdir:
            env["CGO_ENABLED"] = "1"
            build_root = Path(tmpdir)
            for fname in ["go.mod", "go.sum"]:
                shutil.copy2(module_dir / fname, build_root / fname)
            shutil.copytree(go_src_dir, build_root / "linksocks")
            shutil.copytree(ffi_src_dir, build_root / "linksocks_go_ffi")
            run_command(
                [
                    "go",
                    "build",
                    "-buildmode=c-shared",
                    "-o",
                    str(build_root / out_name),
                    "./linksocks_go_ffi",
                ],
                cwd=build_root,
                env=env,
            )
            ffi_dir.mkdir(exist_ok=True)
            shutil.copy2(build_root / out_name, ffi_dir / out_name)
            header = Path(out_name).with_suffix(".h")
            shutil.copy2(build_root / header, ffi_dir / header)
        print("Built linksocks_ffi shared library")
    except Exception as e:
        raise RuntimeError(
            f"Failed to build linksocks_ffi shared library: {e}\n"
            f"Use a pre-built wheel, or ensure Go {GO_MIN_VERSION_TEXT} or newer is installed."
        ) from e

def test_bindings():
    """Test if the Python bindings work correctly."""
    try:
        # Try to import the bindings
        sys.path.insert(0, str(here))
        import linksocks_ffi
        print("✓ Python bindings imported successfully")

        if hasattr(linksocks_ffi, "Client") and hasattr(linksocks_ffi, "Server"):
            print("✓ Python bindings appear to be functional")
        else:
            print("⚠ Python bindings imported but may not be fully functional")
        
        return True
    except ImportError as e:
        print(f"✗ Failed to import Python bindings: {e}")
        return False
    except Exception as e:
        print(f"✗ Error testing Python bindings: {e}")
        return False
    finally:
        # Clean up sys.path
        if str(here) in sys.path:
            sys.path.remove(str(here))



# Read description from README
def get_long_description():
    """Get long description from README file."""
    # Use local README
    local_readme = here / "README.md"
    if local_readme.exists():
        with open(local_readme, "r", encoding="utf-8") as f:
            return f.read()
    else:
        # Fallback to a simple description
        return "Python bindings for LinkSocks - a SOCKS proxy implementation over WebSocket protocol."

# Platform-specific configurations
install_requires = [
    "setuptools>=40.0",
    "click>=8.0",
    "loguru",
    "rich",
    "cffi>=1.15",
]

# Development dependencies
extras_require = {
    "dev": [
        "pytest>=6.0",
        "pytest-cov>=2.10",
        "pytest-mock>=3.0",
        "pytest-xdist",
        "black>=21.0",
        "flake8>=3.8",
        "mypy>=0.800",
        "httpx[socks]",
        "requests",
        "pysocks",
    ],
}

class SdistWithGoSources(_sdist):
    """Include the Go module in the source distribution."""

    def make_release_tree(self, base_dir, files):
        super().make_release_tree(base_dir, files)
        source, module_dir = go_source_layout()
        release_dir = Path(base_dir)
        for name in ("go.mod", "go.sum"):
            target = release_dir / name
            if target.exists():
                target.unlink()
            shutil.copy2(module_dir / name, target)
        for go_file in source.rglob("*.go"):
            if go_file.name.endswith("_test.go"):
                continue
            target = release_dir / "linksocks_go" / go_file.relative_to(source)
            target.parent.mkdir(parents=True, exist_ok=True)
            if target.exists():
                target.unlink()
            shutil.copy2(go_file, target)


class BuildPyEnsureBindings(_build_py):
    """Ensure Python bindings exist when building the package (wheel/install).

    This avoids heavy work at import time and only triggers during actual builds.
    """

    def run(self):
        try:
            ensure_python_bindings()
        except Exception as e:
            # Do not fail metadata-only operations; re-raise for real builds
            if os.environ.get("SETUPTOOLS_BUILD_META", ""):  # PEP 517 builds
                raise
            raise
        super().run()


class DevelopEnsureBindings(_develop):
    """Ensure bindings exist for editable installs (pip install -e .)."""

    def run(self):
        ensure_python_bindings()
        super().run()


try:
    from wheel.bdist_wheel import bdist_wheel as _bdist_wheel
except Exception:
    _bdist_wheel = None

try:
    from setuptools.command.editable_wheel import editable_wheel as _editable_wheel
except Exception:
    _editable_wheel = None


class BdistWheelFFI(_bdist_wheel if _bdist_wheel is not None else object):
    def finalize_options(self):
        if _bdist_wheel is None:
            return
        super().finalize_options()
        # This project ships a platform-specific shared library via package_data,
        # but it is not a CPython extension module.
        self.root_is_pure = False

    def get_tag(self):
        if _bdist_wheel is None:
            return ("py3", "none", "any")
        _python, _abi, plat = super().get_tag()
        return ("py3", "none", plat)


class EditableWheelEnsureBindings(_editable_wheel if _editable_wheel is not None else object):
    """Ensure bindings exist for PEP 660 editable installs."""

    def run(self):
        ensure_python_bindings()
        if _editable_wheel is None:
            return
        super().run()

class BinaryDistribution(setuptools.Distribution):
    def has_ext_modules(_):
        return True

def configure_python_env(target_python: str, env: dict) -> dict:
    """Configure CGO flags for the current platform using the target Python interpreter.

    On Windows: use the target interpreter layout for include/libs.
    """
    system_name = platform.system().lower()
    try:
        if system_name == "windows":
            # Use target_python to determine paths, not sys.executable
            target_py = Path(target_python)
            py_dir = target_py.parent
            
            # Get version from target Python, not current interpreter
            try:
                version_output = subprocess.run(
                    [str(target_py), "-c", "import sys; print(f'{sys.version_info.major}{sys.version_info.minor}')"],
                    capture_output=True, text=True, check=True
                ).stdout.strip()
                py_version = version_output
            except Exception:
                # Fallback to current interpreter version
                py_version = f"{sys.version_info.major}{sys.version_info.minor}"
            
            # On Windows with venv, Python.exe is in Scripts/, but include/libs are in the base Python install
            # Try to find the real Python installation
            include_dir = py_dir / "include"
            libs_dir = py_dir / "libs"
            
            # If not found, check parent (for venv where python is in Scripts/)
            if not include_dir.exists() or not libs_dir.exists():
                # Try the venv's base Python (pyvenv.cfg points to it)
                pyvenv_cfg = py_dir.parent / "pyvenv.cfg"
                if pyvenv_cfg.exists():
                    try:
                        cfg_text = pyvenv_cfg.read_text()
                        for line in cfg_text.splitlines():
                            if line.startswith("home"):
                                base_path = Path(line.split("=", 1)[1].strip())
                                if (base_path / "include").exists():
                                    include_dir = base_path / "include"
                                if (base_path / "libs").exists():
                                    libs_dir = base_path / "libs"
                                break
                    except Exception:
                        pass
            
            print(f"Windows CGO config: py_version={py_version}, include={include_dir}, libs={libs_dir}")

            env["CGO_ENABLED"] = "1"
            # Use C17 standard for broad compiler compatibility.
            env["CC"] = "gcc -std=gnu17"
            cflags = []
            if include_dir.exists():
                cflags.append(f"-I{include_dir}")
            if env.get("CGO_CFLAGS"):
                cflags.append(env["CGO_CFLAGS"])
            env["CGO_CFLAGS"] = " ".join(cflags).strip()

            ldflags = []
            if libs_dir.exists():
                ldflags.append(f"-L{libs_dir}")
            ldflags.append(f"-lpython{py_version}")
            if env.get("CGO_LDFLAGS"):
                ldflags.append(env["CGO_LDFLAGS"])
            env["CGO_LDFLAGS"] = " ".join(ldflags).strip()
            return env
        elif system_name == "darwin":
            # macOS 15+ clang treats -Ofast as deprecated error
            env["CC"] = "clang -Wno-deprecated"
            return env
        return env
    except Exception as cfg_err:
        print(f"Warning: failed to configure platform CGO flags: {cfg_err}")
        return env

setup(
    name="linksocks",
    version="1.15.2",
    description="Python bindings for LinkSocks - SOCKS proxy over WebSocket",
    long_description=get_long_description(),
    long_description_content_type="text/markdown",
    author="jackzzs",
    author_email="jackzzs@outlook.com",
    url="https://github.com/linksocks/linksocks",
    license="MIT",
    
    # Package configuration
    packages=find_packages(include=["linksocks", "linksocks.*", "linksocks_ffi", "linksocks_ffi.*"]),
    package_data={
        "linksocks_ffi": [ffi_library_name(), Path(ffi_library_name()).with_suffix(".h").name],
    },
    include_package_data=False,
    
    # Dependencies
    install_requires=install_requires,
    extras_require=extras_require,
    
    # Python version requirement
    python_requires=">=3.9",
    
    # Metadata
    classifiers=[
        "Development Status :: 4 - Beta",
        "Intended Audience :: Developers",
        "Intended Audience :: System Administrators",
        "Operating System :: POSIX :: Linux",
        "Operating System :: MacOS",
        "Operating System :: Microsoft :: Windows",
        "Programming Language :: Python :: 3",
        "Programming Language :: Python :: 3.9",
        "Programming Language :: Python :: 3.10",
        "Programming Language :: Python :: 3.11",
        "Programming Language :: Python :: 3.12",
        "Programming Language :: Python :: 3.13",
        "Programming Language :: Go",
        "Topic :: Internet :: Proxy Servers",
        "Topic :: Internet :: WWW/HTTP",
        "Topic :: Software Development :: Libraries :: Python Modules",
        "Topic :: System :: Networking",
    ],
    keywords="socks proxy websocket network tunneling firewall bypass load-balancing go bindings",
    
    # Entry points
    entry_points={
        "console_scripts": [
            "linksocks=linksocks._cli:cli",
        ],
    },
    
    # Build configuration
    zip_safe=False,  # Due to binary extensions
    platforms=["any"],
    
    # Project URLs
    project_urls={
        "Bug Reports": "https://github.com/linksocks/linksocks/issues",
        "Source": "https://github.com/linksocks/linksocks",
        "Documentation": "https://github.com/linksocks/linksocks#readme",
        "Changelog": "https://github.com/linksocks/linksocks/releases",
    },
    
    # Binary distribution
    distclass=BinaryDistribution,
    cmdclass={
        "sdist": SdistWithGoSources,
        "build_py": BuildPyEnsureBindings,
        "develop": DevelopEnsureBindings,

        **({"editable_wheel": EditableWheelEnsureBindings} if _editable_wheel is not None else {}),
        **({"bdist_wheel": BdistWheelFFI} if _bdist_wheel is not None else {}),
    },
)
