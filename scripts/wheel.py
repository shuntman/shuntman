#!/usr/bin/env python3
"""Write a PyPI wheel for each of a release's archives, one per platform: the archive's own
binary, so pip, pipx and uv install the binary the release attested.

Usage: python3 -I scripts/wheel.py OUT_DIR shuntman_<version>_<system>.tar.gz...

The wheel puts `shuntman` in the environment's scripts directory and carries the archive's license
files. The Linux binaries are static (CGO_ENABLED=0), so one wheel serves glibc and musl systems; a
macOS wheel's tag names the oldest macOS that the binary itself declares. Python standard library
only.
"""

import base64
import hashlib
import os
import re
import struct
import sys
import tarfile
import zipfile

PLATFORMS = {
    "darwin_amd64": "macosx_{}_0_x86_64",
    "darwin_arm64": "macosx_{}_0_arm64",
    "linux_amd64": "manylinux_2_17_x86_64.manylinux2014_x86_64.musllinux_1_1_x86_64",
    "linux_arm64": "manylinux_2_17_aarch64.manylinux2014_aarch64.musllinux_1_1_aarch64",
}
SUMMARY = "Self-hosted GitHub Actions runners for private repos, on the machines you already own"
DESCRIPTION = """# shuntman

{summary}.

This package holds the `shuntman` binary of the GitHub release v{version}, taken from the release's
own checksummed archive. `uvx shuntman version` runs it; the pool itself is installed with
`install.sh`, as the README at https://github.com/shuntman/shuntman says.
"""
LICENSES = ["LICENSE", "THIRD_PARTY_LICENSES.md"]
CLASSIFIERS = [
    "Development Status :: 5 - Production/Stable",
    "Environment :: Console",
    "Intended Audience :: Developers",
    "Operating System :: MacOS",
    "Operating System :: POSIX :: Linux",
    "Programming Language :: Go",
    "Topic :: Software Development :: Build Tools",
    "Topic :: System :: Distributed Computing",
]
KEYWORDS = [
    "github-actions",
    "self-hosted-runner",
    "ci",
    "continuous-integration",
    "docker",
    "homelab",
    "wsl2",
]


def digest(data):
    return base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode()


def macos_major(binary):
    """The major version of the oldest macOS the Mach-O binary runs on (LC_BUILD_VERSION minos)."""
    magic, _, _, _, ncmds, _, _, _ = struct.unpack_from("<8I", binary)
    offset = 32
    for _ in range(ncmds if magic == 0xFEEDFACF else 0):
        cmd, size = struct.unpack_from("<2I", binary, offset)
        if cmd == 0x32:  # LC_BUILD_VERSION: platform, then minos as X.Y.Z in nibbles xxxx.yy.zz
            minos = struct.unpack_from("<I", binary, offset + 12)[0]
            if minos & 0xFFFF:
                sys.exit(f"wheel.py: macOS minimum {minos >> 16}.{minos >> 8 & 0xFF} is not X.0")
            return minos >> 16
        offset += size
    sys.exit("wheel.py: no LC_BUILD_VERSION in the macOS binary")


def wheel(archive, out_dir):
    # Final versions only: a pre-release (1.1.0-rc.1) has no wheel, and the workflow skips PyPI.
    match = re.fullmatch(r"shuntman_(\d+\.\d+\.\d+)_(\w+)\.tar\.gz", os.path.basename(archive))
    if not match or match[2] not in PLATFORMS:
        sys.exit(f"wheel.py: not a release archive: {archive}")
    version, system = match[1], match[2]
    with tarfile.open(archive) as tar:
        member = {name: tar.extractfile(name).read() for name in ["shuntman", *LICENSES]}
    platform = PLATFORMS[system]
    if system.startswith("darwin"):
        platform = platform.format(macos_major(member["shuntman"]))
    info = f"shuntman-{version}.dist-info"
    metadata = "".join(
        [
            "Metadata-Version: 2.4\nName: shuntman\n",
            f"Version: {version}\nSummary: {SUMMARY}\nLicense-Expression: MIT AND Apache-2.0 AND BSD-3-Clause\n",
            "".join(f"License-File: {name}\n" for name in LICENSES),
            "".join(f"Classifier: {name}\n" for name in CLASSIFIERS),
            f"Keywords: {','.join(KEYWORDS)}\n",
            "Project-URL: Homepage, https://github.com/shuntman/shuntman\n",
            "Project-URL: Source, https://github.com/shuntman/shuntman\n",
            "Project-URL: Changelog, https://github.com/shuntman/shuntman/releases\n",
            "Project-URL: Issues, https://github.com/shuntman/shuntman/issues\n",
            "Description-Content-Type: text/markdown\n\n",
            DESCRIPTION.format(summary=SUMMARY, version=version),
        ]
    ).encode()
    tag = f"py3-none-{platform}"
    tags = "".join(f"Tag: py3-none-{p}\n" for p in platform.split("."))
    wheel_file = f"Wheel-Version: 1.0\nGenerator: shuntman\nRoot-Is-Purelib: false\n{tags}"
    files = [
        (f"shuntman-{version}.data/scripts/shuntman", member["shuntman"], 0o755),
        *((f"{info}/licenses/{name}", member[name], 0o644) for name in LICENSES),
        (f"{info}/METADATA", metadata, 0o644),
        (f"{info}/WHEEL", wheel_file.encode(), 0o644),
    ]
    record = "".join(f"{path},sha256={digest(data)},{len(data)}\n" for path, data, _ in files)
    record += f"{info}/RECORD,,\n"
    files.append((f"{info}/RECORD", record.encode(), 0o644))
    path = os.path.join(out_dir, f"shuntman-{version}-{tag}.whl")
    with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as whl:
        for name, data, mode in files:
            entry = zipfile.ZipInfo(name, date_time=(1980, 1, 1, 0, 0, 0))
            entry.external_attr = (0o100000 | mode) << 16
            entry.compress_type = zipfile.ZIP_DEFLATED
            whl.writestr(entry, data)
    print(path)


if __name__ == "__main__":
    if len(sys.argv) < 3:
        sys.exit(__doc__)
    for system in PLATFORMS:
        if not any(archive.endswith(f"_{system}.tar.gz") for archive in sys.argv[2:]):
            sys.exit(f"wheel.py: no archive for {system}")
    os.makedirs(sys.argv[1], exist_ok=True)
    for archive in sys.argv[2:]:
        wheel(archive, sys.argv[1])
