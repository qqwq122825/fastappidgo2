#!/usr/bin/env python3
"""Offline deployment ZIP validation. Never installs, executes ELF, reads host
.env files, starts services, calls a provider, or changes network/user state.

Usage: python3 deploy/tests/test-packaging.py --zip /absolute/release.zip
       python3 deploy/tests/test-packaging.py --self-test
"""
from __future__ import annotations

import argparse
import configparser
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import stat
import struct
import subprocess
import tempfile
import unittest
import zipfile

PREFIX = "proxyflow/"
REQUIRED = {
    "install.sh", "run.sh", "stop.sh", "rollback.sh", "serve.sh", "proxyflow.service",
    "proxyflow.env.example", "VERSION", "MANIFEST.sha256",
    "bin/linux-amd64/proxyflow", "bin/linux-arm64/proxyflow",
}
SCRIPTS = ("install.sh", "run.sh", "stop.sh", "rollback.sh", "serve.sh")
MACHINES = {"linux-amd64": 62, "linux-arm64": 183}
MAX_FILE = 64 * 1024 * 1024
MAX_TOTAL = 256 * 1024 * 1024


class InvalidPackage(Exception):
    """A safe validation error: no file contents or secrets in its message."""


def require(condition: bool, message: str) -> None:
    if not condition:
        raise InvalidPackage(message)


def safe_relative(name: str, *, directory: bool = False) -> str:
    require("\\" not in name and "\x00" not in name, "unsafe ZIP/manifest path")
    require(not name.startswith("/"), "absolute ZIP/manifest path")
    value = name[:-1] if directory and name.endswith("/") else name
    parts = value.split("/")
    require(all(p not in ("", ".", "..") for p in parts), "noncanonical or traversing ZIP/manifest path")
    require(not re.match(r"^[A-Za-z]:", value), "Windows absolute ZIP/manifest path")
    return str(PurePosixPath(value))


def check_elf(data: bytes, machine: int) -> dict:
    require(len(data) >= 64 and data[:4] == b"\x7fELF", "binary is not ELF")
    require(data[4] == 2 and data[5] == 1 and data[6] == 1, "binary is not ELF64 little-endian version1")
    require(data[7] in (0, 3), "binary ELF OS ABI is not Linux/SysV compatible")
    kind, actual = struct.unpack_from("<HH", data, 16)
    require(kind in (2, 3), "binary ELF is not executable or PIE")
    require(actual == machine, "binary architecture does not match its directory")
    require(struct.unpack_from("<I", data, 20)[0] == 1, "binary ELF header version is invalid")
    entry, phoff = struct.unpack_from("<QQ", data, 24)
    ehsize, phsize, phnum = struct.unpack_from("<HHH", data, 52)
    require(entry != 0 and ehsize >= 64, "binary ELF entry/header is invalid")
    require(phnum > 0 and phsize >= 56, "binary ELF program headers are missing")
    require(phoff >= 64 and phoff + phsize * phnum <= len(data), "binary ELF program-header table exceeds file")
    types = [struct.unpack_from("<I", data, phoff + i * phsize)[0] for i in range(phnum)]
    require(1 in types, "binary ELF has no LOAD segment")
    require(3 not in types, "binary requires a dynamic ELF interpreter; static build expected")
    return {"elf_class": 64, "endianness": "little", "machine": actual,
            "elf_type": kind, "program_headers": phnum, "pt_interp_present": False,
            "executed": False}


