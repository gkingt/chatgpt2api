"""OpenAI Sentinel token helpers."""
from __future__ import annotations

import base64
import json
import os
import queue
import random
import re
import shutil
import subprocess
import threading
import time
import uuid
import ssl
import urllib.request
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING
from urllib.parse import urlparse

if TYPE_CHECKING:
    from curl_cffi.requests import Session


class SentinelTokenGenerator:
    MAX_ATTEMPTS = 500_000
    ERROR_PREFIX = "wQ8Lk5FbGpA2NcR9dShT6gYjU7VxZ4D"

    def __init__(self, device_id: str, ua: str, screen_width: int = 1920, screen_height: int = 1080, hardware_concurrency: int = 16):
        self.device_id = device_id
        self.user_agent = ua
        self.screen_width = int(screen_width or 1920)
        self.screen_height = int(screen_height or 1080)
        self.hardware_concurrency = int(hardware_concurrency or 16)
        self.sid = str(uuid.uuid4())

    @staticmethod
    def _fnv1a_32(text: str) -> str:
        h = 2166136261
        for ch in text:
            h ^= ord(ch)
            h = (h * 16777619) & 0xFFFFFFFF
        h ^= h >> 16
        h = (h * 2246822507) & 0xFFFFFFFF
        h ^= h >> 13
        h = (h * 3266489909) & 0xFFFFFFFF
        h ^= h >> 16
        return format(h & 0xFFFFFFFF, "08x")

    def _get_config(self) -> list:
        perf_now = random.uniform(1000, 50000)
        return [
            f"{self.screen_width}x{self.screen_height}",
            time.strftime("%a %b %d %Y %H:%M:%S GMT+0000 (Coordinated Universal Time)", time.gmtime()),
            4294705152,
            random.random(),
            self.user_agent,
            "https://sentinel.openai.com/sentinel/20260219f9f6/sdk.js",
            None,
            None,
            "en-US",
            random.random(),
            random.choice(["vendorSub-undefined", "plugins-undefined", "mimeTypes-undefined", "hardwareConcurrency-undefined"]),
            random.choice(["location", "implementation", "URL", "documentURI", "compatMode"]),
            random.choice(["Object", "Function", "Array", "Number", "parseFloat", "undefined"]),
            perf_now,
            self.sid,
            "",
            self.hardware_concurrency,
            time.time() * 1000 - perf_now,
        ]

    @staticmethod
    def _b64(data) -> str:
        return base64.b64encode(json.dumps(data, separators=(",", ":"), ensure_ascii=False).encode("utf-8")).decode("ascii")

    def generate_requirements_token(self) -> str:
        data = self._get_config()
        data[3] = 1
        data[9] = round(random.uniform(5, 50))
        return "gAAAAAC" + self._b64(data)

    def generate_token(self, seed: str, difficulty: str) -> str:
        start = time.time()
        data = self._get_config()
        difficulty = str(difficulty or "0")
        for i in range(self.MAX_ATTEMPTS):
            data[3] = i
            data[9] = round((time.time() - start) * 1000)
            payload = self._b64(data)
            if self._fnv1a_32(seed + payload)[: len(difficulty)] <= difficulty:
                return "gAAAAAB" + payload + "~S"
        return "gAAAAAB" + self.ERROR_PREFIX + self._b64(str(None))


DEFAULT_SENTINEL_USER_AGENT = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
    "AppleWebKit/537.36 (KHTML, like Gecko) "
    "Chrome/145.0.0.0 Safari/537.36"
)
DEFAULT_SENTINEL_SEC_CH_UA = '"Chromium";v="145", "Google Chrome";v="145", "Not/A)Brand";v="99"'
SENTINEL_SDK_BOOTSTRAP_URL = "https://sentinel.openai.com/backend-api/sentinel/sdk.js"
SENTINEL_OBSERVER_WAIT_MS = 5000
_SDK_SCRIPT_RE = re.compile(r"script\.src\s*=\s*['\"]([^'\"]+/sentinel/([^/'\"]+)/sdk\.js)['\"]")
_SDK_CACHE_TTL = 600
_sdk_cache_lock = threading.Lock()
_sdk_cache: dict[str, str | float] = {}


@dataclass(frozen=True)
class SentinelTokenBundle:
    sentinel_token: str
    oai_sc: str = ""
    so_token: str = ""
    sdk_version: str = ""
    sdk_url: str = ""
    requirements_token_length: int = 0
    sentinel_req_so_required: bool = False


