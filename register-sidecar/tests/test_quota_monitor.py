import json
import sys
import threading
import time
from pathlib import Path
from unittest.mock import Mock, patch

import pytest
from pydantic import ValidationError

SIDECAR_ROOT = Path(__file__).resolve().parents[1]
if str(SIDECAR_ROOT) not in sys.path:
    sys.path.insert(0, str(SIDECAR_ROOT))

from api.register import RegisterConfigRequest
from services.register_service import RegisterService, account_service, mail_provider, openai_register


AUTO = {"mode": "quota", "target_quota": 200, "auto_start_register_enabled": True}


@pytest.fixture
def service(tmp_path, monkeypatch):
    monkeypatch.setattr(openai_register, "register_log_sink", None)
    monkeypatch.setattr(openai_register, "config", openai_register.config.copy())
    monkeypatch.setattr(openai_register, "stats", openai_register.stats.copy())
    monkeypatch.setattr(openai_register, "cancel_event", threading.Event())
    monkeypatch.setattr(openai_register, "request_cancel", Mock())
    monkeypatch.setattr(openai_register, "worker", Mock(side_effect=AssertionError("unexpected registration")))
    monkeypatch.setattr(mail_provider, "validate_config", Mock())
    monkeypatch.setattr(mail_provider, "set_cancel_checker", Mock())
    monkeypatch.setattr(account_service, "get_account_summary", Mock(return_value={"quota": 99, "active": 2}))
    svc = RegisterService(tmp_path / "register.json")
    yield svc
    svc.stop_monitor()


def test_config_and_revision(service):
    cfg = json.loads(service.snapshot_json())
    assert cfg["auto_start_register_enabled"] is False
    assert cfg["auto_start_register_min_quota"] == 100
    assert cfg["auto_start_check_interval"] == 30
    for key, value in [("auto_start_register_min_quota", 0), ("auto_start_register_min_quota", 1.5),
                       ("auto_start_check_interval", 4), ("auto_start_check_interval", 3601)]:
        with pytest.raises(ValidationError):
            RegisterConfigRequest(**{key: value})
        with pytest.raises(ValueError):
            service.update({key: value})
    with pytest.raises(ValueError):
        service.update({**AUTO, "target_quota": 100})
    body = RegisterConfigRequest(**AUTO, auto_start_register_min_quota=80, auto_start_check_interval=5)
    cfg = service.update(body.model_dump(exclude_none=True))
    assert cfg["auto_start_register_min_quota"] == 80
    assert cfg["auto_start_check_interval"] == 5
    stopped = service.stop()
    assert not stopped["auto_start_register_enabled"]
    with pytest.raises(ValueError):
        service.update({**AUTO, "config_revision": cfg["config_revision"]})
    assert not RegisterService(service._store_file).get()["auto_start_register_enabled"]
    for mode in ("total", "available"):
        assert not service.update({**AUTO, "mode": mode})["auto_start_register_enabled"]


def test_stop_save_failure_cancels_and_can_be_retried(service):
    service.update(AUTO)
    with patch.object(service, "_save", side_effect=OSError("disk full")):
        with pytest.raises(RuntimeError, match="disk full"):
            service.stop()
    openai_register.request_cancel.assert_called_once()
    assert not service.get()["auto_start_register_enabled"]
    service.stop()
    assert not RegisterService(service._store_file).get()["auto_start_register_enabled"]


def test_resume_and_recheck_after_target(service):
    service.update(AUTO)
    svc = RegisterService(service._store_file)
    summary = account_service.get_account_summary
    summary.side_effect = [{"quota": n, "active": 2} for n in (100, 99, 200, 0, 205)]
    with patch("services.register_service.ThreadPoolExecutor") as executor:
        svc.auto_start_if_quota_low(svc._generation)
        assert svc._runner is None
        for _ in range(2):
            svc.auto_start_if_quota_low(svc._generation)
            svc._runner.join(timeout=2)
            assert not svc._runner.is_alive()
            assert not svc.get()["enabled"]
            assert svc.get()["auto_start_register_enabled"]
            executor.return_value.submit.assert_not_called()
    assert summary.call_count == 5


def test_stop_during_summary(service):
    entered, release = threading.Event(), threading.Event()

    def delayed():
        entered.set()
        assert release.wait(3)
        return {"quota": 0, "active": 0}

    account_service.get_account_summary.side_effect = delayed
    with patch.object(service, "_start_locked") as start:
        service.start_monitor()
        monitor = service._monitor
        service.start_monitor()
        assert service._monitor is monitor
        service.update(AUTO)
        assert entered.wait(2)
        service.stop()
        release.set()
        service.stop_monitor()
        assert not monitor.is_alive()
        start.assert_not_called()


