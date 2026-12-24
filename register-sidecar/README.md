# Register Sidecar (Python 注册机旁路服务)

本目录是从原 Python `v1.5.0` 解耦出来的独立自动注册与多邮箱池旁路服务，与高并发 **Go v2 主网关** 彻底隔离：

- 保留原注册机完整能力（无密码注册、Outlook Token 邮箱池、Cloudflare 临时邮箱、MailNest、Sentinel Node SDK、FlareSolverr 清障）。
- 新注册账号自动通过 `POST /api/accounts` 推送到 Go 主网关；若 Go 网关重启或短暂不可达，自动落盘到 `data/pending_sync_accounts.jsonl` 并在后台每 30 秒自动补推，绝不丢号。
- 彻底避免 Node.js 子进程、PoW 计算和邮件轮询影响 Go 主网关的 200 并发吞吐与内存占用。

## 环境变量

| 变量 | 默认值 | 说明 |
|---|---|---|
| `PORT` | `8100` | Sidecar 监听端口 |
| `BIND_ADDR` | `127.0.0.1` | Sidecar 监听地址（默认仅本机；Docker Compose 映射至 `127.0.0.1:8100`） |
| `REGISTER_AUTH_KEY` / `CHATGPT2API_AUTH_KEY` | 无默认值（必填） | 调用 `/api/register/*` 所需的 Bearer 管理员密钥，未配置时拒绝全部管理请求 |
| `TARGET_API_BASE_URL` | `http://127.0.0.1:3000` | Go 主网关地址（Docker Compose 内为 `http://app:80`） |
| `TARGET_API_KEY` | 同 `CHATGPT2API_AUTH_KEY` | 推送账号至 Go 主网关所用的管理员密钥 |
| `REGISTER_DATA_DIR` | `./data` | 注册机配置与待同步队列目录 |
| `REGISTER_PROXY` | 空 | 默认出口代理 |

## 启动方式

### 1. Docker Compose（推荐，与 Go 主网关联动）

```bash
docker compose --profile register up -d --build
```

### 2. 本地运行

```bash
cd register-sidecar
uv sync
TARGET_API_BASE_URL=http://127.0.0.1:3000 CHATGPT2API_AUTH_KEY=your_key uv run python main.py
```

## 接口清单

- `GET /healthz`：健康检查与账号同步状态（免鉴权）
- `GET /api/sync/status`：查看待补推队列数量与同步统计
- `POST /api/sync/retry`：手动立即补推 `pending_sync_accounts.jsonl`
- `GET /api/register` / `POST /api/register`：查询与更新注册配置
- `POST /api/register/start` / `stop` / `reset`：启停与重置注册任务
- `POST /api/register/outlook-pool/reset`：重置 Outlook 邮箱池状态
- `GET /api/register/events?token=<admin-key>`：SSE 实时进度与日志流
