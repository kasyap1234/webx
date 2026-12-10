"""HTTP transport: timeouts, bounded retries with jittered backoff, SSE.

Stdlib only (urllib). Kept separate from the API surface in client.py.
"""

from __future__ import annotations

import datetime
import email.utils
import json
import math
import random
import socket
import time
import urllib.error
import urllib.request
import uuid
from typing import Any, Dict, Iterator, Optional

from .errors import WebXError

RETRY_STATUS = frozenset({429, 500, 502, 503, 504})
MAX_RETRY_AFTER = 60.0


def parse_retry_after(value: Optional[str], now: Optional[float] = None) -> Optional[float]:
    """Retry-After → seconds (delta-seconds or HTTP-date), or None if absent or malformed.

    A date without a zone is read as UTC, as RFC 9110 dates are always GMT."""
    if not value or not value.strip():
        return None
    value = value.strip()
    try:
        secs = float(value)
    except ValueError:
        pass
    else:
        return max(0.0, secs) if math.isfinite(secs) else None
    try:
        parsed = email.utils.parsedate_to_datetime(value)
    except (TypeError, ValueError, IndexError, OverflowError):
        return None
    if parsed is None:
        return None
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=datetime.timezone.utc)
    now = time.time() if now is None else now
    return max(0.0, parsed.timestamp() - now)


def backoff(attempt: int, base: float, cap: float, rand=random.random) -> float:
    """Full-jitter exponential backoff: uniform in [0, min(cap, base * 2**attempt)]."""
    return rand() * min(cap, base * 2 ** attempt)


def error_from_body(status: int, raw: str, reason: str = "") -> WebXError:
    msg, code, payment = raw or reason, "", None
    try:
        err = json.loads(raw)
        if isinstance(err, dict):
            msg = err.get("error", msg)
            code = err.get("code", "")
            payment = err.get("payment")
    except ValueError:
        pass
    return WebXError(msg, status=status, code=code, payment=payment)


class Transport:
    def __init__(self, base: str, api_key: Optional[str], timeout: float,
                 max_retries: int, retry_base: float, retry_max: float,
                 sleep=time.sleep):
        self.base = base
        self.api_key = api_key
        self.timeout = timeout
        self.max_retries = max_retries
        self.retry_base = retry_base
        self.retry_max = retry_max
        self._sleep = sleep

    def _build(self, method: str, path: str, body: Optional[dict],
               headers: Optional[Dict[str, str]]) -> urllib.request.Request:
        h = dict(headers or {})
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            h["Content-Type"] = "application/json"
            if method == "POST":
                # One key per logical call, reused across retries → server can dedupe jobs.
                h["Idempotency-Key"] = uuid.uuid4().hex
        if self.api_key:
            h["Authorization"] = f"Bearer {self.api_key}"
        return urllib.request.Request(self.base + path, data=data, method=method, headers=h)

    def open(self, method: str, path: str, body: Optional[dict] = None,
             headers: Optional[Dict[str, str]] = None, timeout: Optional[float] = None):
        """Return an open 2xx response (caller closes). Retries 429/5xx and
        connection failures up to max_retries; raises WebXError otherwise."""
        req = self._build(method, path, body, headers)
        t = self.timeout if timeout is None else timeout
        for attempt in range(self.max_retries + 1):
            delay: Optional[float] = None
            try:
                return urllib.request.urlopen(req, timeout=t)
            except urllib.error.HTTPError as e:
                with e:
                    raw = e.read().decode(errors="replace")
                failure = error_from_body(e.code, raw, e.reason)
                if e.code not in RETRY_STATUS:
                    raise failure from None
                delay = parse_retry_after(e.headers.get("Retry-After"))
            except urllib.error.URLError as e:
                if isinstance(e.reason, (socket.timeout, TimeoutError)):
                    failure = WebXError(f"request timed out after {t}s", code="timeout")
                else:
                    failure = WebXError(f"connection failed: {e.reason}", code="connection")
            except (socket.timeout, TimeoutError):
                failure = WebXError(f"request timed out after {t}s", code="timeout")
            except (ConnectionError, OSError) as e:
                failure = WebXError(f"connection failed: {e}", code="connection")
            if attempt >= self.max_retries:
                raise failure
            self._sleep(min(delay, MAX_RETRY_AFTER) if delay is not None
                        else backoff(attempt, self.retry_base, self.retry_max))
        raise AssertionError("unreachable")  # pragma: no cover

    def request(self, method: str, path: str, body: Optional[dict] = None,
                headers: Optional[Dict[str, str]] = None) -> Any:
        """JSON → parsed object; anything else (markdown, text) → str."""
        with self.open(method, path, body, headers) as resp:
            try:
                text = resp.read().decode("utf-8", errors="replace")
            except (socket.timeout, TimeoutError):
                raise WebXError(f"request timed out after {self.timeout}s", code="timeout") from None
        try:
            return json.loads(text)
        except ValueError:
            return text

    def sse(self, path: str) -> Iterator[Dict[str, Any]]:
        """Yield JSON payloads of an SSE stream; an `error` event raises."""
        resp = self.open("GET", path, headers={"Accept": "text/event-stream"})
        with resp:
            event, data = "message", []
            for raw in resp:
                line = raw.decode("utf-8", errors="replace").rstrip("\r\n")
                if line == "":
                    if data:
                        yield from _emit(event, "\n".join(data))
                    event, data = "message", []
                elif line.startswith(":"):
                    continue
                else:
                    field, _, val = line.partition(":")
                    val = val[1:] if val.startswith(" ") else val
                    if field == "event":
                        event = val
                    elif field == "data":
                        data.append(val)
            if data:
                yield from _emit(event, "\n".join(data))


def _emit(event: str, data: str) -> Iterator[Any]:
    try:
        payload: Any = json.loads(data)
    except ValueError:
        payload = data
    if event == "error":
        msg = payload.get("error") if isinstance(payload, dict) else str(payload)
        raise WebXError(msg or "stream error")
    yield payload
