#!/usr/bin/env python3
"""Build adjacent Jay and Falco checkouts and exercise two Falco instances.

The optional Redis URL must point to an isolated instance owned by this test.
All processes, credentials, buckets and object names are temporary.
"""

import argparse
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import socket
import struct
import subprocess
import tempfile
import time
import zlib


def free_ports(count):
    sockets = []
    try:
        for _ in range(count):
            sock = socket.socket()
            sock.bind(("127.0.0.1", 0))
            sockets.append(sock)
        return [sock.getsockname()[1] for sock in sockets]
    finally:
        for sock in sockets:
            sock.close()


def png(color):
    def chunk(kind, data):
        return (struct.pack(">I", len(data)) + kind + data
                + struct.pack(">I", zlib.crc32(kind + data) & 0xffffffff))
    raw = (b"\0" + bytes(color) * 128) * 128
    return (b"\x89PNG\r\n\x1a\n"
            + chunk(b"IHDR", struct.pack(">IIBBBBB", 128, 128, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(raw)) + chunk(b"IEND", b""))


class Integration:
    def __init__(self, jay, falco, redis_url, directory):
        self.jay, self.falco = jay, falco
        self.redis_url, self.directory = redis_url, Path(directory)
        self.s3, self.admin, self.native, self.a, self.b = free_ports(5)
        self.key = secrets.token_hex(32)
        self.token = secrets.token_hex(10)
        self.secret = secrets.token_hex(32)
        self.hmac_key = secrets.token_hex(32)
        self.hmac_salt = secrets.token_hex(32)
        self.admin_token = secrets.token_hex(32)
        self.signing_secret = secrets.token_hex(32)
        self.bucket = "probe-" + secrets.token_hex(8)
        self.processes = []

    @staticmethod
    def address(port):
        return f"127.0.0.1:{port}"

    def request(self, port, path, method="GET", data=None, content_type="application/json", headers=None):
        connection = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
        try:
            if isinstance(data, dict):
                data = json.dumps(data).encode()
            request_headers = {"Content-Type": content_type, **(headers or {})}
            if port in (self.a, self.b) and not path.startswith("/api/v1/images/"):
                request_headers.update({"X-API-Key": self.key, "X-Owner-Id": "integration-owner"})
            connection.request(method, path, body=data, headers=request_headers)
            response = connection.getresponse()
            body = response.read()
            return response.status, body, {k.lower(): v for k, v in response.getheaders()}
        finally:
            connection.close()

    def api(self, port, path, method="GET", data=None, content_type="application/json"):
        status, body, _ = self.request(port, "/api/v1/" + path, method, data, content_type)
        if not 200 <= status < 300:
            raise AssertionError(f"{method} {path}: HTTP {status}")
        return json.loads(body)

    def start(self, binary, port, health, config):
        logfile = self.directory / f"process-{port}.log"
        # An empty working directory keeps local config.yaml and .env out of the test.
        environment = {"PATH": os.environ.get("PATH", ""), "LANG": "C", **config}
        with logfile.open("wb") as log:
            proc = subprocess.Popen([str(binary)], cwd=self.directory, env=environment,
                                    stdout=log, stderr=log)
        self.processes.append(proc)
        for _ in range(150):
            if proc.poll() is not None:
                break
            try:
                if self.request(port, health)[0] == 200:
                    return
            except OSError:
                pass
            time.sleep(0.1)
        # Do not print process logs: they can contain credentials or Redis URLs.
        raise RuntimeError(f"{binary.name} failed to become healthy (exit {proc.poll()})")

    def launch(self):
        self.start(self.jay, self.admin, "/health/ready", {
            "JAY_DATA_DIR": str(self.directory / "data"),
            "JAY_ADMIN_TOKEN": self.admin_token, "JAY_SIGNING_SECRET": self.signing_secret,
            "JAY_SEED_TOKEN_ACCOUNT": "probe", "JAY_SEED_TOKEN_ID": self.token,
            "JAY_SEED_TOKEN_SECRET": self.secret, "JAY_LISTEN_ADDR": self.address(self.s3),
            "JAY_NATIVE_ADDR": self.address(self.native), "JAY_ADMIN_ADDR": self.address(self.admin),
        })
        config = {
            "HOST": "127.0.0.1", "STORAGE_DEFAULT": "jay", "STORAGE_BUCKET_JAY_TYPE": "jay",
            "STORAGE_BUCKET_JAY_ADDR": self.address(self.native),
            "STORAGE_BUCKET_JAY_TOKEN_ID": self.token, "STORAGE_BUCKET_JAY_TOKEN_SECRET": self.secret,
            "STORAGE_BUCKET_JAY_BUCKET": self.bucket, "API_KEY_REQUIRED": "true", "API_KEY": self.key,
            "HMAC_REQUIRED": "true", "HMAC_REQUIRE_EXPIRY": "true", "HMAC_KEY": self.hmac_key,
            "HMAC_SALT": self.hmac_salt, "CACHE_SIZE_MB": "16", "MAX_FILE_SIZE_MB": "1",
        }
        if self.redis_url:
            config.update({"ENABLE_REDIS": "true", "REDIS_URL": self.redis_url})
        for port in (self.a, self.b):
            # The second instance deliberately points stats at the wrong HTTP endpoint.
            stats_port = self.s3 if port == self.a else self.admin
            self.start(self.falco, port, "/health", {**config, "PORT": str(port),
                       "STORAGE_BUCKET_JAY_ADMIN_ADDR": self.address(stats_port)})

    def upload(self, key, color):
        return self.api(self.a, "upload?id=" + key + "&format=png", "POST", png(color), "image/png")["data"]

    def signed(self, name):
        return self.api(self.a, "sign", "POST", {"path": "/api/v1/images/" + name,
                                                "expires_in": 600})["signed_url"]

    def delete(self, key):
        self.api(self.a, "delete", "DELETE", {"keys": [key]})

    def close(self):
        for proc in reversed(self.processes):
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()

    def check_blob_limits(self):
        prefix = (b'--probe\r\nContent-Disposition: form-data; name="file"; filename="data.bin"\r\n'
                  b'Content-Type: application/octet-stream\r\n\r\n')
        document = b"%PDF-1.7\\n%%EOF"
        status, _, _ = self.request(self.a, "/api/v1/upload?id=manual", "POST", document, "application/pdf")
        assert status == 201
        status, stored, headers = self.request(self.b, self.signed("manual"))
        assert (status, stored, headers["content-type"]) == (200, document, "application/pdf")
        payload = bytes(range(256)) * 4096
        for key, mime in (("multipart", "multipart/form-data; boundary=probe"),
                          ("direct", "application/octet-stream")):
            for data, expected in ((payload, 201), (payload + b"x", 413)):
                body = prefix + data + b"\r\n--probe--\r\n" if key == "multipart" else data
                code, _, _ = self.request(self.a, "/api/v1/upload?id=" + key, "POST", body, mime)
                assert code == expected, f"{key} upload returned {code} at {len(data)} bytes"
            url = self.signed(key)
            assert self.request(self.b, url)[:2] == (200, payload), "stored blob changed after rejection"
            assert self.request(self.b, url, headers={"Range": "bytes=10-22"})[:2] == (206, payload[10:23])

    def run(self):
        self.launch()
        for port in (self.a, self.b):
            cache = self.api(port, "cache")
            assert cache["enabled"], "cache disabled"
            if self.redis_url:
                assert cache["backend"] == "redis", "Falco fell back to local cache"
        old = self.upload("photo", (255, 0, 0))
        raw = self.signed("photo")
        variant = self.signed("photo?w=64&f=png")
        status, raw_body, raw_headers = self.request(self.b, raw)
        assert status == 200 and raw_body, "raw GET failed"
        checksum = hashlib.sha256(raw_body).hexdigest()
        assert old["checksum_sha256"] == self.api(self.b, "meta/photo")["checksum_sha256"] == checksum
        assert raw_headers["etag"] == f'"sha256-{checksum}"'
        status, body, headers = self.request(self.b, raw, "HEAD")
        assert status == 200 and body == b"", "HEAD must return no body"
        assert headers.get("content-length") == str(len(raw_body)), "HEAD size differs from GET"
        assert headers.get("etag") == raw_headers.get("etag"), "HEAD ETag differs from GET"
        status, body, headers = self.request(self.b, raw, headers={"Range": "bytes=0-5"})
        assert status == 206 and body == raw_body[:6], "range body mismatch"
        assert headers.get("content-range") == f"bytes 0-5/{len(raw_body)}", "wrong Content-Range"
        status, _, headers = self.request(self.b, raw, headers={"Range": f"bytes={len(raw_body)}-"})
        assert status == 416 and headers.get("content-range") == f"bytes */{len(raw_body)}", "invalid range not rejected"
        for spec, expected in (("bytes=-3", raw_body[-3:]), ("bytes=8-", raw_body[8:])):
            status, part, _ = self.request(self.b, raw, headers={"Range": spec, "If-Range": raw_headers["etag"]})
            assert status == 206 and part == expected, "partial response mismatch"
        status, body, _ = self.request(self.b, raw, headers={"Range": "bytes=1-3", "If-Range": '"stale"'})
        assert status == 200 and body == raw_body, "If-Range mismatch returned a slice"
        status, first, headers = self.request(self.b, variant)
        etag = headers.get("etag", "")
        assert status == 200 and re.fullmatch(r'"[^"\r\n]+"', etag), "render lacks strong ETag"
        assert etag == '"sha256-' + hashlib.sha256(first).hexdigest() + '"'
        assert etag != raw_headers.get("etag"), "render reused raw ETag"
        status, _, _ = self.request(self.b, variant, headers={"If-None-Match": etag})
        assert status == 304, "matching render validator did not return 304"
        assert self.api(self.b, "cache")["hits"] > 0, "render did not hit cache"
        if self.redis_url:
            hits = self.api(self.a, "cache")["hits"]
            assert self.request(self.a, variant)[1] == first
            assert self.api(self.a, "cache")["hits"] > hits, "render was not shared"
        new = self.upload("photo", (0, 0, 255))
        assert old["size"] == new["size"], "replacement fixture must have identical stored size"
        status, second, headers = self.request(self.b, variant)
        assert status == 200 and second != first and headers.get("etag") != etag, "stale same-size replacement"
        status, _, _ = self.request(self.b, variant, headers={"If-None-Match": etag})
        assert status == 200, "old validator matched replacement"
        self.delete("photo")
        assert self.request(self.b, variant)[0] == 404, "deleted hot variant remained available"
        self.upload("photo", (0, 255, 0))
        status, recreated, _ = self.request(self.b, variant)
        assert status == 200 and recreated not in (first, second), "recreated object served stale render"
        self.upload("logo", (255, 0, 0))
        marked = self.signed("photo?w=80&wm=logo&f=png")
        status, before, _ = self.request(self.b, marked)
        assert status == 200, "watermark render failed"
        self.upload("logo", (0, 0, 255))
        status, after, _ = self.request(self.b, marked)
        assert status == 200 and after != before, "watermark replacement served stale render"
        self.delete("logo")
        assert self.request(self.b, marked)[0] == 404, "deleted watermark served cached render"
        self.upload("logo", (0, 255, 0))
        status, again, _ = self.request(self.b, marked)
        assert status == 200 and again not in (before, after), "recreated watermark served stale render"
        for _ in range(5):
            stats = self.api(self.b, "stats")
            assert any(item.get("error") for item in stats["buckets"] if item["name"] == "jay"), "stats failure was hidden"
        assert self.request(self.b, raw)[0] == 200, "stats failures opened data breaker for reads"
        result = self.api(self.b, "upload?id=afterstats&format=png", "POST", png((4, 5, 6)), "image/png")
        assert result.get("success"), "stats failures opened data breaker for writes"
        assert self.request(self.a, self.signed("afterstats"))[0] == 200, "write after stats failed to persist"
        purge = self.api(self.b, "cache?key=photo", "DELETE")
        assert purge["success"] and purge["purged"] > 0, "explicit purge removed no renders"
        assert self.request(self.b, marked)[1] == again, "fresh generation differs after purge"
        self.check_blob_limits()
        print("Jay/Falco integration passed: blob limits, ranges, validators, replacement, deletion, watermarks and stats isolation")


def main():
    if not __debug__:
        raise RuntimeError("Integration tests require Python assertions")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--jay", type=Path, help="Jay server binary")
    parser.add_argument("--falco", type=Path, help="Falco server binary")
    parser.add_argument("--redis-url", help="URL of an isolated Redis instance")
    args = parser.parse_args()
    if bool(args.jay) != bool(args.falco):
        parser.error("supply both --jay and --falco, or neither")
    with tempfile.TemporaryDirectory(prefix="jay-falco-integration-") as directory:
        if args.jay:
            binaries = [args.jay.resolve(strict=True), args.falco.resolve(strict=True)]
        else:
            root = Path(__file__).resolve().parents[1]
            jay = root.parent / "jay"
            work = root / "jay.work"
            binaries = [Path(directory) / name for name in ("jay", "falco")]
            for project, target, binary in ((jay, "./cmd/jay", binaries[0]),
                                            (root, "./cmd/server", binaries[1])):
                subprocess.run(["go", "build", "-o", str(binary), target], cwd=project,
                               env={**os.environ, "GOWORK": str(work)}, check=True)
        for binary in binaries:
            if not binary.is_file() or not os.access(binary, os.X_OK):
                parser.error(f"binary is not executable: {binary}")
        integration = Integration(*binaries, args.redis_url, directory)
        try:
            integration.run()
        finally:
            integration.close()


if __name__ == "__main__":
    main()