def _json_compact(data) -> str:
    return json.dumps(data, separators=(",", ":"), ensure_ascii=False)


def _sdk_headers(user_agent: str, sec_ch_ua: str, referer: str = "") -> dict[str, str]:
    headers = {
        "Accept": "*/*",
        "Accept-Language": "en-US,en;q=0.9",
        "Cache-Control": "no-cache",
        "Pragma": "no-cache",
        "User-Agent": user_agent,
        "sec-ch-ua": sec_ch_ua,
        "sec-ch-ua-mobile": "?0",
        "sec-ch-ua-platform": '"Windows"',
    }
    if referer:
        headers["Referer"] = referer
    return headers


def _fetch_sdk_text_with_urllib(url: str, headers: dict[str, str], timeout: float = 20) -> tuple[int, str]:
    request = urllib.request.Request(url, headers=headers)
    context = ssl._create_unverified_context()
    with urllib.request.urlopen(request, timeout=timeout, context=context) as response:
        body = response.read().decode("utf-8", "replace")
        return int(response.getcode() or 0), body


def _post_sentinel_req_with_urllib(url: str, payload: str, headers: dict[str, str], timeout: float = 30) -> tuple[int, dict]:
    request = urllib.request.Request(url, data=payload.encode("utf-8"), headers=headers, method="POST")
    context = ssl._create_unverified_context()
    with urllib.request.urlopen(request, timeout=timeout, context=context) as response:
        body = response.read().decode("utf-8", "replace")
        try:
            data = json.loads(body) if body else {}
        except Exception:
            data = {}
        return int(response.getcode() or 0), data if isinstance(data, dict) else {}


def _load_current_sdk(session: "Session", user_agent: str, sec_ch_ua: str) -> tuple[str, str, str]:
    now = time.time()
    with _sdk_cache_lock:
        if (
            _sdk_cache.get("source")
            and _sdk_cache.get("url")
            and _sdk_cache.get("version")
            and now - float(_sdk_cache.get("loaded_at") or 0) < _SDK_CACHE_TTL
        ):
            return str(_sdk_cache["source"]), str(_sdk_cache["url"]), str(_sdk_cache["version"])

    bootstrap_headers = _sdk_headers(
        user_agent,
        sec_ch_ua,
        "https://sentinel.openai.com/backend-api/sentinel/frame.html",
    )
    bootstrap_resp = session.get(
        SENTINEL_SDK_BOOTSTRAP_URL,
        headers=bootstrap_headers,
        timeout=20,
        verify=False,
    )
    bootstrap_status = int(bootstrap_resp.status_code or 0)
    bootstrap_text = str(bootstrap_resp.text or "")
    if bootstrap_status != 200:
        try:
            bootstrap_status, bootstrap_text = _fetch_sdk_text_with_urllib(
                SENTINEL_SDK_BOOTSTRAP_URL,
                bootstrap_headers,
            )
        except Exception:
            pass
    if bootstrap_status != 200:
        raise RuntimeError(f"sentinel_sdk_bootstrap_http_{bootstrap_resp.status_code}")
    match = _SDK_SCRIPT_RE.search(bootstrap_text)
    if not match:
        raise RuntimeError("sentinel_sdk_url_not_found")
    sdk_url, sdk_version = match.group(1), match.group(2)
    sdk_headers = _sdk_headers(user_agent, sec_ch_ua, SENTINEL_SDK_BOOTSTRAP_URL)
    sdk_resp = session.get(
        sdk_url,
        headers=sdk_headers,
        timeout=20,
        verify=False,
    )
    sdk_status = int(sdk_resp.status_code or 0)
    source = str(sdk_resp.text or "")
    if sdk_status != 200 or not source.strip():
        try:
            sdk_status, source = _fetch_sdk_text_with_urllib(sdk_url, sdk_headers)
        except Exception:
            pass
    if sdk_status != 200 or not source.strip():
        raise RuntimeError(f"sentinel_sdk_http_{sdk_resp.status_code}")
    with _sdk_cache_lock:
        _sdk_cache.update({"source": source, "url": sdk_url, "version": sdk_version, "loaded_at": now})
    return source, sdk_url, sdk_version


