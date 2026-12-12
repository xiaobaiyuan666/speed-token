# SpeedToken 业务层镜像（一个二进制，按子命令分进程：api | worker | probe | egress | migrate | seed）。
# 构建上下文是 server/：docker build -f deploy/server.Dockerfile server
# 只 COPY 源码目录，server/.env、var/、bin/ 不进镜像（另有 server.Dockerfile.dockerignore 不让它们进上下文）。
FROM golang:1.27-alpine AS build
WORKDIR /src
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY} CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations
RUN go build -trimpath -ldflags="-s -w" -o /out/speedtoken ./cmd/speedtoken

# 运行层用 scratch：静态二进制 + CA 证书，不需要再拉基础镜像（本机 Docker Hub 有限流）。
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/speedtoken /usr/local/bin/speedtoken
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/speedtoken"]
