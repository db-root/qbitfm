# ---------- 构建阶段 ----------
FROM golang:1.24-alpine AS builder
WORKDIR /src

# 版本号由 CI 通过 --build-arg VERSION=x.y.z 传入，源码直构时是 dev
ARG VERSION=dev
ARG COMMIT=none

COPY go.mod ./
RUN go mod download

COPY main.go logstore.go ui.html ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" -o /out/qbitfm .

# ---------- 运行阶段 ----------
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata wget

WORKDIR /app
COPY --from=builder /out/qbitfm /app/qbitfm

# 注意：本镜像不设置任何环境变量 —— qbitfm 只读配置文件，不读环境变量。
# 镜像不再内置默认配置：把 /config 挂成可写目录，首次启动会自动生成
# /config/qbitfm.json（0600，含 listen/qbitUrl/qbitUser/qbitPass/pathMap）
# 与 /config/token（0600）。监听地址写在配置文件的 listen 里。

EXPOSE 18099

# 需要对下载目录做 stat，某些目录权限较严，默认以 root 运行
# （数据卷建议 :ro 挂载，本程序不写文件）
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:18099/healthz || exit 1

ENTRYPOINT ["/app/qbitfm", "-config", "/config/qbitfm.json"]
