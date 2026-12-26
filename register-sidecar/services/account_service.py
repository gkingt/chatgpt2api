from __future__ import annotations

import json
import threading
import time
import uuid
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

import requests

from services.config import DATA_DIR, config

PENDING_SYNC_FILE = DATA_DIR / "pending_sync_accounts.jsonl"
DEAD_LETTER_SYNC_FILE = DATA_DIR / "failed_sync_accounts.jsonl"
MAX_FLUSH_BATCH_SIZE = 20


class GatewayPermanentPayloadError(RuntimeError):
    """Go 网关返回 400/422 等永久数据格式错误，不应无限阻塞整批补推。"""


def _clean(value: object) -> str:
    return str(value or "").strip()


def _to_go_account_payload(item: dict[str, Any]) -> dict[str, Any]:
    """将注册机产出的账号 dict 转换为 Go v2 POST /api/accounts 期望的 AccountRequest 格式。"""
    source_type = _clean(item.get("source_type")).lower()
    export_type = _clean(item.get("export_type")).lower()
    account_type = _clean(item.get("type")).lower() or "free"
    status = _clean(item.get("status")) or "正常"
    if status == "限流":
        status = "正常"
    payload: dict[str, Any] = {
        "access_token": _clean(item.get("access_token") or item.get("accessToken")),
        "refresh_token": _clean(item.get("refresh_token") or item.get("refreshToken")),
        "id_token": _clean(item.get("id_token") or item.get("idToken")),
        "account_id": _clean(item.get("account_id") or item.get("accountId")),
        "type": account_type,
        "is_codex": bool(item.get("is_codex")) or source_type == "codex" or export_type == "codex",
        "status": status,
        "proxy": _clean(item.get("proxy")),
        "created_at": _clean(item.get("created_at")) or datetime.now(timezone.utc).isoformat(),
    }
    email = _clean(item.get("email"))
    if email:
        payload["email"] = email
    user_id = _clean(item.get("user_id") or item.get("userId"))
    if user_id:
        payload["user_id"] = user_id
    return payload


def _strip_internal_fields(item: dict[str, Any]) -> dict[str, Any]:
    return {k: v for k, v in item.items() if not str(k).startswith("_")}