def check_script_guards(files: dict) -> dict:
    """Static contract checks only, not executed fault-injection coverage."""
    install = files["install.sh"][1].decode("utf-8", errors="replace")
    rollback = files["rollback.sh"][1].decode("utf-8", errors="replace")
    run = files["run.sh"][1].decode("utf-8", errors="replace")
    root_guard = re.search(r'\[\s*"\$\(id -u\)"\s+-ne\s+0\s*\]', run)
    source_env = run.find(". ./proxyflow.env")
    require(root_guard is not None and source_env > root_guard.start(),
            "run.sh must reject root before sourcing runtime configuration")
    trap_pos = install.find("trap recover_and_cleanup EXIT")
    unit_write = install.find('install -m 0644 -o root -g root ./proxyflow.service "$UNIT"')
    switch_pos = install.find('\nset_link "$RELEASE" "$BASE/current"')
    require(trap_pos >= 0 and unit_write > trap_pos and switch_pos > trap_pos,
            "install recovery guard must precede unit/pointer changes")
    body_match = re.search(r'recover_and_cleanup\(\)\s*\{(.*?)\n\}', install, re.S)
    body = body_match.group(1) if body_match else ""
    for expected in ('set +e', 'set_link "$OLD" "$BASE/current"',
                     'set_link "$OLD_PREVIOUS" "$BASE/previous"',
                     'cp -p "$GUARD/unit" "$UNIT"', 'systemctl daemon-reload',
                     '"$WAS_ACTIVE"', 'systemctl restart proxyflow'):
        require(expected in body, "install recovery guard is missing required restore action")
    require('cd "$RELEASE" && sha256sum --check --status MANIFEST.sha256' in install,
            "existing release reuse must verify real file hashes")
    trap_pos = rollback.find("trap recover EXIT")
    switch_pos = rollback.find('\nset_link "$PREVIOUS" "$BASE/current"')
    require(trap_pos >= 0 and switch_pos > trap_pos,
            "rollback recovery guard must precede pointer change")
    body_match = re.search(r'recover\(\)\s*\{(.*?)\n\}', rollback, re.S)
    body = body_match.group(1) if body_match else ""
    for expected in ('set_link "$OLD" "$BASE/current"',
                     'set_link "$PREVIOUS" "$BASE/previous"', '"$WAS_ACTIVE"'):
        require(expected in body, "rollback recovery guard is missing required restore action")
    return {"run_root_rejected_before_env_source": True,
            "install_recovery_guard_before_unit_and_pointer_changes": True,
            "install_restores_old_unit_pointers_and_active_state": True,
            "existing_release_file_hashes_verified": True,
            "rollback_recovery_guard_before_pointer_change": True,
            "validation_kind": "static assertions; no installation/fault paths executed"}