def _sentinel_base_from_sdk_url(sdk_url: str) -> str:
    parsed = urlparse(sdk_url)
    if not parsed.scheme or not parsed.netloc:
        return "https://sentinel.openai.com/backend-api/sentinel/"
    return f"{parsed.scheme}://{parsed.netloc}/backend-api/sentinel/"


def _extract_oai_sc(sentinel_token: str) -> str:
    try:
        token = str(json.loads(sentinel_token).get("c") or "").strip()
    except Exception:
        token = ""
    return f"0{token}" if token else ""


def _post_sentinel_req(
    session: "Session",
    *,
    sdk_url: str,
    sdk_version: str,
    flow: str,
    p_value: str,
    device_id: str,
    user_agent: str,
    sec_ch_ua: str,
) -> dict:
    base = _sentinel_base_from_sdk_url(sdk_url)
    origin = base.split("/backend-api/", 1)[0]
    url = f"{base}req"
    payload = _json_compact({"p": p_value, "id": device_id, "flow": flow})
    headers = {
        **_sdk_headers(user_agent, sec_ch_ua, f"{base}frame.html?sv={sdk_version}"),
        "Content-Type": "text/plain;charset=UTF-8",
        "Origin": origin,
    }
    resp = session.post(
        url,
        data=payload,
        headers=headers,
        timeout=30,
        verify=False,
    )
    try:
        data = resp.json() if resp.text else {}
    except Exception:
        data = {}
    if resp.status_code != 200 or not isinstance(data, dict) or not data.get("token"):
        try:
            fallback_status, fallback_data = _post_sentinel_req_with_urllib(url, payload, headers)
            if fallback_status == 200 and fallback_data.get("token"):
                return fallback_data
        except Exception:
            pass
    if resp.status_code != 200 or not isinstance(data, dict) or not data.get("token"):
        detail = _json_compact(data)[:500] if data else str(getattr(resp, "text", "") or "")[:500]
        raise RuntimeError(f"sentinel_req_failed_{resp.status_code}: {detail}")
    return data


