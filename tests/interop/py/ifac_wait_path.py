#!/usr/bin/env python3
"""IFAC variant of wait_path.py (network_name, passphrase, ifac_size)."""

import os
import sys
import tempfile
import time

_reticulum_path = os.environ.get("RETICULUM_PATH")
if _reticulum_path:
    sys.path.insert(0, os.path.abspath(_reticulum_path))

import RNS
RNS.Transport.DESTINATION_VALUE = float(os.environ.get("DEST_VALUE", "8"))
RNS.Transport.DESTINATION_COST = float(os.environ.get("DEST_COST", "8"))



def main() -> int:
    listen_port = int(os.environ["INTEROP_LISTEN_PORT"])
    forward_port = int(os.environ["INTEROP_FORWARD_PORT"])
    no_ifac = os.environ.get("INTEROP_NO_IFAC") == "1"
    expect_absent = os.environ.get("INTEROP_EXPECT_ABSENT") == "1"
    wait_s = float(os.environ.get("INTEROP_WAIT_SECONDS", "60"))
    netname = os.environ.get("INTEROP_NETNAME", "")
    netkey = os.environ.get("INTEROP_NETKEY", "")
    ifac_size_bytes = int(os.environ.get("INTEROP_IFAC_SIZE", "16"))
    ifac_size_bits = ifac_size_bytes * 8
    go_hash_hex = os.environ["INTEROP_GO_DEST_HASH"].strip()
    go_hash = bytes.fromhex(go_hash_hex)
    if not no_ifac and (netname == "" and netkey == ""):
        sys.stderr.write("INTEROP_NETNAME or INTEROP_NETKEY is required unless INTEROP_NO_IFAC=1\n")
        return 2

    cfg_dir = os.environ.get("INTEROP_CONFIG_DIR")
    if not cfg_dir:
        cfg_dir = tempfile.mkdtemp(prefix="rns_ifac_")

    lines = [
        "[reticulum]",
        "enable_transport = false",
        "share_instance = no",
        "loglevel = 4",
        "",
        "[interfaces]",
        "",
        "[[interop_ifac_udp]]",
        "type = UDPInterface",
        "enabled = yes",
        "listen_ip = 127.0.0.1",
        f"listen_port = {listen_port}",
        "forward_ip = 127.0.0.1",
        f"forward_port = {forward_port}",
    ]
    if not no_ifac:
        if netname:
            lines.append(f"network_name = {netname}")
        if netkey:
            lines.append(f"passphrase = {netkey}")
        lines.append(f"ifac_size = {ifac_size_bits}")
    lines.append("")

    config_path = os.path.join(cfg_dir, "config")
    with open(config_path, "w", encoding="utf-8") as f:
        f.write("\n".join(lines))

    RNS.Reticulum(cfg_dir)

    sys.stdout.write("READY\n")
    sys.stdout.flush()

    deadline = time.time() + wait_s
    while time.time() < deadline:
        if RNS.Transport.has_path(go_hash):
            if expect_absent:
                sys.stdout.write("SEEN\n")
                sys.stdout.flush()
                return 1
            sys.stdout.write("OK\n")
            sys.stdout.flush()
            return 0
        RNS.Transport.request_path(go_hash)
        time.sleep(0.15)

    if expect_absent:
        sys.stdout.write("ABSENT\n")
        sys.stdout.flush()
        return 0
    sys.stderr.write("timeout waiting for path to Go destination over IFAC\n")
    return 1


if __name__ == "__main__":
    sys.exit(main())
