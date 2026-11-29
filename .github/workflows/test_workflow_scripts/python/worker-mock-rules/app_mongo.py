# Per-process MongoDB config read: N worker processes share one port
# (SO_REUSEPORT). Each opens its MongoClient and reads the shared
# worker_config document on its first request, then caches it: which request
# makes the read depends only on which worker it reached.
# Needs pymongo.
import http.server, json, os, socket, sys

from pymongo import MongoClient

client = None
banner = None


def load_banner(path):
    global client, banner
    if client is None:
        client = MongoClient(
            host=os.environ["MONGO_HOST"],
            port=int(os.environ["MONGO_PORT"]),
            directConnection=True,
            serverSelectionTimeoutMS=5000,
            connectTimeoutMS=5000,
            socketTimeoutMS=5000,
            heartbeatFrequencyMS=600000,
        )
    if banner is None:
        # The guard reads which request made each worker's config read, made
        # or failed.
        print("config attempt pid", os.getpid(), "path", path, flush=True)
        doc = client["app"]["worker_config"].find_one({"key": "banner"})
        if not doc or "value" not in doc:
            raise RuntimeError("missing worker_config banner")
        banner = doc["value"]
        print("config loaded pid", os.getpid(), "path", path, flush=True)
    return banner


class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        try:
            b = load_banner(self.path)
            uid = int(self.path.rsplit("s", 1)[-1])
            # Each request reads its own user document: no read other than
            # worker_config repeats across requests.
            row = client["app"]["users"].find_one({"_id": uid})
            body = json.dumps({"banner": b, "name": row["name"] if row else None}).encode()
            code = 200
        except Exception as e:  # a config read that failed is retried next time
            print("request failed:", e, flush=True)
            body, code = json.dumps({"error": str(e)}).encode(), 500
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *a):
        pass


class S(http.server.HTTPServer):
    def server_bind(self):
        self.socket.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEPORT, 1)
        super().server_bind()


if __name__ == "__main__":
    port, workers = int(sys.argv[1]), int(sys.argv[2])
    for _ in range(workers - 1):
        if os.fork() == 0:
            break
    print("worker", os.getpid(), flush=True)
    S(("0.0.0.0", port), H).serve_forever()
