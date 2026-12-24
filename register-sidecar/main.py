from __future__ import annotations

import asyncio
import os
from contextlib import asynccontextmanager

import uvicorn
from fastapi import FastAPI
from fastapi.middleware.cors import CORSMiddleware

from api.register import create_router
from services.account_service import account_service
from services.config import config
from services.register_service import register_service


def create_app() -> FastAPI:
    @asynccontextmanager
    async def lifespan(_: FastAPI):
        if not config.auth_key:
            raise RuntimeError("请先在环境变量 REGISTER_AUTH_KEY 中设置独立的注册机管理密钥")
        account_service.start_background_sync(interval_secs=30.0)
        try:
            register_service.start_monitor()
            yield
        finally:
            await asyncio.to_thread(register_service.stop_monitor)
            account_service.stop_background_sync()

    app = FastAPI(title="chatgpt2api-register-sidecar", version="1.0.0", lifespan=lifespan)
    app.add_middleware(
        CORSMiddleware,
        allow_origins=["*"],
        allow_credentials=False,
        allow_methods=["*"],
        allow_headers=["*"],
    )
    app.include_router(create_router())
    return app


app = create_app()

if __name__ == "__main__":
    host = os.getenv("BIND_ADDR", "127.0.0.1") or "127.0.0.1"
    port = int(os.getenv("PORT", "8100"))
    uvicorn.run(app, host=host, port=port, access_log=False, log_level="info")
