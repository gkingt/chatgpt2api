from __future__ import annotations

import os
from pathlib import Path
from typing import Any

from utils.json_store import file_lock, load_json_config, save_json_config

BASE_DIR = Path(__file__).resolve().parents[1]
DATA_DIR = Path(os.getenv("REGISTER_DATA_DIR") or (BASE_DIR / "data")).resolve()
CONFIG_FILE = Path(os.getenv("REGISTER_CONFIG_FILE") or (DATA_DIR / "sidecar_config.json")).resolve()

DEFAULT_PROXY_RUNTIME: dict[str, Any] = {
    "enabled": False,
    "egress_mode": "direct",
    "proxy_url": "",
    "resource_proxy_url": "",
    "skip_ssl_verify": False,
    "reset_session_status_codes": [403],
    "clearance": {
        "enabled": False,
        "mode": "none",
        "cf_cookies": "",
        "cf_clearance": "",
        "user_agent": (
            "Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
            "AppleWebKit/537.36 (KHTML, like Gecko) "
            "Chrome/145.0.0.0 Safari/537.36"
        ),
        "browser": "chrome",
        "flaresolverr_url": "",
        "timeout_sec": 60,
        "refresh_interval": 3600,
        "warm_up_on_start": False,
    },
}


def _env_bool(name: str, default: bool) -> bool:
    raw = os.getenv(name)
    if raw is None:
        return default
    return raw.strip().lower() in {"1", "true", "yes", "on"}


class SidecarConfig:
    def __init__(self, path: Path) -> None:
        self.path = path
        self.backup_path = path.with_name(path.name + ".bak")
        self._lock = file_lock(path)
        DATA_DIR.mkdir(parents=True, exist_ok=True)
        self.data, _ = load_json_config(self.path, self.backup_path)

    @property
    def auth_key(self) -> str:
        return str(
            os.getenv("REGISTER_AUTH_KEY")
            or os.getenv("CHATGPT2API_AUTH_KEY")
            or self.data.get("auth-key")
            or ""
        ).strip()

    @property
    def target_api_base_url(self) -> str:
        return str(
            os.getenv("TARGET_API_BASE_URL")
            or self.data.get("target_api_base_url")
            or "http://127.0.0.1:3000"
        ).strip().rstrip("/")

    @property
    def target_api_key(self) -> str:
        return str(
            os.getenv("TARGET_API_KEY")
            or os.getenv("CHATGPT2API_AUTH_KEY")
            or self.data.get("target_api_key")
            or self.auth_key
        ).strip()

    @property
    def sync_timeout_secs(self) -> float:
        raw = os.getenv("SYNC_TIMEOUT_SECS") or self.data.get("sync_timeout_secs") or 30
        try:
            return max(3.0, float(raw))
        except (TypeError, ValueError):
            return 30.0

    def get_proxy_settings(self) -> str:
        return str(os.getenv("REGISTER_PROXY") or self.data.get("proxy") or "").strip()

    def get_proxy_runtime_settings(self) -> dict[str, Any]:
        stored = self.data.get("proxy_runtime")
        runtime = dict(DEFAULT_PROXY_RUNTIME)
        clearance = dict(DEFAULT_PROXY_RUNTIME["clearance"])
        if isinstance(stored, dict):
            runtime.update({k: v for k, v in stored.items() if k != "clearance"})
            if isinstance(stored.get("clearance"), dict):
                clearance.update(stored["clearance"])
        if os.getenv("CHATGPT2API_PROXY_RUNTIME_ENABLED") is not None:
            runtime["enabled"] = _env_bool("CHATGPT2API_PROXY_RUNTIME_ENABLED", False)
        if os.getenv("CHATGPT2API_PROXY_RUNTIME_EGRESS_MODE"):
            runtime["egress_mode"] = os.getenv("CHATGPT2API_PROXY_RUNTIME_EGRESS_MODE", "").strip().lower()
        if os.getenv("CHATGPT2API_PROXY_RUNTIME_PROXY_URL"):
            runtime["proxy_url"] = os.getenv("CHATGPT2API_PROXY_RUNTIME_PROXY_URL", "").strip()
        if os.getenv("CHATGPT2API_PROXY_RUNTIME_CLEARANCE_ENABLED") is not None:
            clearance["enabled"] = _env_bool("CHATGPT2API_PROXY_RUNTIME_CLEARANCE_ENABLED", False)
        if os.getenv("CHATGPT2API_PROXY_RUNTIME_CLEARANCE_MODE"):
            clearance["mode"] = os.getenv("CHATGPT2API_PROXY_RUNTIME_CLEARANCE_MODE", "").strip().lower()
        if os.getenv("CHATGPT2API_FLARESOLVERR_URL"):
            clearance["flaresolverr_url"] = os.getenv("CHATGPT2API_FLARESOLVERR_URL", "").strip()
        runtime["clearance"] = clearance
        return runtime

    def update(self, patch: dict[str, Any]) -> dict[str, Any]:
        with self._lock:
            next_data = dict(self.data)
            next_data.update(patch)
            self.data = next_data
            save_json_config(self.path, self.data, self.backup_path)
            return dict(self.data)


config = SidecarConfig(CONFIG_FILE)
