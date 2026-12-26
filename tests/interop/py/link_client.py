#!/usr/bin/env python3
import hashlib
import os
import sys
import tempfile
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import interop_events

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
    with open(config_path, "w", encoding="utf-8") as f:
        f.write(
            "\n".join(
                [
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
                    "",
                ],
            ),
        )


def peer_destination(go_hash: bytes):
    identity = RNS.Identity.recall(go_hash)
    if identity is None:
        return None
    return RNS.Destination(
        identity,
        RNS.Destination.IN,
        RNS.Destination.SINGLE,
        INTEROP_APP,
        INTEROP_ASPECT,
    )


def main() -> int:
    listen_port = int(os.environ["INTEROP_LISTEN_PORT"])
    forward_port = int(os.environ["INTEROP_FORWARD_PORT"])
    go_hash_hex = os.environ["INTEROP_GO_DEST_HASH"].strip()
    go_hash = bytes.fromhex(go_hash_hex)
    mode = os.environ.get("INTEROP_LINK_CLIENT_MODE", "echo")

    cfg_dir = os.environ.get("INTEROP_CONFIG_DIR")
    if not cfg_dir:
        cfg_dir = tempfile.mkdtemp(prefix="rns_interop_client_")

    write_config(cfg_dir, listen_port, forward_port)
    RNS.Reticulum(cfg_dir)

    identity = RNS.Identity()

    sys.stdout.write("READY\n")
    if mode == "identify":
        sys.stdout.write("IDHASH " + identity.hash.hex() + "\n")
        sys.stdout.flush()
        interop_events.emit("ready", detail="identify")
        # Wait until Go has registered the blackhole entry.
        sys.stdin.readline()
    else:
        sys.stdout.flush()
        interop_events.emit("ready", detail=mode)

    deadline = time.time() + 60.0
    dest = None
    interop_events.emit("path_wait", detail=go_hash_hex)
    while time.time() < deadline:
        dest = peer_destination(go_hash)
        if dest is not None:
            break
        RNS.Transport.request_path(go_hash)
        time.sleep(0.12)

    if dest is None:
        interop_events.emit(
            "fail",
            kind="identity",
            detail="timeout could not recall identity for Go destination",
        )
        sys.stderr.write("timeout: could not recall identity for Go destination\n")
        return 1

    def on_link_established(link):
        interop_events.emit("link_up", detail=mode)
        if mode == "identify":
            # Python only sends LINKIDENTIFY when this side is the initiator.
            link.identify(identity)
            sys.stdout.write("IDENTIFIED\n")
            sys.stdout.flush()
            return None

        if mode == "prove":
            receipt = RNS.Packet(link, b"prove-me").send()
            prove_deadline = time.time() + 15.0
            while time.time() < prove_deadline:
                if receipt is not None and receipt.status == RNS.PacketReceipt.DELIVERED:
                    sys.stdout.write("PROVED\n")
                    sys.stdout.flush()
                    interop_events.emit("request_ok", detail="prove")
                    return
                time.sleep(0.05)
            sys.stderr.write("receipt never reached DELIVERED\n")
            sys.stderr.flush()
            return

        if mode == "echo":

            def got(message, packet):
                expect = os.environ.get("INTEROP_ECHO_EXPECT", "interop-ping").encode(
                    "utf-8"
                )
                if message == expect:
                    sys.stdout.write("ECHO_OK\n")
                    sys.stdout.flush()
                    interop_events.emit("request_ok", detail="echo")

            link.set_packet_callback(got)
            send_payload = os.environ.get("INTEROP_ECHO_SEND", "interop-ping").encode(
                "utf-8"
            )
            RNS.Packet(link, send_payload).send()

        elif mode == "resource_send":

            def server_packet_received(message, packet):
                pass

            link.set_packet_callback(server_packet_received)
            link.set_resource_strategy(RNS.Link.ACCEPT_ALL)

            def on_res_concluded(resource):
                if resource.status == RNS.Resource.COMPLETE:
                    sys.stdout.write("RESOURCE_SENT_OK\n")
                    sys.stdout.flush()
                    interop_events.emit("request_ok", detail="resource_send")
                elif resource.status == RNS.Resource.REJECTED:
                    sys.stdout.write("RESOURCE_REJECTED\n")
                    sys.stdout.flush()
                    interop_events.emit(
                        "fail", kind="request", detail="resource rejected"
                    )
                elif resource.status == RNS.Resource.FAILED:
                    interop_events.emit(
                        "fail", kind="request", detail="resource send failed"
                    )
                    sys.stderr.write("resource send failed\n")
                    sys.stderr.flush()

            payload = os.environ.get(
                "INTEROP_RESOURCE_SEND", "interop-resource-payload"
            ).encode("utf-8")
            auto_compress = os.environ.get("INTEROP_RESOURCE_COMPRESS", "0") == "1"
            RNS.Resource(
                payload,
                link,
                auto_compress=auto_compress,
                callback=on_res_concluded,
                app_flag=os.environ.get("INTEROP_RESOURCE_APP_FLAG", "0") == "1",
            )

        elif mode == "request":
            expect_size = int(os.environ.get("INTEROP_EXPECT_REPLY_SIZE", "0"))
            expect_sha = os.environ.get("INTEROP_EXPECT_REPLY_SHA256", "").strip()

            def on_resp(receipt):
                try:
                    ok = False
                    if expect_sha:
                        ok = hashlib.sha256(receipt.response).hexdigest() == expect_sha
                    elif expect_size > 0:
                        ok = len(receipt.response) == expect_size
                    else:
                        ok = receipt.response == b"PONG_FROM_GO"
                    if ok:
                        sys.stdout.write("REQUEST_OK\n")
                        sys.stdout.flush()
                        interop_events.emit("request_ok", detail="request")
                    else:
                        sys.stderr.write("request callback: response mismatch\n")
                        sys.stderr.flush()
                except Exception as exc:
                    interop_events.emit("fail", kind="request", detail=str(exc))
                    sys.stderr.write("request callback: " + str(exc) + "\n")
                    sys.stderr.flush()

            path = os.environ.get("INTEROP_REQUEST_PATH", "interop_req_path")
            payload = os.environ.get("INTEROP_REQUEST_PAYLOAD", "ping").encode("utf-8")
            payload_size = int(os.environ.get("INTEROP_REQUEST_PAYLOAD_SIZE", "0"))
            if payload_size > 0:
                payload = os.urandom(payload_size)
                sys.stdout.write(
                    "PAYLOAD_SHA256 " + hashlib.sha256(payload).hexdigest() + "\n"
                )
                sys.stdout.flush()
            link.request(path, payload, response_callback=on_resp)

        elif mode == "channel_send":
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
            expect = os.environ.get(
                "INTEROP_CHANNEL_EXPECT", "interop-channel-ping"
            ).encode("utf-8")

            def on_msg(message):
                if isinstance(message, EchoMsg) and message.data == expect:
                    sys.stdout.write("CHANNEL_OK\n")
                    sys.stdout.flush()
                    interop_events.emit("request_ok", detail="channel_send")
                    return True
                return False

            ch.add_message_handler(on_msg)
            send_payload = os.environ.get(
                "INTEROP_CHANNEL_SEND", "interop-channel-ping"
            ).encode("utf-8")
            ch.send(EchoMsg(send_payload))

        elif mode == "buffer_send":
            ch = link.get_channel()
            payload = os.environ.get(
                "INTEROP_BUFFER_SEND", "interop-buffer-payload"
            ).encode("utf-8")
            writer = RNS.Buffer.create_writer(1, ch)
            writer.write(payload)
            writer.flush()
            writer.close()
            sys.stdout.write("BUFFER_SENT\n")
            sys.stdout.flush()
            interop_events.emit("request_ok", detail="buffer_send")

        else:
            interop_events.emit(
                "fail", kind="harness", detail="unknown INTEROP_LINK_CLIENT_MODE"
            )
            sys.stderr.write("unknown INTEROP_LINK_CLIENT_MODE\n")
            return 1

    # A single lost LINKREQUEST or proof packet stalls the link until its
    # establishment timeout, and the initiator never retransmits on its own.
    # Retry the establishment so one dropped packet cannot burn the entire
    # test budget.
    link_deadline = time.time() + 60.0
    while time.time() < link_deadline:
        link = RNS.Link(dest, on_link_established)
        attempt_deadline = min(time.time() + 15.0, link_deadline)
        while time.time() < attempt_deadline:
            if link.status in (RNS.Link.ACTIVE, RNS.Link.CLOSED):
                break
            time.sleep(0.05)
        if link.status == RNS.Link.ACTIVE:
            break
        interop_events.emit("retry", detail="link establishment")
        try:
            link.teardown()
        except Exception:
            pass

    while True:
        time.sleep(60.0)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit(0)
