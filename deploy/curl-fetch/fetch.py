"""The web_fetch fallback transport: one HTTP GET replayed as a browser.

The server calls this service only when firecrawl cannot return a page —
JSON and plain-text endpoints, and pages whose text is too thin for
firecrawl's content heuristics. curl_cffi replays Chrome's TLS and HTTP/2
fingerprint, so a site that rejects a plain client still answers.

POST /fetch  {"url": "...", "max_bytes": 2000000, "timeout_ms": 20000}
  200 {"url": "<final>", "status": 200, "content_type": "text/html",
       "text": "..."}
  200 {"url": "<final>", "status": 200, "content_type": "application/pdf",
       "binary": true, "bytes": 4096}
  502 {"error": "..."}
GET /healthz
  200 {"ok": true}

Each connection is pinned to a checked public address. Redirects pass through
the same check. The byte ceiling applies to the decoded response body.
"""

import ipaddress
import json
import re
import subprocess
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import BoundedSemaphore
from urllib.parse import quote, urlparse, urlsplit, urlunsplit

from curl_cffi import Curl, CurlECode, CurlError, CurlInfo, CurlOpt
from curl_cffi.curl import CURL_WRITEFUNC_ERROR

PORT = 8080
DEFAULT_MAX_BYTES = 2_000_000
DEFAULT_TIMEOUT_MS = 20_000
MAX_REDIRECTS = 5
MAX_REQUEST_BYTES = 32_768
TRANSFERS = BoundedSemaphore(8)
REDIRECTS = {301, 302, 303, 307, 308}
DNS_LABEL = re.compile(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?")


# Content types the caller receives as text. Everything else is reported as
# a binary blob, which web_fetch cannot render.
TEXT_TYPES = {
    "application/json",
    "application/ld+json",
    "application/xml",
    "application/javascript",
    "application/x-ndjson",
    "application/xhtml+xml",
    "application/x-yaml",
}


def is_text(content_type: str) -> bool:
    base = content_type.split(";")[0].strip().lower()
    if base.startswith("text/"):
        return True
    return base in TEXT_TYPES or base.endswith("+json") or base.endswith("+xml")


def charset_of(content_type: str) -> str:
    for part in content_type.split(";")[1:]:
        key, _, value = part.strip().partition("=")
        if key.lower() == "charset" and value:
            return value.strip().strip('"')
    return "utf-8"


def public_target(url: str, deadline: float) -> tuple[str, str]:
    if "\\" in url or any(ord(c) <= 32 or ord(c) == 127 for c in url):
        raise ValueError("invalid URL")
    parts = urlsplit(url)
    if parts.scheme not in ("http", "https") or not parts.hostname or parts.username is not None:
        raise ValueError("fetch requires a public HTTP or HTTPS URL")
    host = parts.hostname.encode("idna").decode("ascii").lower().rstrip(".")
    port = parts.port if parts.port is not None else (443 if parts.scheme == "https" else 80)
    if not port or "%" in host or host in {"localhost", "metadata", "instance-data"} or host.endswith((".localhost", ".internal")):
        raise ValueError("fetch requires a public destination")
    try:
        addresses = [ipaddress.ip_address(host)]
    except ValueError:
        labels = host.split(".")
        if (len(host) > 253 or not all(DNS_LABEL.fullmatch(label) for label in labels)
                or re.fullmatch(r"\d+|0x[0-9a-f]+", labels[-1])):
            raise ValueError("invalid hostname")
        # getent uses the image's system resolver. A subprocess lets the deadline
        # cancel and reap even a blocked NSS lookup before releasing the permit.
        timeout = deadline - time.monotonic()
        if timeout <= 0:
            raise TimeoutError("fetch timed out")
        records = subprocess.run(
            ["getent", "ahosts", host + "."], capture_output=True, text=True, timeout=timeout,
        )
        if records.returncode:
            raise ValueError("host has no address")
        addresses = [ipaddress.ip_address(value) for value in dict.fromkeys(
            line.split()[0] for line in records.stdout.splitlines() if line.split()[1:2] == ["STREAM"]
        )]
    if not addresses:
        raise ValueError("host has no address")
    for address in addresses:
        if not address.is_global or address.is_multicast or address.is_reserved:
            raise ValueError("fetch requires a public destination")
        if address.version == 6 and (address.sixtofour or address.teredo or address.ipv4_mapped):
            raise ValueError("fetch requires a public destination")
    # Pin the checked addresses for this fresh handle. TLS and HTTP use the URL host.
    target = f"[{host}]" if ":" in host else host
    peers = ",".join(f"[{ip}]" if ip.version == 6 else str(ip) for ip in addresses)
    # Preserve the default authority when returning the final URL.
    authority = target if parts.port is None else f"{target}:{port}"
    safe_path = quote(parts.path, safe="/%:@!$&'()*+,;=-._~")
    safe_query = quote(parts.query, safe="/?%:@!$&'()*+,;=-._~")
    return urlunsplit((parts.scheme, authority, safe_path, safe_query, "")), f"{target}:{port}:{peers}"


def fetch(url: str, max_bytes: int, timeout_ms: int) -> dict:
    if max_bytes < 1 or timeout_ms < 1:
        raise ValueError("fetch limits must be positive")
    limit = min(max_bytes, DEFAULT_MAX_BYTES)
    deadline = time.monotonic() + min(timeout_ms, DEFAULT_TIMEOUT_MS) / 1000
    for _ in range(MAX_REDIRECTS + 1):
        url, peer = public_target(url, deadline)
        remaining_ms = int((deadline - time.monotonic()) * 1000)
        if remaining_ms <= 0:
            raise TimeoutError("fetch timed out")
        body = bytearray()
        truncated = False

        def write(chunk: bytes) -> int:
            nonlocal truncated
            room = limit - len(body)
            body.extend(chunk[:room])
            if len(chunk) > room:
                truncated = True
                return CURL_WRITEFUNC_ERROR
            return len(chunk)

        curl = Curl()
        try:
            curl.impersonate("chrome")
            curl.setopt(CurlOpt.URL, url)
            curl.setopt(CurlOpt.RESOLVE, [peer.encode("ascii")])
            curl.setopt(CurlOpt.PROXY, "")
            curl.setopt(CurlOpt.FOLLOWLOCATION, 0)
            curl.setopt(CurlOpt.TIMEOUT_MS, remaining_ms)
            curl.setopt(CurlOpt.ACCEPT_ENCODING, "")
            curl.setopt(CurlOpt.WRITEFUNCTION, write)
            try:
                curl.perform()
            except CurlError as error:
                if not truncated or error.code != CurlECode.WRITE_ERROR:
                    raise
            status = curl.getinfo(CurlInfo.RESPONSE_CODE)
            redirect = curl.getinfo(CurlInfo.REDIRECT_URL)
            if status in REDIRECTS and redirect:
                url = redirect.decode("utf-8")
                continue
            content_type = (curl.getinfo(CurlInfo.CONTENT_TYPE) or b"").decode("latin-1")
        finally:
            curl.close()

        out = {"url": url, "status": status, "content_type": content_type, "bytes": len(body), "truncated": truncated}
        if is_text(content_type):
            out["text"] = body.decode(charset_of(content_type), errors="replace")
        else:
            out["binary"] = True
        return out
    raise ValueError("too many redirects")


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt: str, *args) -> None:  # noqa: A003 - stdlib hook
        sys.stderr.write("curl-fetch %s\n" % (fmt % args))

    def send_json(self, status: int, payload: dict) -> None:
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:
        if urlparse(self.path).path == "/healthz":
            self.send_json(200, {"ok": True})
        else:
            self.send_json(404, {"error": "not found"})

    def do_POST(self) -> None:
        if urlparse(self.path).path != "/fetch":
            self.send_json(404, {"error": "not found"})
            return
        if not TRANSFERS.acquire(blocking=False):
            self.close_connection = True
            self.send_json(503, {"error": "fetch service busy"})
            return
        try:
            self.connection.settimeout(DEFAULT_TIMEOUT_MS / 1000)
            length = int(self.headers.get("content-length") or 0)
            if not 0 < length <= MAX_REQUEST_BYTES:
                self.close_connection = True
                self.send_json(400, {"error": "invalid request size"})
                return
            request = json.loads(self.rfile.read(length) or b"{}")
            url = request.get("url")
            if not isinstance(url, str) or url == "":
                self.send_json(400, {"error": "fetch requires url"})
                return
            result = fetch(
                url,
                int(request.get("max_bytes") or DEFAULT_MAX_BYTES),
                int(request.get("timeout_ms") or DEFAULT_TIMEOUT_MS),
            )
        except Exception as error:  # every failure is a 502 the caller reports
            self.send_json(502, {"error": f"{type(error).__name__}: {error}"})
            return
        finally:
            TRANSFERS.release()
        self.send_json(200, result)


def main() -> None:
    server = ThreadingHTTPServer(("0.0.0.0", PORT), Handler)
    server.daemon_threads = True
    sys.stderr.write(f"curl-fetch listening on :{PORT}\n")
    server.serve_forever()


if __name__ == "__main__":
    main()