def _run_official_sdk(
    session: "Session",
    device_id: str,
    flow: str,
    *,
    user_agent: str,
    sec_ch_ua: str,
    include_so: bool,
    observer_wait_ms: int,
    screen_width: int = 1920,
    screen_height: int = 1080,
    hardware_concurrency: int = 16,
) -> SentinelTokenBundle:
    node = shutil.which("node")
    if not node:
        raise RuntimeError("node_not_available_for_sentinel_sdk")
    sdk_source, sdk_url, sdk_version = _load_current_sdk(session, user_agent, sec_ch_ua)
    runner = Path(__file__).with_name("sentinel_sdk_runner.js")
    if not runner.exists():
        raise RuntimeError("sentinel_sdk_runner_missing")

    proc = subprocess.Popen(
        [node, str(runner)],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        encoding="utf-8",
        errors="replace",
        bufsize=1,
        env={**os.environ, "NODE_NO_WARNINGS": "1"},
    )
    assert proc.stdin is not None and proc.stdout is not None and proc.stderr is not None
    stdout_lines: queue.Queue[str | None] = queue.Queue()

    def _stderr_preview() -> str:
        try:
            return str(proc.stderr.read() or "")[:500]
        except Exception:
            return ""

    def _write_json(payload: dict, context: str, ignore_clean_close: bool = False) -> bool:
        line = _json_compact(payload) + "\n"
        exit_code = proc.poll()
        if exit_code is not None:
            if ignore_clean_close and exit_code == 0:
                return False
            detail = f"context={context}, exit_code={exit_code}"
            stderr_text = _stderr_preview()
            if stderr_text:
                detail += f", stderr={stderr_text}"
            raise RuntimeError(f"sentinel_sdk_pipe_closed({detail})")
        try:
            proc.stdin.write(line)
            proc.stdin.flush()
        except OSError as exc:
            if ignore_clean_close and proc.poll() == 0:
                return False
            detail = f"context={context}, error={exc}, exit_code={proc.poll()}"
            stderr_text = _stderr_preview()
            if stderr_text:
                detail += f", stderr={stderr_text}"
            raise RuntimeError(f"sentinel_sdk_pipe_write_failed({detail})") from exc
        return True

    def _read_stdout() -> None:
        try:
            for output_line in proc.stdout:
                stdout_lines.put(output_line)
        finally:
            stdout_lines.put(None)

    stdout_thread = threading.Thread(target=_read_stdout, daemon=True)
    stdout_thread.start()

    _write_json(
        {
            "type": "start",
            "flow": flow,
            "deviceId": device_id,
            "userAgent": user_agent,
            "sdkSource": sdk_source,
            "sdkUrl": sdk_url,
            "sdkVersion": sdk_version,
            "includeSo": include_so,
            "observerWaitMs": max(0, int(observer_wait_ms or 0)),
            "pageUrl": "https://auth.openai.com/about-you",
            "screenWidth": int(screen_width or 1920),
            "screenHeight": int(screen_height or 1080),
            "hardwareConcurrency": int(hardware_concurrency or 16),
        },
        "start",
    )

    first_p_len = 0
    req_count = 0
    last_event = "started"
    so_required = False
    deadline = time.time() + max(45, observer_wait_ms / 1000 + 45)
    try:
        while time.time() < deadline:
            try:
                line = stdout_lines.get(timeout=0.5)
            except queue.Empty:
                if proc.poll() is not None:
                    break
                continue
            if line is None:
                if proc.poll() is not None:
                    break
                continue
            try:
                message = json.loads(line)
            except Exception:
                continue
            msg_type = str(message.get("type") or "")
            if msg_type == "sentinel_req":
                last_event = "sentinel_req"
                req_count += 1
                p_value = str(message.get("p") or "")
                first_p_len = first_p_len or len(p_value)
                try:
                    req_data = _post_sentinel_req(
                        session,
                        sdk_url=sdk_url,
                        sdk_version=sdk_version,
                        flow=str(message.get("flow") or flow),
                        p_value=p_value,
                        device_id=device_id,
                        user_agent=user_agent,
                        sec_ch_ua=sec_ch_ua,
                    )
                    so_required = so_required or bool((req_data.get("so") or {}).get("required"))
                    response = {
                        "type": "sentinel_req_result",
                        "requestId": message.get("requestId"),
                        "result": {"cachedChatReq": req_data, "cachedProof": p_value},
                    }
                except Exception as error:
                    response = {
                        "type": "sentinel_req_result",
                        "requestId": message.get("requestId"),
                        "error": str(error),
                    }
                _write_json(response, f"sentinel_req_result:{message.get('requestId')}", ignore_clean_close=req_count > 1)
                continue
            if msg_type == "result":
                last_event = "result"
                sentinel_token = str(message.get("token") or "")
                if not sentinel_token:
                    raise RuntimeError("sentinel_sdk_empty_token")
                return SentinelTokenBundle(
                    sentinel_token=sentinel_token,
                    oai_sc=_extract_oai_sc(sentinel_token),
                    so_token=str(message.get("soToken") or ""),
                    sdk_version=sdk_version,
                    sdk_url=sdk_url,
                    requirements_token_length=first_p_len,
                    sentinel_req_so_required=so_required,
                )
            if msg_type == "error":
                last_event = "error"
                raise RuntimeError(str(message.get("message") or "sentinel_sdk_error"))
        exit_code = proc.poll()
        stderr_text = _stderr_preview() if exit_code is not None else ""
        detail = f"last_event={last_event}, req_count={req_count}, p_len={first_p_len}, exit_code={exit_code}"
        if stderr_text:
            detail += f", stderr={stderr_text}"
        raise RuntimeError(f"sentinel_sdk_timeout({detail})")
    finally:
        if proc.poll() is None:
            try:
                proc.terminate()
                proc.wait(timeout=2)
            except Exception:
                proc.kill()
                try:
                    proc.wait(timeout=2)
                except Exception:
                    pass
        try:
            if proc.stderr is not None:
                proc.stderr.read()
        except Exception:
            pass
        for stream in (proc.stdin, proc.stdout, proc.stderr):
            if stream is not None:
                try:
                    stream.close()
                except Exception:
                    pass


