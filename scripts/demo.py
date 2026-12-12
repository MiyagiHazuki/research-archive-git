"""Run a real, disposable ragd + ragctl + rag round trip over loopback."""

import json
import os
import re
import secrets
import signal
import subprocess
import sys
import tempfile
import time
from pathlib import Path

BIN = Path(__file__).resolve().parents[1] / "bin"


def run_demo(base):
    if not hasattr(os, "getegid") or sys.platform != "linux":
        raise RuntimeError("Run the demo on Linux or in WSL2.")
    # The daemon, admin CLI and client share no settings with an installed service.
    env = {"HOME": str(base), "XDG_STATE_HOME": str(base / "state"), "LANG": "C"}
    volume = base / "blocks"
    volume.mkdir(mode=0o700)
    volume_id = secrets.token_hex(16)
    (volume / ".rag-volume-v1-id").write_text(volume_id + "\n")
    subprocess.run(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-nodes",
            "-days",
            "1",
            "-subj",
            "/CN=localhost",
            "-addext",
            "subjectAltName=IP:127.0.0.1",
            "-keyout",
            "key.pem",
            "-out",
            "cert.pem",
        ],
        cwd=base,
        env=env,
        check=True,
        timeout=15,
        stderr=subprocess.PIPE,
    )
    args = [
        BIN / "ragd",
        "--db",
        base / "metadata.db",
        "--socket",
        base / "admin.sock",
        "--admin-gid",
        str(os.getegid()),
        "--data-dir",
        volume,
        "--volume-id",
        volume_id,
        "--https-listen",
        "127.0.0.1:0",
        "--tls-cert",
        base / "cert.pem",
        "--tls-key",
        base / "key.pem",
    ]
    log = base / "daemon.log"
    with log.open("w") as output:
        daemon = subprocess.Popen(args, cwd=base, env=env, stdout=output, stderr=output)
    try:
        deadline = time.monotonic() + 10
        while daemon.poll() is None and time.monotonic() < deadline:
            lines = log.read_text()
            address = re.search(
                r'https listening" address="?(127\.0\.0\.1:[0-9]+)"?\s', lines
            )
            if address and 'msg="admin socket listening"' in lines:
                exercise(base, env, address.group(1))
                return
            time.sleep(0.05)
        raise RuntimeError(
            "ragd could not start. Run on Linux with a private, writable /tmp."
        )
    finally:
        daemon.terminate()
        try:
            daemon.wait(timeout=10)
        except subprocess.TimeoutExpired:
            daemon.kill()
            daemon.wait()


def exercise(base, env, address):
    def cli(binary, *args):
        flags = (
            ["--socket", base / "admin.sock"]
            if binary == "ragctl"
            else ["--config", base / "rag.toml"]
        )
        result = subprocess.run(
            [BIN / binary, *flags, "--json", *args],
            cwd=base,
            env=env,
            capture_output=True,
            check=False,  # Decode the CLI error envelope, never print the raw response.
            timeout=20,
        )
        try:
            reply = json.loads(result.stdout)
        except (ValueError, UnicodeError) as err:
            raise RuntimeError(f"{binary} {args[0]} returned invalid JSON") from err
        if result.returncode or not reply["ok"]:
            raise RuntimeError(f"{binary} {args[0]}: {reply['error']['code']}")
        return reply["data"]

    def rag(*args):
        return cli("rag", *args)

    cli("ragctl", "user", "create", "demo", "--quota", "64MiB")
    token = cli("ragctl", "token", "issue", "demo", "--scope", "repo:read,repo:write")
    (base / "demo.token").write_text(token["token"] + "\n")
    (base / "rag.toml").write_text(
        f'[remotes.demo]\nurl = "https://{address}"\ntoken_file = "demo.token"\nca_file = "cert.pem"\n'
    )
    rag("config", "validate")
    repo = rag("repo", "create", "measurements")["id"]
    source = base / "source"
    source.mkdir()
    sample = source / "sample.csv"
    sample.write_text("time,value\n1,7\n")
    (source / "raw.bin").write_bytes(b"\x01\x02\x03\x04" * (1 << 18))
    rag("init", repo, "source")
    first = rag("push", "source", "-m", "Initial measurements")["head"]
    used = rag("quota")["used_bytes"]
    rag("clone", repo, "copy")
    print(f"1  Saved {first[:12]} and cloned it into a second directory.")
    sample.write_text("time,value\n1,7\n2,9\n")
    second = rag("push", "source", "-m", "Add a reading")["head"]
    delta = rag("quota")["used_bytes"] - used
    if first == second or delta != sample.stat().st_size:
        raise RuntimeError("Unexpected version or storage usage")
    print(
        f"2  Saved {second[:12]}. Reused raw.bin (1 MiB); quota grew by {delta} bytes."
    )
    rag("pull", "copy")
    rag("export", repo, first, "original")
    if (
        (base / "copy/sample.csv").read_bytes() != sample.read_bytes()
        or (base / "copy/raw.bin").read_bytes() != (source / "raw.bin").read_bytes()
        or (base / "original/sample.csv").read_text() != "time,value\n1,7\n"
        or (base / "original/raw.bin").read_bytes() != (source / "raw.bin").read_bytes()
    ):
        raise RuntimeError("Round-trip mismatch")
    print("3  Verified the latest copy and the original snapshot byte for byte.")


if __name__ == "__main__":
    os.umask(0o077)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    try:
        with tempfile.TemporaryDirectory(prefix="rag-demo-", dir="/tmp") as tmp:
            run_demo(Path(tmp))
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as exc:
        sys.exit(f"Local demo failed: {exc}")
    print("Done. The temporary server, files and credentials have been removed.")
