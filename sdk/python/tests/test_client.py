import json
import os
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest import mock

from webx_sdk import WebX, WebXError
from webx_sdk._http import backoff, parse_retry_after


class Stub:
    """Local HTTP server; `responder(handler, body)` writes each response."""

    def __init__(self):
        self.hits = []
        self.responder = lambda h, body: h.reply(404, {})
        stub = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def reply(self, status, obj=None, headers=None, raw=None, ctype="application/json"):
                data = raw if raw is not None else json.dumps(obj).encode()
                self.send_response(status)
                self.send_header("Content-Type", ctype)
                self.send_header("Content-Length", str(len(data)))
                for k, v in (headers or {}).items():
                    self.send_header(k, v)
                self.end_headers()
                self.wfile.write(data)

            def _handle(self):
                n = int(self.headers.get("Content-Length") or 0)
                body = self.rfile.read(n).decode() if n else ""
                stub.hits.append((self.command, self.path, dict(self.headers), body))
                stub.responder(self, body)

            do_GET = do_POST = do_PATCH = do_DELETE = _handle

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()


class ClientTest(unittest.TestCase):
    def setUp(self):
        self.stub = Stub()
        self.addCleanup(self.stub.close)

    def client(self, **kw):
        kw.setdefault("retry_base", 0.001)
        kw.setdefault("retry_max", 0.005)
        return WebX(self.stub.url, **kw)

    def test_scrape_sends_bearer_and_body(self):
        self.stub.responder = lambda h, b: h.reply(200, {"success": True})
        out = self.client(api_key="k1").scrape("https://e.com", formats=["markdown"], render=True)
        self.assertEqual(out, {"success": True})
        method, path, headers, body = self.stub.hits[0]
        self.assertEqual((method, path), ("POST", "/scrape"))
        self.assertEqual(headers["Authorization"], "Bearer k1")
        self.assertEqual(json.loads(body), {"url": "https://e.com", "formats": ["markdown"], "render": True})

    def test_env_defaults(self):
        env = {"WEBX_URL": "http://a:1/", "WEBX_API_KEY": "envkey"}
        with mock.patch.dict(os.environ, env, clear=False):
            os.environ.pop("WEBX_API_URL", None)
            wx = WebX()
            self.assertEqual((wx.base, wx.api_key), ("http://a:1", "envkey"))
            os.environ["WEBX_API_URL"] = "http://b:2"
            self.assertEqual(WebX().base, "http://b:2")

    def test_retries_503_with_retry_after_then_succeeds(self):
        n = {"i": 0}

        def r(h, b):
            n["i"] += 1
            if n["i"] < 3:
                h.reply(503, {"error": "busy"}, {"Retry-After": "0"})
            else:
                h.reply(200, {"ok": 1})

        self.stub.responder = r
        self.assertEqual(self.client().health(), {"ok": 1})
        self.assertEqual(len(self.stub.hits), 3)

    def test_429_exhausts_retries_with_typed_error(self):
        self.stub.responder = lambda h, b: h.reply(429, {"error": "slow", "code": "quota_exceeded"})
        with self.assertRaises(WebXError) as cm:
            self.client(max_retries=1).health()
        self.assertEqual((cm.exception.status, cm.exception.code), (429, "quota_exceeded"))
        self.assertEqual(len(self.stub.hits), 2)

    def test_4xx_not_retried_and_payment_kept(self):
        self.stub.responder = lambda h, b: h.reply(
            402, {"error": "pay", "code": "payment_required", "payment": {"amount": "1"}})
        with self.assertRaises(WebXError) as cm:
            self.client().scrape("https://e.com")
        self.assertEqual(cm.exception.code, "payment_required")
        self.assertEqual(cm.exception.payment, {"amount": "1"})
        self.assertEqual(len(self.stub.hits), 1)

    def test_post_retries_share_idempotency_key(self):
        n = {"i": 0}

        def r(h, b):
            n["i"] += 1
            h.reply(502, {"error": "gw"}) if n["i"] < 2 else h.reply(200, {"id": "j"})

        self.stub.responder = r
        self.client().crawl("https://e.com", wait=False)
        keys = [hit[2].get("Idempotency-Key") for hit in self.stub.hits]
        self.assertEqual(len(keys), 2)
        self.assertTrue(keys[0] and keys[0] == keys[1])

    def test_timeout_raises_typed_error(self):
        gate = threading.Event()
        self.addCleanup(gate.set)
        self.stub.responder = lambda h, b: gate.wait(2)
        with self.assertRaises(WebXError) as cm:
            self.client(timeout=0.05, max_retries=0).health()
        self.assertEqual(cm.exception.code, "timeout")

    def test_connection_refused_is_typed(self):
        wx = WebX("http://127.0.0.1:1", max_retries=0)
        with self.assertRaises(WebXError) as cm:
            wx.health()
        self.assertEqual(cm.exception.code, "connection")

    def test_text_responses_for_read_and_pages_md(self):
        self.stub.responder = lambda h, b: h.reply(
            200, raw=b"# hi\n", ctype="text/markdown")
        wx = self.client()
        self.assertEqual(wx.read("https://example.com/a?b=1", headers={"X-Render": "1"}), "# hi\n")
        self.assertEqual(self.stub.hits[0][1], "/r/https://example.com/a?b=1")
        self.assertEqual(self.stub.hits[0][2]["X-Render"], "1")
        self.assertEqual(wx.pages_md("https://example.com/a b"), "# hi\n")
        self.assertEqual(self.stub.hits[1][1], "/pages/md?url=https%3A%2F%2Fexample.com%2Fa%20b")

    def test_crawl_events_stream(self):
        def r(h, b):
            body = (b'data: {"id":"j","status":"running","completed":1,"total":3}\n\n'
                    b'data: {"id":"j","status":"done","completed":3,"total":3}\r\n\r\n')
            h.reply(200, raw=body, ctype="text/event-stream")

        self.stub.responder = r
        got = [e["status"] for e in self.client().crawl_events("j")]
        self.assertEqual(got, ["running", "done"])
        self.assertEqual(self.stub.hits[0][1], "/crawl/j/events")

    def test_crawl_events_error_event_raises(self):
        self.stub.responder = lambda h, b: h.reply(
            200, raw=b'event: error\ndata: {"error":"nope"}\n\n', ctype="text/event-stream")
        with self.assertRaisesRegex(WebXError, "nope"):
            list(self.client().crawl_events("x"))

    def test_update_schedule_patches(self):
        self.stub.responder = lambda h, b: h.reply(200, {"ok": True})
        self.client().update_schedule("s1", enabled=False)
        method, path, _, body = self.stub.hits[0]
        self.assertEqual((method, path, json.loads(body)), ("PATCH", "/schedules/s1", {"enabled": False}))

    def test_crawl_polls_to_completion(self):
        polls = {"i": 0}

        def r(h, b):
            if h.command == "POST":
                return h.reply(200, {"id": "j1"})
            polls["i"] += 1
            h.reply(200, {"status": "running" if polls["i"] < 2 else "done", "data": [{"url": "u"}]})

        self.stub.responder = r
        job = self.client().crawl("https://e.com", wait=False).poll(interval=0.005)
        self.assertEqual((job.status, job.data), ("done", [{"url": "u"}]))


class HelpersTest(unittest.TestCase):
    def test_parse_retry_after(self):
        self.assertEqual(parse_retry_after("2"), 2.0)
        self.assertIsNone(parse_retry_after(None))
        self.assertAlmostEqual(
            parse_retry_after("Thu, 01 Jan 1970 00:00:10 GMT", now=4.0), 6.0)

    def test_parse_retry_after_malformed_is_none(self):
        for bad in ("soon", "", "   ", "nan", "inf", "Thu, 99 Foo 2020 99:99:99 GMT", "12abc"):
            self.assertIsNone(parse_retry_after(bad), bad)

    def test_parse_retry_after_naive_date_is_utc(self):
        # "-0000" yields a naive datetime from email.utils; it must mean UTC.
        self.assertAlmostEqual(
            parse_retry_after("Thu, 01 Jan 1970 00:00:10 -0000", now=4.0), 6.0)
        self.assertEqual(parse_retry_after("-3"), 0.0)

    def test_backoff_bounds(self):
        self.assertEqual(backoff(3, 0.1, 0.5, rand=lambda: 1.0), 0.5)
        self.assertEqual(backoff(0, 0.1, 0.5, rand=lambda: 0.5), 0.05)


if __name__ == "__main__":
    unittest.main()
