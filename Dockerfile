FROM golang:1.23 AS builder

ARG GOPROXY
ENV GOPROXY=${GOPROXY:-"https://proxy.golang.org,direct"}
ARG JUICEFS_CE_VERSION
ENV JUICEFS_CE_VERSION=${JUICEFS_CE_VERSION:-"1.3.1"}
ARG TARGETARCH
ARG ARCH

WORKDIR /docker-volume-juicefs
COPY . .
RUN apt-get update && apt-get install -y curl musl-tools tar gzip && \
    CC=/usr/bin/musl-gcc go build -o bin/docker-volume-juicefs --ldflags '-linkmode external -extldflags "-static"' .

WORKDIR /workspace
RUN ARCH="${ARCH:-${TARGETARCH:-amd64}}" && \
    curl -fsSL -o juicefs-ce.tar.gz https://github.com/juicedata/juicefs/releases/download/v${JUICEFS_CE_VERSION}/juicefs-${JUICEFS_CE_VERSION}-linux-${ARCH}.tar.gz && \
    tar -zxf juicefs-ce.tar.gz -C /tmp && \
    curl -fsSL -o /juicefs https://s.juicefs.com/static/juicefs && \
    chmod +x /juicefs

FROM python:3.12-slim
RUN mkdir -p /run/docker/plugins /jfs/state /jfs/volumes
COPY --from=builder /docker-volume-juicefs/bin/docker-volume-juicefs /
COPY --from=builder /tmp/juicefs /usr/local/bin/juicefs-ce
COPY --from=builder /juicefs /usr/bin/juicefs
RUN ! [ /usr/bin/juicefs -ef /usr/local/bin/juicefs-ce ] && \
    /usr/bin/juicefs version && \
    /usr/local/bin/juicefs-ce --version | grep -q '^juicefs version '
CMD ["/docker-volume-juicefs"]
