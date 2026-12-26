import json
import sys
import threading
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
    service.update(AUTO)
    summary = account_service.get_account_summary
    with patch.object(service, "_start_locked") as start:
        # 1. pending 积压达到上限（25）时暂停自动启动，防止死号永动机空转
        summary.return_value = {
            "quota": 500,
            "active": 30,
            "verified_quota": 20,
            "verified_active": 2,
            "pending_count": 25,
        }
        service.auto_start_if_quota_low(service._generation)
        start.assert_not_called()

        # 2. pending 消化后，虽然总 quota=300 >= 100，但真实可信 verified_quota=40 < 100，应及时触发补号
        summary.return_value = {
            "quota": 300,
            "active": 12,
            "verified_quota": 40,
            "verified_active": 2,
            "pending_count": 10,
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
    # start() 读取第 1 次，循环内第 2 次背压暂缓提交（任务不退出），第 3 次积压消化恢复提交，第 4 次达标结束
    summary.side_effect = [
        {"quota": 500, "active": 30, "verified_quota": 20, "verified_active": 2, "pending_count": 25},
        {"quota": 500, "active": 30, "verified_quota": 20, "verified_active": 2, "pending_count": 25},
        {"quota": 200, "active": 10, "verified_quota": 40, "verified_active": 4, "pending_count": 5},
        {"quota": 300, "active": 12, "verified_quota": 250, "verified_active": 10, "pending_count": 2},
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


