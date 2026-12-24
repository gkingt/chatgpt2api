FROM python:3.13-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    TZ=Asia/Shanghai \
    PORT=8100

WORKDIR /app

# nodejs 供 OpenAI Sentinel 官方 SDK runner 使用
RUN apt-get update && apt-get install -y --no-install-recommends \
    nodejs \
    tzdata \
    && rm -rf /var/lib/apt/lists/*

RUN ln -snf /usr/share/zoneinfo/$TZ /etc/localtime && echo $TZ > /etc/timezone

RUN pip install --no-cache-dir uv

COPY pyproject.toml ./
RUN uv pip install --system --no-cache .

COPY main.py ./
COPY api ./api
COPY services ./services
COPY utils ./utils

EXPOSE 8100

CMD ["python", "main.py"]