def validate(path: Path) -> dict:
    require(path.is_file(), "ZIP file is missing")
    checked = {"zip": str(path.resolve()), "zip_sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
               "offline_only": True, "binaries_executed": False, "installation_performed": False}
    with zipfile.ZipFile(path) as archive:
        members = archive.infolist()
        require(len(members) <= 200, "ZIP has too many entries")
        names = set()
        files = {}
        total = 0
        for info in members:
            canonical = safe_relative(info.filename, directory=info.is_dir())
            require(info.filename.startswith(PREFIX), "ZIP entry is outside proxyflow top directory")
            require(canonical not in names, "duplicate ZIP path")
            names.add(canonical)
            require(not info.flag_bits & 1, "encrypted ZIP entries are unsupported")
            mode = info.external_attr >> 16
            kind = stat.S_IFMT(mode)
            require(kind in (0, stat.S_IFREG, stat.S_IFDIR), "ZIP has symlink or special-file entry")
            require(not mode & 0o7000, "ZIP entry has dangerous special permission bits")
            require(not mode & 0o002, "ZIP entry is world-writable")
            parts = canonical.split("/")
            base = parts[-1].lower()
            require(base not in (".env", ".env.local", "proxyflow.env"), "ZIP contains a runtime/secret environment file")
            require(base not in (".ds_store", "id_rsa", "id_ed25519") and ".git" not in parts,
                    "ZIP contains a private key or development metadata")
            require(not any(p.lower() in ("__macosx", "logs", "runtime") for p in parts),
                    "ZIP contains development/runtime state")
            require(not base.endswith((".pid", ".log")), "ZIP contains runtime pid/log state")
            if info.is_dir():
                continue
            require(info.file_size <= MAX_FILE, "ZIP member exceeds offline-validation size limit")
            total += info.file_size
            require(total <= MAX_TOTAL, "ZIP uncompressed size exceeds offline-validation limit")
            data = archive.read(info)  # No extraction; ZipFile verifies member CRC.
            files[canonical.removeprefix(PREFIX)] = (info, data)
        require(REQUIRED.issubset(files), "ZIP is missing a required deployment file")
        require(any(Path(name).name.lower().startswith("readme") for name in files), "ZIP is missing deployment README")
        require(all(not name.startswith(("/", "../")) for name in files), "invalid relative package path")

        manifest_raw = files["MANIFEST.sha256"][1]
        try:
            manifest = manifest_raw.decode("utf-8-sig")
        except UnicodeDecodeError:
            raise InvalidPackage("manifest is not UTF-8") from None
        declared = {}
        for line in manifest.splitlines():
            if not line.strip() or line.startswith("#"):
                continue
            match = re.fullmatch(r"([0-9a-fA-F]{64})[ \t]+\*?(.+)", line)
            require(match is not None, "manifest line is not SHA256SUMS format")
            digest, member = match.groups()
            if member.startswith("./"):
                member = member[2:]
            member = safe_relative(member)
            if member.startswith(PREFIX):
                member = member.removeprefix(PREFIX)
            require(member != "MANIFEST.sha256", "manifest must not hash itself")
            require(member not in declared, "manifest has duplicate path")
            require(member in files, "manifest references an absent file")
            require(hashlib.sha256(files[member][1]).hexdigest() == digest.lower(), "manifest SHA256 mismatch")
            declared[member] = digest.lower()
        require(set(declared) == set(files) - {"MANIFEST.sha256"}, "manifest does not cover every package file exactly once")
        checked["manifest_verified_files"] = len(declared)
        checked["uncompressed_bytes"] = total
        checked["binary_headers"] = {}
        for architecture, machine in MACHINES.items():
            name = f"bin/{architecture}/proxyflow"
            info, data = files[name]
            require(bool((info.external_attr >> 16) & 0o111), "binary is not marked executable")
            checked["binary_headers"][architecture] = check_elf(data, machine)

        checked["shell_syntax"] = {}
        with tempfile.TemporaryDirectory(prefix="proxyflow-packaging-") as temp:
            for script in SCRIPTS:
                info, data = files[script]
                require(bool((info.external_attr >> 16) & 0o111), "deployment script is not marked executable")
                require(data.startswith(b"#!/"), "deployment script is missing a shebang")
                require(b"\r\n" not in data, "deployment shell script has CRLF line endings")
                require(b"passwordreal" not in data.lower(), "deployment text contains forbidden real-secret sentinel")
                target = Path(temp, script)
                target.write_bytes(data)
                result = subprocess.run(["/bin/sh", "-n", str(target)], capture_output=True,
                                        env={"PATH": "/usr/bin:/bin", "LC_ALL": "C"}, timeout=10)
                require(result.returncode == 0, "deployment script failed sh -n")
                checked["shell_syntax"][script] = {"command": "sh -n (temporary copy)", "exit_status": 0, "executed": False}

        for name, (_, data) in files.items():
            if name.startswith("bin/"):
                continue
            require(b"passwordreal" not in data.lower(), "package text contains forbidden real-secret sentinel")
        try:
            unit_text = files["proxyflow.service"][1].decode("utf-8")
            parser = configparser.RawConfigParser(strict=False)
            parser.read_string(unit_text)
            user = parser.get("Service", "User", fallback="").strip()
            nofile = parser.getint("Service", "LimitNOFILE", fallback=0)
        except (UnicodeDecodeError, configparser.Error):
            raise InvalidPackage("systemd unit is invalid UTF-8/INI") from None
        require(bool(user) and user not in ("root", "0"), "systemd service must have an explicit non-root User")
        require(bool(parser.get("Service", "ExecStart", fallback="").strip()), "systemd unit has no ExecStart")
        require(nofile >= 65535, "systemd unit open-file limit must be at least 65535")
        serve = files["serve.sh"][1].decode("utf-8", errors="replace")
        require(bool(re.search(r"exec[^\n]+[ \t]-addr[ \t]+127\.0\.0\.1:18080(?:[ \t\r\n]|$)", serve)), "serve.sh has no fixed loopback18080 exec")
        checked["loopback_default"] = "127.0.0.1:18080 (serve.sh explicit exec flag)"
        checked["systemd_unit"] = {"explicit_nonroot_user": user, "limit_nofile": nofile, "executed": False,
                                   "requires_manual_semantic_review": True}
        require(bool(re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+-]{0,79}\n?", files["VERSION"][1].decode("ascii", errors="replace"))),
                "VERSION is not a safe single release identifier")
        checked["script_guard_contract"] = check_script_guards(files)
        checked["security_scope"] = [
            "No host .env or .env.local was read. Runtime .env/.env.local/proxyflow.env entries are forbidden in the ZIP.",
            "No script was executed; only sh -n parsing. No Linux binary was executed on this host.",
            "No systemctl, useradd, sudo, network/proxy API or health HTTP call was performed.",
            "Filename checks and a known real-secret sentinel are not a universal secret scanner. Manually review build inputs for hardcoded secrets.",
            "Loopback defaults, environment retention, permissions, PID/executable ownership, symlink upgrade/rollback and idempotence need separate script semantic review.",
        ]
    checked["result"] = "PASS"
    return checked


