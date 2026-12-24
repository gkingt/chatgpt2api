from __future__ import annotations

import asyncio
import hmac

from fastapi import APIRouter, Header, HTTPException
from fastapi.concurrency import run_in_threadpool
from fastapi.responses import StreamingResponse
from pydantic import BaseModel, Field, StrictBool

from services.account_service import account_service
from services.config import config
from services.register_service import register_service


class RegisterConfigRequest(BaseModel):
    config_revision: int | None = None
    mail: dict | None = None
    proxy: str | None = None
    total: int | None = None
    threads: int | None = None
    mode: str | None = None
    target_quota: int | None = None
    auto_start_register_enabled: StrictBool | None = None
    auto_start_register_min_quota: int | None = Field(None, strict=True, ge=1)
    auto_start_check_interval: int | None = Field(None, strict=True, ge=5, le=3600)
    target_available: int | None = None
    check_interval: int | None = None


class OutlookPoolResetRequest(BaseModel):
    scope: str | None = None


def _require_admin(authorization: str | None) -> None:
    scheme, _, token = str(authorization or "").partition(" ")
    if scheme.lower() != "bearer" or not token.strip():
        raise HTTPException(status_code=401, detail={"error": "missing bearer token"})
    expected = config.auth_key
    if not expected or not hmac.compare_digest(token.strip(), expected):
        raise HTTPException(status_code=401, detail={"error": "invalid admin key"})


async def _service_call(fn, *args):
    try:
        return await run_in_threadpool(fn, *args)
    except ValueError as exc:
        raise HTTPException(status_code=400, detail={"error": str(exc)}) from exc
    except Exception as exc:
        raise HTTPException(status_code=500, detail={"error": str(exc)}) from exc


def create_router() -> APIRouter:
    router = APIRouter()

    @router.get("/healthz")
    async def healthz():
        return {
            "status": "ok",
            "service": "register-sidecar",
            "pending_count": account_service.cached_pending_count(),
        }

    @router.get("/api/sync/status")
    async def sync_status(authorization: str | None = Header(default=None)):
        _require_admin(authorization)
        return {"sync": account_service.sync_status()}

    @router.post("/api/sync/retry")
    async def sync_retry(authorization: str | None = Header(default=None)):
        _require_admin(authorization)
        result = await run_in_threadpool(account_service.flush_pending)
        return {"result": result, "sync": account_service.sync_status()}

    @router.get("/api/register")
    async def get_register_config(authorization: str | None = Header(default=None)):
        _require_admin(authorization)
        return {"register": await run_in_threadpool(register_service.get)}

    @router.post("/api/register")
    async def update_register_config(body: RegisterConfigRequest, authorization: str | None = Header(default=None)):
        _require_admin(authorization)
        return {"register": await _service_call(register_service.update, body.model_dump(exclude_none=True))}

    @router.post("/api/register/start")
    async def start_register(authorization: str | None = Header(default=None)):
        _require_admin(authorization)
        return {"register": await _service_call(register_service.start)}

    @router.post("/api/register/stop")
    async def stop_register(authorization: str | None = Header(default=None)):
        _require_admin(authorization)
        return {"register": await _service_call(register_service.stop)}

    @router.post("/api/register/reset")
    async def reset_register(authorization: str | None = Header(default=None)):
        _require_admin(authorization)
        return {"register": await _service_call(register_service.reset)}

    @router.post("/api/register/outlook-pool/reset")
    async def reset_outlook_pool(body: OutlookPoolResetRequest, authorization: str | None = Header(default=None)):
        _require_admin(authorization)
        return {"register": await _service_call(register_service.reset_outlook_pool, body.scope or "all")}

    @router.get("/api/register/events")
    async def register_events(token: str = "", authorization: str | None = Header(default=None)):
        _require_admin(authorization if authorization else f"Bearer {token}")

        async def stream():
            last = ""
            while True:
                payload = await run_in_threadpool(register_service.snapshot_json)
                if payload != last:
                    last = payload
                    yield f"data: {payload}\n\n"
                await asyncio.sleep(0.5)

        return StreamingResponse(stream(), media_type="text/event-stream")

    return router
