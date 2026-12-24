from __future__ import annotations

import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import MagicMock

SIDECAR_ROOT = Path(__file__).resolve().parents[1]
if str(SIDECAR_ROOT) not in sys.path:
    sys.path.insert(0, str(SIDECAR_ROOT))

from services.account_service import GoGatewayAccountBridge, _to_go_account_payload  # noqa: E402
from services.register_service import RegisterService  # noqa: E402


class TestSidecarBridge(unittest.TestCase):
    def test_payload_conversion(self) -> None:
        converted = _to_go_account_payload({
            "access_token": "tok-1",
            "refresh_token": "rt-1",
            "id_token": "id-1",
            "email": "user@example.com",
            "account_id": "acc-1",
            "type": "Plus",
            "source_type": "codex",
            "status": "限流",
            "proxy": "http://127.0.0.1:8080",
        })
        self.assertEqual(converted["access_token"], "tok-1")
        self.assertEqual(converted["type"], "plus")
        self.assertTrue(converted["is_codex"])
        self.assertEqual(converted["status"], "正常")
        self.assertEqual(converted["email"], "user@example.com")

    def test_push_success_and_refresh_cache(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            bridge = GoGatewayAccountBridge(pending_file=Path(tmpdir) / "pending.jsonl")
            mock_resp = MagicMock()
            mock_resp.status_code = 200
            mock_resp.json.return_value = {"added": 1, "skipped": 0, "refreshed": 1, "errors": []}
            bridge._session.post = MagicMock(return_value=mock_resp)

            res = bridge.add_account_items([{"access_token": "tok-ok", "email": "a@example.com"}])
            self.assertEqual(res["added"], 1)
            self.assertEqual(bridge.pending_count(), 0)

            refresh_res = bridge.refresh_accounts(["tok-ok"])
            self.assertEqual(refresh_res["refreshed"], 1)
            self.assertEqual(refresh_res["errors"], [])
            # 复用入库刷新结果，不再发起额外 HTTP 请求
            self.assertEqual(bridge._session.post.call_count, 1)

    def test_push_preserves_zero_added_count(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            bridge = GoGatewayAccountBridge(pending_file=Path(tmpdir) / "pending.jsonl")
            mock_resp = MagicMock()
            mock_resp.status_code = 200
            mock_resp.json.return_value = {"added": 0, "skipped": 1, "refreshed": 0, "errors": []}
            bridge._session.post = MagicMock(return_value=mock_resp)

            res = bridge.add_account_items([{"access_token": "tok-dup", "email": "dup@example.com"}])
            self.assertEqual(res["added"], 0)
            self.assertEqual(res["skipped"], 1)

    def test_failure_queues_pending_and_flushes(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            bridge = GoGatewayAccountBridge(pending_file=Path(tmpdir) / "pending.jsonl")
            bridge._session.post = MagicMock(side_effect=RuntimeError("gateway down"))

            res = bridge.add_account_items([{"access_token": "tok-queued", "email": "b@example.com"}])
            self.assertEqual(res.get("queued"), 1)
            self.assertEqual(bridge.pending_count(), 1)

            mock_resp = MagicMock()
            mock_resp.status_code = 200
            mock_resp.json.return_value = {"added": 1, "skipped": 0, "refreshed": 1, "errors": []}
            bridge._session.post = MagicMock(return_value=mock_resp)

            flush_res = bridge.flush_pending()
            self.assertEqual(flush_res["flushed"], 1)
            self.assertEqual(flush_res["remaining"], 0)
            self.assertEqual(bridge.pending_count(), 0)

    def test_flush_preserves_same_token_appended_during_inflight_push(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            bridge = GoGatewayAccountBridge(pending_file=Path(tmpdir) / "pending.jsonl")
            bridge._append_pending([{"access_token": "tok-same", "email": "same@example.com"}])

            def _push_and_append(*_args, **_kwargs):
                # 模拟补推网络 I/O 期间又有同 token 新记录追加，不应被旧补推误删
                bridge._append_pending([{"access_token": "tok-same", "email": "same@example.com"}])
                resp = MagicMock()
                resp.status_code = 200
                resp.json.return_value = {"added": 1, "skipped": 0, "refreshed": 1, "errors": []}
                return resp

            bridge._session.post = MagicMock(side_effect=_push_and_append)
            flush_res = bridge.flush_pending()
            self.assertEqual(flush_res["flushed"], 1)
            self.assertEqual(flush_res["remaining"], 1)
            self.assertEqual(bridge.pending_count(), 1)

    def test_flush_isolates_permanent_400_record_to_dead_letter(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            pending_file = Path(tmpdir) / "pending.jsonl"
            dead_file = Path(tmpdir) / "failed.jsonl"
            bridge = GoGatewayAccountBridge(pending_file=pending_file, dead_letter_file=dead_file)
            bridge._append_pending([
                {"access_token": "tok-bad", "email": "bad@example.com"},
                {"access_token": "tok-good", "email": "good@example.com"},
            ])

            def _mock_post(_url, json=None, **_kwargs):
                resp = MagicMock()
                tokens = [item["access_token"] for item in (json or [])]
                if "tok-bad" in tokens:
                    resp.status_code = 400
                    resp.text = "invalid token claims"
                    return resp
                resp.status_code = 200
                resp.json.return_value = {"added": len(tokens), "skipped": 0, "refreshed": len(tokens), "errors": []}
                return resp

            bridge._session.post = MagicMock(side_effect=_mock_post)
            flush_res = bridge.flush_pending()
            self.assertEqual(flush_res["flushed"], 1)
            self.assertEqual(flush_res["dead_lettered"], 1)
            self.assertEqual(flush_res["remaining"], 0)
            self.assertTrue(dead_file.exists())

    def test_list_accounts_paginates_and_raises_on_gateway_error(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            bridge = GoGatewayAccountBridge(pending_file=Path(tmpdir) / "pending.jsonl")

            page1 = MagicMock()
            page1.status_code = 200
            page1.json.return_value = {
                "items": [{"email": f"u{i}@example.com", "effective_status": "正常"} for i in range(500)],
                "total": 502,
            }
            page2 = MagicMock()
            page2.status_code = 200
            page2.json.return_value = {
                "items": [{"email": "u500@example.com"}, {"email": "u501@example.com"}],
                "total": 502,
            }
            bridge._session.get = MagicMock(side_effect=[page1, page2])
            items = bridge.list_accounts()
            self.assertEqual(len(items), 502)

            err_resp = MagicMock()
            err_resp.status_code = 401
            bridge._session.get = MagicMock(return_value=err_resp)
            with self.assertRaises(RuntimeError):
                bridge.list_accounts()

    def test_get_account_summary_matches_go_gateway_and_raises_on_error(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            bridge = GoGatewayAccountBridge(pending_file=Path(tmpdir) / "pending.jsonl")
            ok_resp = MagicMock()
            ok_resp.status_code = 200
            ok_resp.json.return_value = {"total": 50, "active": 42, "quota": 264, "limited": 5, "abnormal": 3}
            bridge._session.get = MagicMock(return_value=ok_resp)

            summary = bridge.get_account_summary()
            self.assertEqual(summary["active"], 42)
            self.assertEqual(summary["quota"], 264)

            err_resp = MagicMock()
            err_resp.status_code = 500
            bridge._session.get = MagicMock(return_value=err_resp)
            with self.assertRaises(RuntimeError):
                bridge.get_account_summary()

    def test_available_account_filter(self) -> None:
        self.assertTrue(GoGatewayAccountBridge._is_image_account_available({"effective_status": "正常"}))
        self.assertFalse(GoGatewayAccountBridge._is_image_account_available({"effective_status": "冷却中", "status": "正常"}))
        self.assertTrue(GoGatewayAccountBridge._is_image_account_available({"status": "正常"}))

    def test_register_service_redacts_and_preserves_provider_secrets(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            svc = RegisterService(Path(tmpdir) / "register.json")
            svc.update({
                "mail": {
                    "providers": [
                        {
                            "id": "p-cf",
                            "type": "cloudflare_temp_email",
                            "enable": True,
                            "api_base": "https://cf.example.com",
                            "admin_password": "super-secret-password",
                            "domain": ["example.com"],
                        }
                    ]
                }
            })
            snap = svc.get()
            p = snap["mail"]["providers"][0]
            self.assertEqual(p["admin_password"], "")
            self.assertTrue(p.get("has_admin_password"))

            # 前端回传脱敏快照（admin_password 为空且带 has_admin_password）不得覆盖原密钥
            svc.update({"mail": {"providers": [p]}})
            self.assertEqual(svc._config["mail"]["providers"][0]["admin_password"], "super-secret-password")
            self.assertNotIn("has_admin_password", svc._config["mail"]["providers"][0])


if __name__ == "__main__":
    unittest.main()