def fake_elf(machine: int) -> bytes:
    data = bytearray(120)
    data[:7] = b"\x7fELF\x02\x01\x01"
    struct.pack_into("<HHI", data, 16, 2, machine, 1)
    struct.pack_into("<QQ", data, 24, 0x400000, 64)
    struct.pack_into("<HHH", data, 52, 64, 56, 1)
    struct.pack_into("<I", data, 64, 1)
    return bytes(data)


def fixture_zip(path: Path, *, extra=None, corrupt=False, arm_machine=183, bad_script=False, overrides=None) -> None:
    values = {name: b"#!/bin/sh\nexit 0\n" for name in SCRIPTS}
    values["serve.sh"] = b"#!/bin/sh\nexec ./bin/linux-amd64/proxyflow -addr 127.0.0.1:18080\n"
    values["run.sh"] = b'#!/bin/sh\n[ "$(id -u)" -ne 0 ] || exit 2\n. ./proxyflow.env\n'
    values["install.sh"] = b'''#!/bin/sh
recover_and_cleanup() {
 set +e
 set_link "$OLD" "$BASE/current"
 set_link "$OLD_PREVIOUS" "$BASE/previous"
 cp -p "$GUARD/unit" "$UNIT"
 systemctl daemon-reload
 if [ "$WAS_ACTIVE" -eq 1 ]; then systemctl restart proxyflow; fi
}
(cd "$RELEASE" && sha256sum --check --status MANIFEST.sha256)
trap recover_and_cleanup EXIT
install -m 0644 -o root -g root ./proxyflow.service "$UNIT"
set_link "$RELEASE" "$BASE/current"
'''
    values["rollback.sh"] = b'''#!/bin/sh
recover() {
 set_link "$OLD" "$BASE/current"
 set_link "$PREVIOUS" "$BASE/previous"
 if [ "$WAS_ACTIVE" -eq 1 ]; then systemctl restart proxyflow; fi
}
trap recover EXIT
set_link "$PREVIOUS" "$BASE/current"
'''
    if overrides:
        values.update(overrides)
    if bad_script:
        values["install.sh"] = b"#!/bin/sh\nif broken\n"
    values.update({"VERSION": b"1.0.0\n", "README.md": b"offline test fixture\n",
                   "proxyflow.env.example": b"ADDR=127.0.0.1:18080\n",
                   "proxyflow.service": b"[Service]\nUser=proxyflow\nExecStart=/opt/proxyflow/current/run.sh\nLimitNOFILE=65535\n",
                   "bin/linux-amd64/proxyflow": fake_elf(62), "bin/linux-arm64/proxyflow": fake_elf(arm_machine)})
    manifest = "".join(f"{hashlib.sha256(data).hexdigest()}  {name}\n" for name, data in values.items())
    if corrupt:
        values["VERSION"] = b"1.0.1\n"
    values["MANIFEST.sha256"] = manifest.encode()
    with zipfile.ZipFile(path, "w") as archive:
        for name, data in values.items():
            info = zipfile.ZipInfo(PREFIX + name)
            info.create_system = 3
            info.external_attr = (stat.S_IFREG | (0o755 if name in SCRIPTS or name.startswith("bin/") else 0o644)) << 16
            archive.writestr(info, data)
        if extra:
            info, data = extra
            archive.writestr(info, data)


