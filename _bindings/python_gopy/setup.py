#!/usr/bin/env python3

from __future__ import annotations

import os
import platform
import re
import shutil
import subprocess
import sys
import sysconfig
import tempfile
from pathlib import Path

from setuptools import setup, Distribution
from setuptools.command.build_py import build_py as _build_py
from setuptools.command.sdist import sdist as _sdist

try:
    from setuptools.command.editable_wheel import editable_wheel as _editable_wheel  # type: ignore
except Exception:
    _editable_wheel = None


here = Path(__file__).parent.absolute()
project_root = here.parent.parent


def run(cmd: list[str], cwd: Path | None = None, env: dict[str, str] | None = None) -> None:
    if env is None:
        env = os.environ.copy()
    subprocess.run(cmd, cwd=str(cwd) if cwd else None, env=env, check=True)


def select_go_package_dir() -> tuple[Path, Path]:
    embedded_pkg = here / "gopybridge"
    if (
        (here / "go.mod").exists()
        and (here / "linksocks" / "_python.go").exists()
        and (embedded_pkg / "bridge.go").exists()
    ):
        return embedded_pkg, here
    src_pkg = project_root / "_bindings" / "python_gopy" / "gopybridge"
    if (project_root / "go.mod").exists() and (src_pkg / "bridge.go").exists():
        return src_pkg, project_root
    raise RuntimeError("Cannot find gopy bridge Go sources")


def build_gopy_bindings() -> None:
    out_dir = here / "linksockslib"
    go_pkg_dir, go_cwd = select_go_package_dir()

    env = os.environ.copy()
    env["GOFLAGS"] = (env.get("GOFLAGS", "") + " -buildvcs=false").strip()
    env["GOWORK"] = "off"

    env["CGO_ENABLED"] = "1"
    gomod = go_cwd / "go.mod"
    if gomod.exists():
        env["GOMOD"] = str(gomod)
    # Some Python distributions (e.g. conda) inject toolchain flags like `-B <dir>`
    # into LDFLAGS, which Go rejects by default when parsing `#cgo LDFLAGS`.
    # Allow `-B` explicitly for local builds.
    allow = env.get("CGO_LDFLAGS_ALLOW", "").strip()
    patterns = [
        "^-B$",
        "^-Wl,--build-id=sha1$",
        "^-Wl,--exclude-libs,ALL$",
        "^-Wl,--rpath=/.*$",
        "^/.*$",
    ]
    for pat in patterns:
        if allow:
            allow = allow + "|" + pat
        else:
            allow = pat
    env["CGO_LDFLAGS_ALLOW"] = allow


    tmpdir = Path(tempfile.mkdtemp(prefix="linksockslib_build_"))
    try:
        venv_dir = tmpdir / "venv"
        run([sys.executable, "-m", "venv", str(venv_dir)])
        scripts_dir = venv_dir / ("Scripts" if platform.system().lower() == "windows" else "bin")
        py = scripts_dir / ("python.exe" if platform.system().lower() == "windows" else "python")
        run([str(py), "-m", "pip", "install", "--upgrade", "pip"])
        run([str(py), "-m", "pip", "install", "pybindgen", "setuptools", "wheel"])

        gopy_exe = scripts_dir / ("gopy.exe" if platform.system().lower() == "windows" else "gopy")
        gopy_version = os.environ.get("LINKSOCKSLIB_GOPY_VERSION", "v0.5.0")
        go_env = env.copy()
        go_env["GOBIN"] = str(scripts_dir)
        # Reuse the Go caches configured by the caller.

        # Install gopy as a Go tool. The PyPI 'gopy' package is not executable via `python -m gopy`.
        run(["go", "install", f"github.com/go-python/gopy@{gopy_version}"], env=go_env)
        run(["go", "install", "golang.org/x/tools/cmd/goimports@v0.29.0"], env=go_env)
        if not gopy_exe.exists():
            raise RuntimeError(f"gopy executable was not installed at {gopy_exe}")

        # gopy writes into out_dir
        if out_dir.exists():
            shutil.rmtree(out_dir)
        out_dir.mkdir(parents=True, exist_ok=True)

        pkg_rel = os.path.relpath(str(go_pkg_dir), str(go_cwd)).replace(os.sep, "/")
        pkg_arg = pkg_rel if pkg_rel.startswith(".") else f"./{pkg_rel}"

        cmd = [
            str(gopy_exe),
            "build",
            f"-vm={py}",
            f"-output={out_dir}",
            "-name=linksockslib",
            "-no-make=true",
            "-dynamic-link=true",
            pkg_arg,
        ]
        gopy_env = env.copy()
        gopy_env["PATH"] = str(scripts_dir) + os.pathsep + gopy_env.get("PATH", "")
        run(cmd, cwd=go_cwd, env=gopy_env)

        patch_generated_bindings(out_dir)
        rebuild_patched_extension(out_dir, env)

        init_py = out_dir / "__init__.py"
        if not init_py.exists():
            init_py.write_text("", encoding="utf-8")
    finally:
        shutil.rmtree(tmpdir, ignore_errors=True)


