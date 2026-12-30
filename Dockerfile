FROM golang:1.27 AS builder

COPY . /src
WORKDIR /src

RUN GOPROXY=https://goproxy.cn make build-server

FROM debian:stable-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
		ca-certificates \
		netbase \
		wget \
		&& rm -rf /var/lib/apt/lists/ \
		&& apt-get autoremove -y && apt-get autoclean -y

COPY --from=builder /src/bin/server /app/server

RUN groupadd --system app && useradd --system --gid app --uid 10001 --home-dir /app app \
	&& mkdir -p /data/conf && chown -R app:app /app /data/conf

WORKDIR /app

ENV APP_ENV=prod

EXPOSE 8000
EXPOSE 9000
VOLUME /data/conf

USER app

HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
	CMD wget -qO- http://127.0.0.1:8000/healthz || exit 1

CMD ["./server", "-conf", "/data/conf"]