class OfflineSelfTests(unittest.TestCase):
    def fixture(self, **kwargs):
        directory = tempfile.TemporaryDirectory(prefix="proxyflow-validator-test-")
        self.addCleanup(directory.cleanup)
        path = Path(directory.name, "release.zip")
        fixture_zip(path, **kwargs)
        return path

    def test_valid_archive_and_both_machines(self):
        result = validate(self.fixture())
        self.assertEqual(result["result"], "PASS")
        self.assertEqual(result["manifest_verified_files"], 11)
        self.assertFalse(result["binaries_executed"])

    def test_manifest_mismatch(self):
        with self.assertRaisesRegex(InvalidPackage, "SHA256 mismatch"):
            validate(self.fixture(corrupt=True))

    def test_wrong_machine(self):
        with self.assertRaisesRegex(InvalidPackage, "architecture"):
            validate(self.fixture(arm_machine=62))

    def test_shell_syntax_is_not_executed(self):
        with self.assertRaisesRegex(InvalidPackage, "sh -n"):
            validate(self.fixture(bad_script=True))

    def test_traversal_secret_symlink_and_duplicate(self):
        for name in ("proxyflow/../escape", "/absolute", "proxyflow/.env.local", "proxyflow/proxyflow.env"):
            with self.subTest(name=name), self.assertRaises(InvalidPackage):
                validate(self.fixture(extra=(zipfile.ZipInfo(name), b"do not read")))
        info = zipfile.ZipInfo("proxyflow/link")
        info.create_system = 3
        info.external_attr = (stat.S_IFLNK | 0o777) << 16
        with self.assertRaisesRegex(InvalidPackage, "symlink"):
            validate(self.fixture(extra=(info, b"../outside")))
        with self.assertRaisesRegex(InvalidPackage, "duplicate"):
            validate(self.fixture(extra=(zipfile.ZipInfo(PREFIX + "VERSION"), b"different")))

    def test_missing_root_or_recovery_guard_is_rejected(self):
        with self.assertRaisesRegex(InvalidPackage, "reject root"):
            validate(self.fixture(overrides={"run.sh": b"#!/bin/sh\n. ./proxyflow.env\n"}))
        with self.assertRaisesRegex(InvalidPackage, "recovery guard"):
            validate(self.fixture(overrides={"install.sh": b"#!/bin/sh\nexit 0\n"}))

    def test_dynamic_interpreter_is_rejected(self):
        data = bytearray(fake_elf(62))
        struct.pack_into("<I", data, 64, 3)
        with self.assertRaises(InvalidPackage):
            check_elf(bytes(data), 62)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--zip", type=Path, help="deployment ZIP to validate without executing anything")
    parser.add_argument("--self-test", action="store_true", help="run isolated offline validator fixtures")
    args = parser.parse_args()
    if args.self_test:
        result = unittest.TextTestRunner(verbosity=2).run(unittest.defaultTestLoader.loadTestsFromTestCase(OfflineSelfTests))
        return 0 if result.wasSuccessful() else 1
    if args.zip is None:
        parser.error("--zip is required unless --self-test is selected")
    try:
        result = validate(args.zip)
    except (InvalidPackage, zipfile.BadZipFile, OSError, subprocess.TimeoutExpired) as error:
        # Only validator-generated generic messages are printed; never raw
        # archive data, host environment values, shell stderr, or file contents.
        reason = str(error) if isinstance(error, InvalidPackage) else type(error).__name__
        print(json.dumps({"result": "FAIL", "reason": reason, "offline_only": True}))
        return 1
    print(json.dumps(result, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
