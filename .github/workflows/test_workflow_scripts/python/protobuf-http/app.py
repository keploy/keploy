"""Answers a protobuf message over plain HTTP. /cart is the same on each run
for the same QTY; /clock also carries the time, which never is."""
import os
import time
from http.server import BaseHTTPRequestHandler, HTTPServer

QTY = int(os.environ.get("QTY", "200"))
# Field 1, the varint 820: bytes that are not UTF-8.
REQUEST = b"\x08\xb4\x06"


def varint(n):
    out = b""
    while n > 127:
        out += bytes([n & 127 | 128])
        n >>= 7
    return out + bytes([n])


def number(field, n):
    return varint(field << 3) + varint(n)


def message(field, b):
    return varint(field << 3 | 2) + varint(len(b)) + b


class App(BaseHTTPRequestHandler):
    def answer(self, status, content_type, body):
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        if self.rfile.read(int(self.headers.get("Content-Length", 0))) != REQUEST:
            return self.answer(400, "text/plain", b"not the protobuf request")
        out = message(1, b"cart-42") + message(2, message(1, b"ITEM-9") + number(2, QTY))
        if self.path == "/clock":
            out += number(3, time.time_ns())
        self.answer(200, "application/x-protobuf", out)


HTTPServer(("127.0.0.1", int(os.environ.get("PORT", "8000"))), App).serve_forever()
