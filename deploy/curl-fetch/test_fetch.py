import gzip
import socket
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest.mock import patch
from urllib.parse import urlsplit

from fetch import fetch, public_target


class Fixture(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/redirect":
            self.send_response(302)
            self.send_header("Location", "/page")
            self.end_headers()
            return
        body = gzip.compress(b"a" * 50_000)
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Encoding", "gzip")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


class FetchTests(unittest.TestCase):
    def test_every_address_must_be_public(self):
        def answer(*args, **kwargs):
            return [(socket.AF_INET, socket.SOCK_STREAM, 6, "", (ip, 443))
                    for ip in ("93.184.216.34", "127.0.0.1")]
        with patch("fetch.socket.getaddrinfo", answer), self.assertRaises(ValueError):
            public_target("https://service.example.test/page")

    def test_checked_peer_is_pinned_while_http_keeps_the_hostname(self):
        records = [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("93.184.216.34", 443))]
        with patch("fetch.socket.getaddrinfo", return_value=records):
            url, peer = public_target("https://service.example.test/path?q=1")
        self.assertEqual(url, "https://service.example.test/path?q=1")
        self.assertEqual(peer, "service.example.test:443:93.184.216.34")

    def test_redirect_is_checked_and_decoded_body_is_capped(self):
        with HTTPServer(("127.0.0.1", 0), Fixture) as server:
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            self.addCleanup(thread.join, 2)
            try:
                def fixture_target(url):
                    self.assertEqual(urlsplit(url).hostname, "fixture.example.test")
                    return url, f"fixture.example.test:{server.server_port}:127.0.0.1"

                start = f"http://fixture.example.test:{server.server_port}/redirect"
                with patch("fetch.public_target", side_effect=fixture_target) as checked:
                    result = fetch(start, 17, 2000)
                self.assertEqual([c.args[0] for c in checked.call_args_list],
                                 [start, f"http://fixture.example.test:{server.server_port}/page"])
                self.assertEqual(result["text"], "a" * 17)
                self.assertEqual(result["bytes"], 17)
                self.assertTrue(result["truncated"])
            finally:
                server.shutdown()


if __name__ == "__main__":
    unittest.main()