def rebuild_patched_extension(out_dir: Path, env: dict[str, str]) -> None:
    suffix = sysconfig.get_config_var("EXT_SUFFIX")
    if not suffix:
        raise RuntimeError("Cannot determine Python extension suffix")
    args = ["go", "build", "-mod=mod", "-buildmode=c-shared"]
    with tempfile.TemporaryDirectory(prefix="linksockslib_exports_") as directory:
        system = platform.system()
        if system == "Linux":
            exports = Path(directory) / "exports.map"
            exports.write_text("{ global: PyInit__linksockslib; local: *; };\n", encoding="ascii")
            args.append(f"-ldflags=-extldflags=-Wl,--version-script={exports}")
        elif system == "Darwin":
            exports = Path(directory) / "exports.txt"
            exports.write_text("_PyInit__linksockslib\n", encoding="ascii")
            args.append(f"-ldflags=-extldflags=-Wl,-exported_symbols_list,{exports}")
        args.extend(["-o", str(out_dir / ("_linksockslib" + suffix)), "."])
        run(args, cwd=out_dir, env=env)


def patch_generated_bindings(out_dir: Path) -> None:
    go_file = out_dir / "linksockslib.go"
    if not go_file.exists():
        raise RuntimeError("gopy did not generate Go bindings")

    source = go_file.read_text(encoding="utf-8")
    helper = '''func setPyRuntimeError(msg string) *C.char {
	estr := C.CString(msg)
	C.PyErr_SetString(C.PyExc_RuntimeError, estr)
	C.free(unsafe.Pointer(estr))
	return nil
}

// --- generated code for package: linksockslib below: ---
'''
    marker = '// --- generated code for package: linksockslib below: ---\n'
    if "func setPyRuntimeError(msg string) *C.char" not in source and marker in source:
        source = source.replace(marker, helper, 1)

    export_pattern = r'(?m)^//export [^\n]*\nfunc (\w+)\('
    original_exports = sorted(re.findall(export_pattern, source))
    replacements = [
        (
            r'^//export [^\n]*\nfunc linksocks_Client_WaitReady\(_handle CGoHandle, ctx CGoHandle, timeout C\.longlong\) \*C\.char \{\n.*?^\}',
            '''//export linksocks_Client_WaitReady
func linksocks_Client_WaitReady(_handle CGoHandle, ctx CGoHandle, timeout C.longlong) *C.char {
	_saved_thread := C.PyEval_SaveThread()
	var waitErr error
	var panicValue interface{}
	func() {
		defer func() { panicValue = recover() }()
		vifc, __err := gopyh.VarFromHandleTry((gopyh.CGoHandle)(_handle), "*linksocks.Client")
		if __err != nil {
			waitErr = __err
			return
		}
		waitErr = gopyh.Embed(vifc, reflect.TypeOf(linksocks.Client{})).(*linksocks.Client).WaitReady(ptrFromHandle_context_Context(ctx), time.Duration(int64(timeout)))
	}()
	C.PyEval_RestoreThread(_saved_thread)
	if panicValue != nil {
		return setPyRuntimeError(fmt.Sprintf("panic in Client.WaitReady: %v", panicValue))
	}
	if waitErr != nil {
		return setPyRuntimeError(waitErr.Error())
	}
	return C.CString("")
}''',
        ),
        (
            r'^//export [^\n]*\nfunc linksocks_Client_Close\(_handle CGoHandle, goRun C\.char\) \{\n.*?^\}',
            '''//export linksocks_Client_Close
func linksocks_Client_Close(_handle CGoHandle, goRun C.char) {
	_saved_thread := C.PyEval_SaveThread()
	var closeErr error
	var panicValue interface{}
	func() {
		defer func() { panicValue = recover() }()
		vifc, __err := gopyh.VarFromHandleTry((gopyh.CGoHandle)(_handle), "*linksocks.Client")
		if __err != nil {
			closeErr = __err
			return
		}
		client := gopyh.Embed(vifc, reflect.TypeOf(linksocks.Client{})).(*linksocks.Client)
		if boolPyToGo(goRun) {
			go client.Close()
		} else {
			client.Close()
		}
	}()
	C.PyEval_RestoreThread(_saved_thread)
	if panicValue != nil {
		setPyRuntimeError(fmt.Sprintf("panic in Client.Close: %v", panicValue))
		return
	}
	if closeErr != nil {
		setPyRuntimeError(closeErr.Error())
	}
}''',
        ),
        (
            r'^//export [^\n]*\nfunc linksocks_Server_WaitReady\(_handle CGoHandle, ctx CGoHandle, timeout C\.longlong\) \*C\.char \{\n.*?^\}',
            '''//export linksocks_Server_WaitReady
func linksocks_Server_WaitReady(_handle CGoHandle, ctx CGoHandle, timeout C.longlong) *C.char {
	_saved_thread := C.PyEval_SaveThread()
	var waitErr error
	var panicValue interface{}
	func() {
		defer func() { panicValue = recover() }()
		vifc, __err := gopyh.VarFromHandleTry((gopyh.CGoHandle)(_handle), "*linksocks.Server")
		if __err != nil {
			waitErr = __err
			return
		}
		waitErr = gopyh.Embed(vifc, reflect.TypeOf(linksocks.Server{})).(*linksocks.Server).WaitReady(ptrFromHandle_context_Context(ctx), time.Duration(int64(timeout)))
	}()
	C.PyEval_RestoreThread(_saved_thread)
	if panicValue != nil {
		return setPyRuntimeError(fmt.Sprintf("panic in Server.WaitReady: %v", panicValue))
	}
	if waitErr != nil {
		return setPyRuntimeError(waitErr.Error())
	}
	return C.CString("")
}''',
        ),
        (
            r'^//export [^\n]*\nfunc linksocks_Server_Close\(_handle CGoHandle, goRun C\.char\) \{\n.*?^\}',
            '''//export linksocks_Server_Close
func linksocks_Server_Close(_handle CGoHandle, goRun C.char) {
	_saved_thread := C.PyEval_SaveThread()
	var closeErr error
	var panicValue interface{}
	func() {
		defer func() { panicValue = recover() }()
		vifc, __err := gopyh.VarFromHandleTry((gopyh.CGoHandle)(_handle), "*linksocks.Server")
		if __err != nil {
			closeErr = __err
			return
		}
		server := gopyh.Embed(vifc, reflect.TypeOf(linksocks.Server{})).(*linksocks.Server)
		if boolPyToGo(goRun) {
			go server.Close()
		} else {
			server.Close()
		}
	}()
	C.PyEval_RestoreThread(_saved_thread)
	if panicValue != nil {
		setPyRuntimeError(fmt.Sprintf("panic in Server.Close: %v", panicValue))
		return
	}
	if closeErr != nil {
		setPyRuntimeError(closeErr.Error())
	}
}''',
        ),
    ]
    for pattern, replacement in replacements:
        source, count = re.subn(pattern, lambda _: replacement, source, flags=re.M | re.S)
        if count != 1:
            raise RuntimeError(f"Cannot patch generated gopy binding: {pattern}")

    if sorted(re.findall(export_pattern, source)) != original_exports:
        raise RuntimeError("Patching gopy bindings changed the exported function set")
    go_file.write_text(source, encoding="utf-8")

    c_file = out_dir / "linksockslib.c"
    if not c_file.exists():
        raise RuntimeError("gopy did not generate C bindings")
    c_source = c_file.read_text(encoding="utf-8")
    original = c_source
    if "#include <stdlib.h>" not in c_source:
        c_source = c_source.replace(
            "#include <stddef.h>",
            "#include <stddef.h>\n#include <stdlib.h>",
            1,
        )
    c_source = re.sub(
        r'(    if \(PyErr_Occurred\(\)\) \{\n)(        return NULL;\n    \}\n    py_retval = Py_BuildValue\(\(char \*\) "s", retval\);\n)',
        r'\1        free(retval);\n\2',
        c_source,
    )
    c_source = re.sub(
        r'(py_retval = Py_BuildValue\(\(char \*\) "s", retval\);\r?\n)([ \t]*return py_retval;)',
        r'\1    free(retval);\n\2',
        c_source,
    )
    if c_source != original:
        c_file.write_text(c_source, encoding="utf-8")

