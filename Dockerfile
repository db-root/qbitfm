# ---------- 构建阶段 ----------
FROM golang:1.24-alpine AS builder
WORKDIR /src

# 版本号由 CI 通过 --build-arg VERSION=x.y.z 传入，源码直构时是 dev
ARG VERSION=dev

COPY go.mod ./
RUN go mod download

COPY main.go ui.html ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/qbit-audit .

# ---------- 运行阶段 ----------
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata wget

WORKDIR /app
COPY --from=builder /out/qbit-audit /app/qbit-audit

ENV LISTEN_ADDR=0.0.0.0:18099 \
    QBIT_URL=http://127.0.0.1:10001 \
    TZ=Asia/Shanghai

EXPOSE 18099

# 需要对下载目录做 stat，某些目录权限较严，默认以 root 运行
# （数据卷建议 :ro 挂载，本程序不写文件）
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:18099/healthz || exit 1

ENTRYPOINT ["/app/qbit-audit"]
