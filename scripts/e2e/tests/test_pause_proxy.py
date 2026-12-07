"""Tests for the loopback Ollama proxy used by `scripts/e2e/pause/run.py`. No external network."""
import http.server
import os
import sys
import threading
import unittest
import urllib.error
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from pause.run import LoopbackProxy  # noqa: E402 - needs the path above


class _OkHandler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):  # noqa: N802 - BaseHTTPRequestHandler method name
        body = b'{"version":"0.1.0"}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, format, *args):  # noqa: A002 - silence test output
        pass


def _assert_connection_refused(testcase, url):
    with testcase.assertRaises((ConnectionRefusedError, urllib.error.URLError)) as ctx:
        urllib.request.urlopen(url, timeout=3)
    err = ctx.exception
    if isinstance(err, urllib.error.URLError):
        testcase.assertIsInstance(err.reason, ConnectionRefusedError)


class LoopbackProxyTest(unittest.TestCase):
    def test_open_close_refuses(self):
        upstream = http.server.HTTPServer(("127.0.0.1", 0), _OkHandler)
        thread = threading.Thread(target=upstream.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(upstream.server_close)
        self.addCleanup(upstream.shutdown)

        upstream_url = f"http://127.0.0.1:{upstream.server_port}"

        for bad_host in ("0.0.0.0", "192.168.1.10"):
            with self.assertRaises(ValueError):
                LoopbackProxy(upstream_url, host=bad_host, port=0)

        with LoopbackProxy(upstream_url, host="127.0.0.1", port=0) as proxy:
            self.assertGreater(proxy.port, 0)
            self.assertEqual(proxy.url, f"http://127.0.0.1:{proxy.port}")
            target = proxy.url + "/api/version"

            with urllib.request.urlopen(target, timeout=3) as resp:
                self.assertEqual(resp.status, 200)
                self.assertEqual(resp.read(), b'{"version":"0.1.0"}')

            port = proxy.port
            proxy.close()
            _assert_connection_refused(self, target)

            proxy.open()
            self.assertEqual(proxy.port, port)
            with urllib.request.urlopen(target, timeout=3) as resp:
                self.assertEqual(resp.status, 200)
                self.assertEqual(resp.read(), b'{"version":"0.1.0"}')

        _assert_connection_refused(self, target)


if __name__ == "__main__":
    unittest.main()