def _build_legacy_sentinel_token(
    session: "Session",
    device_id: str,
    flow: str,
    *,
    user_agent: str = "",
    sec_ch_ua: str = "",
    screen_width: int = 1920,
    screen_height: int = 1080,
    hardware_concurrency: int = 16,
) -> tuple[str, str]:
    ua = user_agent or DEFAULT_SENTINEL_USER_AGENT
    ch_ua = sec_ch_ua or DEFAULT_SENTINEL_SEC_CH_UA
    generator = SentinelTokenGenerator(
        device_id,
        ua,
        screen_width=screen_width,
        screen_height=screen_height,
        hardware_concurrency=hardware_concurrency,
    )
    resp = session.post(
        "https://sentinel.openai.com/backend-api/sentinel/req",
        data=_json_compact({"p": generator.generate_requirements_token(), "id": device_id, "flow": flow}),
        headers={
            "Content-Type": "text/plain;charset=UTF-8",
            "Referer": "https://sentinel.openai.com/backend-api/sentinel/frame.html",
            "Origin": "https://sentinel.openai.com",
            "User-Agent": ua,
            "sec-ch-ua": ch_ua,
            "sec-ch-ua-mobile": "?0",
            "sec-ch-ua-platform": '"Windows"',
        },
        timeout=20,
        verify=False,
    )

    try:
        data = resp.json() if resp.text else {}
    except Exception:
        fallback = _json_compact({"p": generator.generate_requirements_token(), "t": "", "c": "", "id": device_id, "flow": flow})
        return fallback, ""

    token = str(data.get("token") or "").strip()
    if resp.status_code != 200 or not token:
        raise RuntimeError(f"sentinel_req_failed_{resp.status_code}")
    pow_data = data.get("proofofwork") or {}
    p_value = (
        generator.generate_token(str(pow_data.get("seed") or ""), str(pow_data.get("difficulty") or "0"))
        if pow_data.get("required") and pow_data.get("seed")
        else generator.generate_requirements_token()
    )
    sentinel_value = _json_compact({"p": p_value, "t": "", "c": token, "id": device_id, "flow": flow})
    return sentinel_value, "0" + token


def build_sentinel_tokens(
    session: "Session",
    device_id: str,
    flow: str,
    *,
    user_agent: str = "",
    sec_ch_ua: str = "",
    include_so: bool = False,
    observer_wait_ms: int = SENTINEL_OBSERVER_WAIT_MS,
    screen_width: int = 1920,
    screen_height: int = 1080,
    hardware_concurrency: int = 16,
) -> SentinelTokenBundle:
    ua = user_agent or DEFAULT_SENTINEL_USER_AGENT
    ch_ua = sec_ch_ua or DEFAULT_SENTINEL_SEC_CH_UA
    try:
        last_error: Exception | None = None
        for _attempt in range(2 if include_so else 1):
            try:
                bundle = _run_official_sdk(
                    session,
                    device_id,
                    flow,
                    user_agent=ua,
                    sec_ch_ua=ch_ua,
                    include_so=include_so,
                    observer_wait_ms=observer_wait_ms,
                    screen_width=screen_width,
                    screen_height=screen_height,
                    hardware_concurrency=hardware_concurrency,
                )
                break
            except Exception as exc:
                last_error = exc
                if not include_so or not any(marker in str(exc) for marker in (
                    "sentinel_sdk_pipe_closed",
                    "sentinel_sdk_pipe_write_failed",
                    "sentinel_sdk_timeout",
                )):
                    raise
        else:
            raise last_error or RuntimeError("sentinel_sdk_failed")
        if include_so and not bundle.so_token:
            raise RuntimeError("sentinel_sdk_so_token_missing")
        return bundle
    except Exception:
        if include_so:
            raise
        sentinel_token, oai_sc = _build_legacy_sentinel_token(
            session,
            device_id,
            flow,
            user_agent=ua,
            sec_ch_ua=ch_ua,
            screen_width=screen_width,
            screen_height=screen_height,
            hardware_concurrency=hardware_concurrency,
        )
        return SentinelTokenBundle(sentinel_token=sentinel_token, oai_sc=oai_sc)


def build_sentinel_token(
    session: "Session",
    device_id: str,
    flow: str,
    *,
    user_agent: str = "",
    sec_ch_ua: str = "",
    screen_width: int = 1920,
    screen_height: int = 1080,
    hardware_concurrency: int = 16,
) -> tuple[str, str]:
    bundle = build_sentinel_tokens(
        session,
        device_id,
        flow,
        user_agent=user_agent,
        sec_ch_ua=sec_ch_ua,
        screen_width=screen_width,
        screen_height=screen_height,
        hardware_concurrency=hardware_concurrency,
    )
    return bundle.sentinel_token, bundle.oai_sc
