#!/usr/bin/env python3
import hashlib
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


INTEROP_APP = "interop_pygo"
INTEROP_ASPECT = "linksvc"


def write_config(cfg_dir: str, listen_port: int, forward_port: int) -> None:
    config_path = os.path.join(cfg_dir, "config")
    lines = [
        "[reticulum]",
        "enable_transport = false",
        "share_instance = no",
        "loglevel = 2",
        "",
        "[interfaces]",
        "",
        "[[interop_udp]]",
        "type = UDPInterface",
        "enabled = yes",
        "listen_ip = 127.0.0.1",
        f"listen_port = {listen_port}",
        "forward_ip = 127.0.0.1",
        f"forward_port = {forward_port}",
    ]
    netname = os.environ.get("INTEROP_NETNAME", "").strip()
    netkey = os.environ.get("INTEROP_NETKEY", "").strip()
    if netname or netkey:
        ifac_size_bytes = int(os.environ.get("INTEROP_IFAC_SIZE", "16"))
        lines.append(f"network_name = {netname}")
        lines.append(f"passphrase = {netkey}")
        lines.append(f"ifac_size = {ifac_size_bytes * 8}")
    lines.append("")
    with open(config_path, "w", encoding="utf-8") as f:
        f.write("\n".join(lines))


def client_connected(link):
    link.set_link_closed_callback(lambda _: None)
    mode = os.environ.get("INTEROP_LINK_MODE", "echo")

    if mode == "echo":

        def server_packet_received(message, packet):
            RNS.Packet(link, message).send()

        link.set_packet_callback(server_packet_received)
    elif mode == "channel":
        from RNS.Channel import MessageBase

        class EchoMsg(MessageBase):
            MSGTYPE = 0x0001

            def __init__(self, data=None):
                self.data = data if data is not None else b""

            def pack(self):
                return self.data

            def unpack(self, raw):
                self.data = raw

        ch = link.get_channel()
        ch.register_message_type(EchoMsg)

        def on_msg(message):
            if isinstance(message, EchoMsg):
                ch.send(EchoMsg(message.data))
                return True
            return False

        ch.add_message_handler(on_msg)

    elif mode == "buffer":
        ch = link.get_channel()
        expected = os.environ.get(
            "INTEROP_BUFFER_EXPECT", "interop-buffer-payload"
        ).encode("utf-8")
        state = {"reader": None, "chunks": [], "done": False}

        def on_ready(_length):
            if state["done"]:
                return
            r = state["reader"]
            while True:
                data = r.read(4096)
                if not data:
                    break
                state["chunks"].append(data)
            got = b"".join(state["chunks"])
            if got == expected:
                state["done"] = True
                sys.stdout.write("BUFFER_OK\n")
                sys.stdout.flush()

        state["reader"] = RNS.Buffer.create_reader(1, ch, ready_callback=on_ready)

    elif mode == "resource":

        def server_packet_received(message, packet):
            pass

        link.set_packet_callback(server_packet_received)
        link.set_resource_strategy(RNS.Link.ACCEPT_ALL)

        def on_resource_concluded(resource):
            if resource.status != RNS.Resource.COMPLETE:
                sys.stderr.write("resource not complete status=%s\n" % resource.status)
                sys.stderr.flush()
                return
            try:
                if hasattr(resource.data, "read"):
                    if hasattr(resource.data, "seek"):
                        resource.data.seek(0)
                    data = resource.data.read()
                else:
                    data = resource.data
                if isinstance(data, str):
                    data = data.encode("utf-8")
            except Exception as exc:
                sys.stderr.write("resource read: " + str(exc) + "\n")
                data = b""
            expected = os.environ.get(
                "INTEROP_RESOURCE_EXPECT", "interop-resource-payload"
            ).encode("utf-8")
            if data == expected:
                sys.stdout.write("RESOURCE_OK\n")
                if os.environ.get("INTEROP_PRINT_APP_FLAG", "0") == "1":
                    sys.stdout.write("RESOURCE_APP_FLAG %d\n" % (1 if getattr(resource, "app_flag", False) else 0))
                sys.stdout.flush()
            else:
                sys.stderr.write("resource data mismatch got %r\n" % (data,))
                sys.stderr.flush()

        link.set_resource_concluded_callback(on_resource_concluded)


def main() -> int:
    listen_port = int(os.environ["INTEROP_LISTEN_PORT"])
    forward_port = int(os.environ["INTEROP_FORWARD_PORT"])

    cfg_dir = os.environ.get("INTEROP_CONFIG_DIR")
    if not cfg_dir:
        cfg_dir = tempfile.mkdtemp(prefix="rns_interop_")

    write_config(cfg_dir, listen_port, forward_port)
    RNS.Reticulum(cfg_dir)

    identity = RNS.Identity()
    destination = RNS.Destination(
        identity,
        RNS.Destination.IN,
        RNS.Destination.SINGLE,
        INTEROP_APP,
        INTEROP_ASPECT,
    )
    destination.set_link_established_callback(client_connected)
    if os.environ.get("INTEROP_PROVE_ALL", "0") == "1":
        destination.set_proof_strategy(RNS.Destination.PROVE_ALL)

    req_path = os.environ.get("INTEROP_REQUEST_PATH", "").strip()
    reply_sha = ""
    if req_path:
        expect = os.environ.get("INTEROP_REQUEST_PAYLOAD", "ping").encode("utf-8")
        reply = os.environ.get("INTEROP_REQUEST_REPLY", "PONG_FROM_PY").encode("utf-8")
        reply_size = int(os.environ.get("INTEROP_REQUEST_REPLY_SIZE", "0"))
        no_reply = os.environ.get("INTEROP_REQUEST_NOREPLY", "0") == "1"
        if reply_size > 0:
            reply = os.urandom(reply_size)
            reply_sha = hashlib.sha256(reply).hexdigest()

        def response_generator(
            path, data, request_id, link_id, remote_identity, requested_at
        ):
            if data == expect:
                if no_reply:
                    return None
                return reply
            return b"BAD_PAYLOAD"

        destination.register_request_handler(
            path=req_path,
            response_generator=response_generator,
            allow=RNS.Destination.ALLOW_ALL,
        )

    h = destination.hash
    sys.stdout.write("READY\n")
    sys.stdout.write(h.hex() + "\n")
    if reply_sha:
        sys.stdout.write("REPLY_SHA256 " + reply_sha + "\n")
    sys.stdout.flush()

    destination.announce()

    while True:
        time.sleep(60.0)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit(0)