def test_stale_summary_and_cooldown(service):
    service.update(AUTO)
    summary = account_service.get_account_summary
    with patch.object(service, "_start_locked") as start:
        summary.side_effect = [RuntimeError("offline"), {}, {"quota": None, "active": 3}, {"active": 1}]
        for _ in range(4):
            service.auto_start_if_quota_low(service._generation)
        def change_config():
            service.update({"target_quota": 300})
            return {"quota": 0, "active": 0}

        summary.side_effect = change_config
        service.auto_start_if_quota_low(service._generation)
        start.assert_not_called()
    summary.side_effect = None
    with patch.object(threading.Thread, "start", side_effect=RuntimeError("thread error")):
        service.auto_start_if_quota_low(service._generation)
    assert not service.get()["enabled"]
    assert not json.loads(service._store_file.read_text(encoding="utf-8"))["enabled"]
    summary.reset_mock()
    service.update(AUTO)
    service.auto_start_if_quota_low(service._generation)
    summary.assert_not_called()


def test_verified_quota_and_pending_backpressure(service):
    service.update(AUTO)  # target_quota=200, min_quota=100
    summary = account_service.get_account_summary
    with patch.object(service, "_start_locked") as start:
        # 1. pending + suspect 合计达到上限（15）时暂缓启动
        summary.return_value = {
            "quota": 180,
            "active": 16,
            "verified_quota": 20,
            "verified_active": 1,
            "pending_count": 10,
            "suspect_count": 5,
        }
        service.auto_start_if_quota_low(service._generation)
        start.assert_not_called()

        # 2. 虽然 verified_quota=40 < 100，但含待验证总剩余额度 quota=220 >= target_quota(200)，应暂缓等待网关验证，绝不超注
        summary.return_value = {
            "quota": 220,
            "active": 10,
            "verified_quota": 40,
            "verified_active": 2,
            "pending_count": 8,
            "suspect_count": 0,
        }
        service.auto_start_if_quota_low(service._generation)
        start.assert_not_called()

        # 2.5 已验证额度本就满足阈值时应静默返回，不刷暂缓日志
        logs_before = len(service.get()["logs"])
        summary.return_value = {
            "quota": 260,
            "active": 11,
            "verified_quota": 150,
            "verified_active": 6,
            "pending_count": 5,
            "suspect_count": 0,
        }
        service.auto_start_if_quota_low(service._generation)
        start.assert_not_called()
        assert len(service.get()["logs"]) == logs_before

        # 3. 含待验证总额度仍低于目标（150 < 200）且 verified_quota(40) < min_quota(100) 且积压 < 15，应及时触发补号
        summary.return_value = {
            "quota": 150,
            "active": 6,
            "verified_quota": 40,
            "verified_active": 2,
            "pending_count": 4,
            "suspect_count": 0,
        }
        service.auto_start_if_quota_low(service._generation)
        start.assert_called_once()


def test_gateway_summary_preserves_health_fields_end_to_end(service):
    from unittest.mock import MagicMock
    from services.account_service import GoGatewayAccountBridge

    bridge = GoGatewayAccountBridge.__new__(GoGatewayAccountBridge)
    bridge._session = MagicMock()
    bridge._headers = lambda: {}
    bridge._endpoint = lambda p: f"http://gateway.test{p}"

    resp = MagicMock()
    resp.status_code = 200
    resp.json.return_value = {
        "total": 50,
        "active": 30,
        "limited": 20,
        "abnormal": 0,
        "disabled": 0,
        "quota": 500,
        "verified_active": 5,
        "verified_quota": 40,
        "pending_count": 25,
        "suspect_count": 1,
    }
    bridge._session.get.return_value = resp

    parsed = bridge.get_account_summary()
    assert parsed["verified_active"] == 5
    assert parsed["verified_quota"] == 40
    assert parsed["pending_count"] == 25
    assert parsed["suspect_count"] == 1

    account_service.get_account_summary.return_value = parsed
    metrics = service._pool_metrics()
    assert metrics["current_quota"] == 40
    assert metrics["current_available"] == 5
    assert metrics["pending_count"] == 25