class GoGatewayAccountBridge:
    """实现与原 account_service 兼容的最小接口，将新注册账号自动推送至 Go 主网关。

    推送失败时自动落盘到 pending_sync_accounts.jsonl（每条附带唯一 _pending_id），
    由独立互斥锁保护的分批补推机制定期重试：
    - 仅确认删除本次实际推成功的 _pending_id，绝不误删补推期间新追加的记录；
    - 遇到 400/422 永久数据错误时逐条隔离写入 failed_sync_accounts.jsonl，绝不阻塞其余正常记录。
    """

    def __init__(self, pending_file: Path = PENDING_SYNC_FILE, dead_letter_file: Path | None = None) -> None:
        self._pending_file = pending_file
        self._dead_letter_file = dead_letter_file or pending_file.with_name(DEAD_LETTER_SYNC_FILE.name)
        self._pending_file.parent.mkdir(parents=True, exist_ok=True)
        self._lock = threading.Lock()
        self._flush_lock = threading.Lock()
        self._session = requests.Session()
        self._last_sync_results: dict[str, dict[str, Any]] = {}
        self._stop_event = threading.Event()
        self._retry_thread: threading.Thread | None = None
        self._total_synced = 0
        self._dead_letter_count = 0
        self._last_error = ""
        self._cached_pending_count = len(self._read_pending_locked())

    def start_background_sync(self, interval_secs: float = 30.0) -> None:
        with self._lock:
            if self._retry_thread is not None and self._retry_thread.is_alive():
                return
            self._stop_event.clear()

            def _worker() -> None:
                while not self._stop_event.wait(interval_secs):
                    try:
                        self.flush_pending()
                    except Exception:
                        pass

            self._retry_thread = threading.Thread(target=_worker, name="sidecar-sync-retry", daemon=True)
            self._retry_thread.start()

    def stop_background_sync(self) -> None:
        self._stop_event.set()
        thread = self._retry_thread
        if thread is not None and thread.is_alive():
            thread.join(timeout=2)

    def _headers(self) -> dict[str, str]:
        return {
            "Authorization": f"Bearer {config.target_api_key}",
            "Content-Type": "application/json",
            "Accept": "application/json",
        }

    def _endpoint(self, path: str) -> str:
        return f"{config.target_api_base_url}{path}"

    def _push_to_gateway(self, payloads: list[dict[str, Any]]) -> dict[str, Any]:
        wire_payloads = [_strip_internal_fields(item) for item in payloads]
        resp = self._session.post(
            self._endpoint("/api/accounts"),
            headers=self._headers(),
            json=wire_payloads,
            timeout=config.sync_timeout_secs,
        )
        if resp.status_code in {400, 422}:
            raise GatewayPermanentPayloadError(
                f"Go gateway rejected /api/accounts payload: HTTP {resp.status_code} {resp.text[:300]}"
            )
        if resp.status_code < 200 or resp.status_code >= 300:
            raise RuntimeError(f"Go gateway rejected /api/accounts: HTTP {resp.status_code} {resp.text[:300]}")
        data = resp.json()
        if not isinstance(data, dict):
            raise RuntimeError("Go gateway /api/accounts returned invalid payload")
        return data

    def _append_pending(self, payloads: list[dict[str, Any]]) -> None:
        with self._lock:
            self._pending_file.parent.mkdir(parents=True, exist_ok=True)
            with self._pending_file.open("a", encoding="utf-8") as fh:
                for item in payloads:
                    record = dict(_strip_internal_fields(item))
                    record["_pending_id"] = uuid.uuid4().hex
                    fh.write(json.dumps(record, ensure_ascii=False) + "\n")
            self._cached_pending_count += len(payloads)

    def _append_dead_letter_locked(self, items: list[dict[str, Any]], reason: str) -> None:
        if not items:
            return
        self._dead_letter_file.parent.mkdir(parents=True, exist_ok=True)
        now_iso = datetime.now(timezone.utc).isoformat()
        with self._dead_letter_file.open("a", encoding="utf-8") as fh:
            for item in items:
                record = dict(_strip_internal_fields(item))
                record["_failed_at"] = now_iso
                record["_failed_reason"] = reason[:300]
                fh.write(json.dumps(record, ensure_ascii=False) + "\n")
        self._dead_letter_count += len(items)

    def _read_pending_locked(self) -> list[dict[str, Any]]:
        if not self._pending_file.exists():
            return []
        items: list[dict[str, Any]] = []
        mutated = False
        for raw_line in self._pending_file.read_text(encoding="utf-8").splitlines():
            line = raw_line.strip()
            if not line:
                continue
            try:
                parsed = json.loads(line)
                if isinstance(parsed, dict) and parsed.get("access_token"):
                    if not parsed.get("_pending_id"):
                        parsed["_pending_id"] = uuid.uuid4().hex
                        mutated = True
                    items.append(parsed)
            except json.JSONDecodeError:
                continue
        if mutated:
            self._write_pending_locked(items)
        self._cached_pending_count = len(items)
        return items

    def _write_pending_locked(self, items: list[dict[str, Any]]) -> None:
        self._cached_pending_count = len(items)
        if not items:
            self._pending_file.unlink(missing_ok=True)
            return
        tmp = self._pending_file.with_suffix(".jsonl.tmp")
        tmp.write_text(
            "\n".join(json.dumps(item, ensure_ascii=False) for item in items) + "\n",
            encoding="utf-8",
        )
        tmp.replace(self._pending_file)

    def cached_pending_count(self) -> int:
        with self._lock:
            return self._cached_pending_count

    def pending_count(self) -> int:
        with self._lock:
            return len(self._read_pending_locked())

    def sync_status(self) -> dict[str, Any]:
        return {
            "target_api_base_url": config.target_api_base_url,
            "pending_count": self.pending_count(),
            "dead_letter_count": self._dead_letter_count,
            "total_synced": self._total_synced,
            "last_error": self._last_error,
        }

    def _remove_pending_ids(self, done_ids: set[str], dead_letter_items: list[tuple[dict[str, Any], str]] | None = None, synced_count: int = 0) -> int:
        with self._lock:
            current = self._read_pending_locked()
            remaining = [item for item in current if item.get("_pending_id") not in done_ids]
            self._write_pending_locked(remaining)
            if dead_letter_items:
                for bad_item, reason in dead_letter_items:
                    self._append_dead_letter_locked([bad_item], reason)
            self._total_synced += synced_count
            return len(remaining)

    def flush_pending(self) -> dict[str, Any]:
        # 独立互斥锁串行化后台定时补推与手动触发补推，防止重复提交与计数翻倍
        with self._flush_lock:
            with self._lock:
                snapshot = self._read_pending_locked()
            if not snapshot:
                return {"flushed": 0, "dead_lettered": 0, "remaining": 0, "error": ""}

            flushed = 0
            dead_lettered = 0
            last_error = ""
            gateway_result: dict[str, Any] | None = None

            for start in range(0, len(snapshot), MAX_FLUSH_BATCH_SIZE):
                batch = snapshot[start : start + MAX_FLUSH_BATCH_SIZE]
                try:
                    gateway_result = self._push_to_gateway(batch)
                    done_ids = {item["_pending_id"] for item in batch}
                    self._remove_pending_ids(done_ids, synced_count=len(batch))
                    flushed += len(batch)
                except GatewayPermanentPayloadError as batch_exc:
                    # 永久数据格式错误：逐条隔离，坏记录移入死信文件，好记录照常入库
                    done_ids: set[str] = set()
                    bad_records: list[tuple[dict[str, Any], str]] = []
                    batch_synced = 0
                    transient_err: Exception | None = None
                    for record in batch:
                        try:
                            gateway_result = self._push_to_gateway([record])
                            done_ids.add(record["_pending_id"])
                            batch_synced += 1
                        except GatewayPermanentPayloadError as item_exc:
                            done_ids.add(record["_pending_id"])
                            bad_records.append((record, str(item_exc)))
                            last_error = str(item_exc)
                        except Exception as item_exc:
                            transient_err = item_exc
                            last_error = str(item_exc)
                            break
                    if done_ids:
                        self._remove_pending_ids(done_ids, dead_letter_items=bad_records, synced_count=batch_synced)
                        flushed += batch_synced
                        dead_lettered += len(bad_records)
                    if transient_err is not None:
                        break
                    if not bad_records and not batch_synced:
                        last_error = str(batch_exc)
                        break
                except Exception as exc:
                    last_error = str(exc)
                    break

            remaining = self.pending_count()
            self._last_error = last_error
            result: dict[str, Any] = {
                "flushed": flushed,
                "dead_lettered": dead_lettered,
                "remaining": remaining,
                "error": last_error,
            }
            if gateway_result is not None:
                result["gateway"] = gateway_result
            return result

    # --- 兼容原 account_service 接口 ---

    def add_account_items(self, items: list[dict[str, Any]]) -> dict[str, Any]:
        payloads = [_to_go_account_payload(item) for item in items if isinstance(item, dict)]
        payloads = [item for item in payloads if item.get("access_token")]
        if not payloads:
            return {"added": 0, "skipped": 0, "items": []}
        try:
            gateway_result = self._push_to_gateway(payloads)
            with self._lock:
                self._total_synced += len(payloads)
                self._last_error = ""
                now_ts = time.time()
                if len(self._last_sync_results) > 500:
                    cutoff = now_ts - 3600
                    self._last_sync_results = {
                        k: v for k, v in self._last_sync_results.items() if float(v.get("ts") or 0) >= cutoff
                    }
                for item in payloads:
                    self._last_sync_results[item["access_token"]] = {
                        "refreshed": int(gateway_result.get("refreshed") or 0),
                        "errors": gateway_result.get("errors") or [],
                        "ts": now_ts,
                    }
            added_raw = gateway_result.get("added")
            added = int(added_raw) if added_raw is not None else 0
            return {
                "added": added,
                "skipped": int(gateway_result.get("skipped") or 0),
                "refreshed": int(gateway_result.get("refreshed") or 0),
                "errors": gateway_result.get("errors") or [],
                "items": payloads,
            }
        except GatewayPermanentPayloadError as exc:
            self._last_error = str(exc)
            with self._lock:
                self._append_dead_letter_locked(payloads, str(exc))
            return {
                "added": 0,
                "skipped": 0,
                "dead_lettered": len(payloads),
                "errors": [{"error": str(exc)}],
                "items": payloads,
            }
        except Exception as exc:
            self._last_error = str(exc)
            self._append_pending(payloads)
            return {
                "added": 0,
                "skipped": 0,
                "queued": len(payloads),
                "errors": [{"error": str(exc)}],
                "items": payloads,
            }

    def refresh_accounts(self, tokens: list[str], *_args: Any, **_kwargs: Any) -> dict[str, Any]:
        """Go 网关的 POST /api/accounts 在入库时已自动刷新账号；这里优先复用入库刷新结果，必要时调用配额刷新接口。"""
        errors: list[dict[str, Any]] = []
        refreshed = 0
        for raw_token in tokens:
            token = _clean(raw_token)
            if not token:
                continue
            with self._lock:
                cached = self._last_sync_results.pop(token, None)
            if cached and not cached.get("errors"):
                refreshed += max(1, int(cached.get("refreshed") or 1))
                continue
            try:
                resp = self._session.post(
                    self._endpoint("/api/accounts/quota/refresh"),
                    headers=self._headers(),
                    json={"access_token": token},
                    timeout=config.sync_timeout_secs,
                )
                if 200 <= resp.status_code < 300:
                    refreshed += 1
                else:
                    errors.append({"token": "registered-account", "error": f"HTTP {resp.status_code}: {resp.text[:200]}"})
            except Exception as exc:
                errors.append({"token": "registered-account", "error": str(exc)})
        return {"refreshed": refreshed, "errors": errors, "items": []}

    def get_account_summary(self) -> dict[str, int]:
        """直接调用 Go 主网关 GET /api/accounts/summary，与号池页面保持 100% 同一口径。"""
        resp = self._session.get(
            self._endpoint("/api/accounts/summary"),
            headers=self._headers(),
            timeout=min(15.0, config.sync_timeout_secs),
        )
        if resp.status_code < 200 or resp.status_code >= 300:
            raise RuntimeError(f"Go gateway /api/accounts/summary returned HTTP {resp.status_code}")
        data = resp.json()
        if not isinstance(data, dict) or any(
            type(data.get(key)) is not int or data[key] < 0 for key in ("active", "quota")
        ):
            raise RuntimeError("Go gateway /api/accounts/summary returned invalid payload")
        result: dict[str, int] = {
            "total": int(data.get("total") or 0),
            "active": int(data.get("active") or 0),
            "limited": int(data.get("limited") or 0),
            "abnormal": int(data.get("abnormal") or 0),
            "disabled": int(data.get("disabled") or 0),
            "quota": int(data.get("quota") or 0),
            "today_images": int(data.get("today_images") or 0),
            "daily_limit": int(data.get("daily_limit") or 0),
        }
        for key in ("verified_active", "verified_quota", "pending_count", "suspect_count"):
            val = data.get(key)
            if type(val) is int and val >= 0:
                result[key] = val
        return result

    def list_accounts(self) -> list[dict[str, Any]]:
        """分页拉取 Go 网关完整账号列表并校验 total 完整性；网关不可达/鉴权失败时显式抛错，绝不静默返回空池。"""
        page = 1
        page_size = 500
        collected: list[dict[str, Any]] = []
        expected_total: int | None = None
        while True:
            resp = self._session.get(
                self._endpoint("/api/accounts"),
                headers=self._headers(),
                params={"page": page, "page_size": page_size},
                timeout=min(15.0, config.sync_timeout_secs),
            )
            if resp.status_code < 200 or resp.status_code >= 300:
                raise RuntimeError(f"Go gateway /api/accounts returned HTTP {resp.status_code}")
            data = resp.json()
            if not isinstance(data, dict) or not isinstance(data.get("items"), list):
                raise RuntimeError("Go gateway /api/accounts returned invalid payload")
            items = data["items"]
            if expected_total is None and isinstance(data.get("total"), (int, float)):
                expected_total = int(data["total"])
            collected.extend(item for item in items if isinstance(item, dict))
            if not items:
                break
            if expected_total is not None and len(collected) >= expected_total:
                break
            if len(items) < page_size:
                break
            page += 1
            if page > 200:
                raise RuntimeError("Go gateway /api/accounts exceeded pagination guard")
        if expected_total is not None and len(collected) < expected_total:
            raise RuntimeError(f"incomplete account snapshot from gateway: got {len(collected)}, expected {expected_total}")
        return collected

    @staticmethod
    def _is_image_account_available(item: dict[str, Any]) -> bool:
        if not isinstance(item, dict):
            return False
        effective = _clean(item.get("effective_status") or item.get("status"))
        return effective == "正常"


account_service = GoGatewayAccountBridge()
