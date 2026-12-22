# Build from the repo root: docker build -f apps/actuarial/Dockerfile -t dce-actuarial:dev .
FROM python:3.12-slim
COPY --from=ghcr.io/astral-sh/uv:0.8 /uv /usr/local/bin/uv
ENV PYTHONUNBUFFERED=1
COPY sdk/python /src/sdk
COPY apps/actuarial /src/app
RUN uv pip install --system --no-cache /src/sdk /src/app