def test_backpressure_pauses_without_stopping_and_resumes_when_drained(service):
    service.update({"mode": "available", "target_available": 10, "check_interval": 1, "threads": 1})
    summary = account_service.get_account_summary
    # start() 读取第 1 次，循环内第 2 次 total_available=12 >= 10 暂缓提交等待验证，
    # 第 3 次部分待验证号失效跌回 total_available=6 < 10 自动恢复补号，第 4 次 verified_active=10 精准停止
    summary.side_effect = [
        {"quota": 300, "active": 12, "verified_quota": 50, "verified_active": 2, "pending_count": 10, "suspect_count": 0},
        {"quota": 300, "active": 12, "verified_quota": 50, "verified_active": 2, "pending_count": 10, "suspect_count": 0},
        {"quota": 150, "active": 6, "verified_quota": 100, "verified_active": 4, "pending_count": 2, "suspect_count": 0},
        {"quota": 260, "active": 10, "verified_quota": 260, "verified_active": 10, "pending_count": 0, "suspect_count": 0},
    ]
    submitted_calls = []

    def fake_worker(idx):
        submitted_calls.append(idx)
        return {"ok": True, "index": idx}

    with patch("services.register_service.openai_register.worker", side_effect=fake_worker):
        service.start()
        service._runner.join(timeout=5)
        assert not service._runner.is_alive()
    assert len(submitted_calls) >= 1
    assert summary.call_count >= 4


def test_successful_registration_immediately_refreshes_metrics_before_next_submit(service):
    service.update({"mode": "quota", "target_quota": 200, "check_interval": 60, "threads": 1})
    summary = account_service.get_account_summary
    # 即使 check_interval=60s，第 1 个号注册成功后也应立即重查号池并触发在途额度刹车，不再盲目提交第 2 个号
    summary.side_effect = [
        {"quota": 175, "active": 7, "verified_quota": 175, "verified_active": 7, "pending_count": 0, "suspect_count": 0},
        {"quota": 175, "active": 7, "verified_quota": 175, "verified_active": 7, "pending_count": 0, "suspect_count": 0},
        {"quota": 200, "active": 8, "verified_quota": 175, "verified_active": 7, "pending_count": 1, "suspect_count": 0},
    ]
    submitted_calls = []

    def fake_worker(idx):
        submitted_calls.append(idx)
        return {"ok": True, "index": idx}

    with patch("services.register_service.openai_register.worker", side_effect=fake_worker):
        service.start()
        try:
            deadline = time.monotonic() + 3.0
            while time.monotonic() < deadline and summary.call_count < 3:
                time.sleep(0.05)
            assert summary.call_count == 3
            assert submitted_calls == [1]
        finally:
            service.stop()
            if service._runner:
                service._runner.join(timeout=5)
        assert not service._runner.is_alive()
    assert submitted_calls == [1]


def test_multithread_submit_respects_inflight_backlog_and_available_deficit(service):
    # 1. available 模式：target=10, total_available=9（缺口 1），即使 threads=3 也只允许提交 1 个
    service.update({"mode": "available", "target_available": 10, "check_interval": 60, "threads": 3})
    summary = account_service.get_account_summary
    summary.side_effect = [
        {"quota": 225, "active": 9, "verified_quota": 200, "verified_active": 8, "pending_count": 1, "suspect_count": 0},
        {"quota": 225, "active": 9, "verified_quota": 200, "verified_active": 8, "pending_count": 1, "suspect_count": 0},
        {"quota": 250, "active": 10, "verified_quota": 250, "verified_active": 10, "pending_count": 0, "suspect_count": 0},
    ]
    submitted_available = []
    release_worker = threading.Event()

    def worker_available(idx):
        submitted_available.append(idx)
        release_worker.wait(timeout=2.0)
        return {"ok": True, "index": idx}

    with patch("services.register_service.openai_register.worker", side_effect=worker_available):
        service.start()
        try:
            time.sleep(0.15)
            assert submitted_available == [1]
        finally:
            release_worker.set()
            service._runner.join(timeout=5)
        assert not service._runner.is_alive()
    assert submitted_available == [1]

    # 2. quota 模式：待验证 14 个（上限 15），即使 threads=3 也只允许提交 1 个，避免把积压打到 17
    service.update({"mode": "quota", "target_quota": 600, "check_interval": 60, "threads": 3})
    summary.side_effect = [
        {"quota": 400, "active": 16, "verified_quota": 50, "verified_active": 2, "pending_count": 13, "suspect_count": 1},
        {"quota": 400, "active": 16, "verified_quota": 50, "verified_active": 2, "pending_count": 13, "suspect_count": 1},
        {"quota": 425, "active": 17, "verified_quota": 50, "verified_active": 2, "pending_count": 14, "suspect_count": 1},
    ]
    submitted_quota = []
    release_quota = threading.Event()

    def worker_quota(idx):
        submitted_quota.append(idx)
        release_quota.wait(timeout=2.0)
        return {"ok": True, "index": idx}

    with patch("services.register_service.openai_register.worker", side_effect=worker_quota):
        service.start()
        try:
            time.sleep(0.15)
            assert submitted_quota == [1]
        finally:
            release_quota.set()
            service.stop()
            if service._runner:
                service._runner.join(timeout=5)
        assert not service._runner.is_alive()
    assert submitted_quota == [1]



