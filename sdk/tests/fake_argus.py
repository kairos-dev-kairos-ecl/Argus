"""An HTTP server that answers as Argus does, for tests that need no real one."""

import json
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class FakeArgus:
    """
    Gives the answers it is told to, in order, and 201 after that.

    An answer is (status, body, headers), or a number of seconds to wait first
    followed by those.
    """

    def __init__(self, *answers, port=0):
        self.answers = list(answers)
        self.requests = []  # (time, path, headers, signals)
        fake = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def do_POST(self):
                raw = self.rfile.read(int(self.headers["Content-Length"]))
                signals = json.loads(raw)
                if isinstance(signals, dict):
                    signals = [signals]
                fake.requests.append((time.monotonic(), self.path, dict(self.headers), signals))
                answer = fake.answers.pop(0) if fake.answers else (201, {}, {})
                if not isinstance(answer[0], int):
                    time.sleep(answer[0])
                    answer = answer[1:]
                status, body, headers = answer
                data = json.dumps(body).encode()
                try:
                    self.send_response(status)
                    for name, value in headers.items():
                        self.send_header(name, value)
                    self.send_header("Content-Length", str(len(data)))
                    self.end_headers()
                    self.wfile.write(data)
                except OSError:
                    pass  # the client has given up

            def log_message(self, *args):
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
        self.server.daemon_threads = True
        self.port = self.server.server_address[1]
        self.url = f"http://127.0.0.1:{self.port}"
        self.thread = threading.Thread(target=self.server.serve_forever, args=(0.01,), daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *exc):
        self.server.shutdown()
        self.server.server_close()

    @property
    def signals(self):
        """All signals of all requests."""
        return [signal for request in self.requests for signal in request[3]]
