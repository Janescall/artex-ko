"""Build-time install of the ARTEX security CLI set: pinned releases, checksum-verified.

ProjectDiscovery tools reuse install_tools.install (checksums file + SHA-256 check).
ffuf ships as tar.gz, so it has its own verified extractor. Wordlists are a small,
pinned SecLists subset whose SHA-256 values are fixed here.
"""
import argparse
import hashlib
import io
import platform
import sys
import tarfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from install_tools import download, install  # noqa: E402

PD_TOOLS = {
    "nuclei": "3.11.1",
    "httpx": "1.13.1",
    "katana": "1.9.0",
    "subfinder": "2.17.0",
    "dnsx": "1.3.1",
}
FFUF_VERSION = "2.3.0"
SECLISTS_TAG = "2026.2"
WORDLISTS = {
    "Discovery/Web-Content/common.txt": "47fb86ca6fb3f97e5491161581900d6d99851fb16764eacddf16aa85617c956a",
    "Discovery/Web-Content/raft-small-words.txt": "1aadf7dafde5ca68f5e5160c9206f7be6f6fc701775cdea30ba01bbb6d8db8ad",
    "Discovery/Web-Content/burp-parameter-names.txt": "91f7e457415ffd0e4278d13887804036b62240a135a022a6fd6e831a7151899f",
    "Discovery/Web-Content/api/api-endpoints.txt": "7860e451bec345a022018a4f76c820d2e7e130df480e31b80dc35dda06762a46",
    "Discovery/DNS/subdomains-top1million-5000.txt": "e331367c140298cb179114fdeefa78f58f696219f0dec017a28bb79487cfcf19",
}


def install_ffuf(arch, bin_dir):
    base = f"https://github.com/ffuf/ffuf/releases/download/v{FFUF_VERSION}"
    filename = f"ffuf_{FFUF_VERSION}_linux_{arch}.tar.gz"
    expected = None
    for line in download(f"{base}/ffuf_{FFUF_VERSION}_checksums.txt").decode("utf-8").splitlines():
        parts = line.split()
        if len(parts) == 2 and parts[1].lstrip("*") == filename:
            expected = parts[0].lower()
    if not expected:
        raise ValueError(f"release checksum missing for {filename}")
    archive = download(f"{base}/{filename}")
    if hashlib.sha256(archive).hexdigest() != expected:
        raise ValueError(f"release checksum mismatch for {filename}")
    with tarfile.open(fileobj=io.BytesIO(archive), mode="r:gz") as tar:
        data = tar.extractfile(tar.getmember("ffuf")).read()
    out = bin_dir / "ffuf"
    out.write_bytes(data)
    out.chmod(0o755)


def install_wordlists(wl_dir):
    wl_dir.mkdir(parents=True, exist_ok=True)
    for path, expected in WORDLISTS.items():
        content = download(f"https://raw.githubusercontent.com/danielmiessler/SecLists/{SECLISTS_TAG}/{path}")
        if hashlib.sha256(content).hexdigest() != expected:
            raise ValueError(f"wordlist checksum mismatch for {path}")
        (wl_dir / Path(path).name).write_bytes(content)


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--arch", default="")
    p.add_argument("--out", required=True)
    args = p.parse_args()
    arch = args.arch or {"aarch64": "arm64", "x86_64": "amd64"}.get(platform.machine(), "")
    if arch not in ("arm64", "amd64"):
        raise ValueError("only linux amd64 and arm64 are supported")
    out = Path(args.out)
    bin_dir = out / "bin"
    bin_dir.mkdir(parents=True, exist_ok=True)
    for name, version in PD_TOOLS.items():
        install(name, version, arch, bin_dir)
    install_ffuf(arch, bin_dir)
    install_wordlists(out / "wordlists")


if __name__ == "__main__":
    main()