class SdistWithGoSources(_sdist):
    def make_release_tree(self, base_dir, files):
        super().make_release_tree(base_dir, files)
        _, module_dir = select_go_package_dir()
        source = module_dir / "linksocks"
        release_dir = Path(base_dir)
        for name in ("go.mod", "go.sum"):
            target = release_dir / name
            if target.exists():
                target.unlink()
            shutil.copy2(module_dir / name, target)
        for go_file in source.rglob("*.go"):
            if go_file.name.endswith("_test.go"):
                continue
            target = release_dir / "linksocks" / go_file.relative_to(source)
            target.parent.mkdir(parents=True, exist_ok=True)
            if target.exists():
                target.unlink()
            shutil.copy2(go_file, target)


class BuildGopyOnBuildPy(_build_py):
    def run(self):
        build_gopy_bindings()
        super().run()

if _editable_wheel is not None:
    class BuildGopyOnEditableWheel(_editable_wheel):
        def run(self):
            build_gopy_bindings()
            super().run()

class BinaryDistribution(Distribution):
    def has_ext_modules(self):
        return True


package_dir = here / "linksockslib"
package_dir.mkdir(exist_ok=True)
(package_dir / "__init__.py").touch(exist_ok=True)


setup(
    name="linksockslib",
    version="1.15.2",
    description="gopy backend package for linksocks",
    long_description="gopy backend package containing the linksockslib extension.",
    long_description_content_type="text/plain",
    author="jackzzs",
    url="https://github.com/linksocks/linksocks",
    license="MIT",
    packages=["linksocks", "linksockslib"],
    package_data={
        "linksockslib": ["_linksockslib" + sysconfig.get_config_var("EXT_SUFFIX")],
    },
    include_package_data=False,
    distclass=BinaryDistribution,
    python_requires=">=3.9",
    extras_require={
        "dev": [
            "pytest>=6.0",
            "pytest-cov>=2.10",
            "pytest-mock>=3.0",
            "pytest-xdist",
            "httpx[socks]",
            "requests",
            "pysocks",
        ],
    },
    zip_safe=False,
    cmdclass={
        "sdist": SdistWithGoSources,
        "build_py": BuildGopyOnBuildPy,
        **({"editable_wheel": BuildGopyOnEditableWheel} if _editable_wheel is not None else {}),
    },
)
