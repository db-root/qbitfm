---
name: Bug report
about: 报告一个缺陷（不要在这里贴敏感信息，如 token 或内网地址）
title: '[bug] '
labels: bug
---

## 现象

<!-- 发生了什么，与预期差在哪 -->

## 复现步骤

1.
2.
3.

## 环境

- qbit-audit 版本（`./qbit-audit -version` 输出）：
- 部署方式：Docker / 二进制 / systemd / 其他
- qBittorrent 版本：
- 系统与架构（如 Linux amd64 / fnOS / Synology）：
- 监听方式（host 网络 / 端口映射 / 反代）：

## 配置（去掉 token 与内网地址）

```
LISTEN_ADDR=
QBIT_URL=
PATH_MAP=
QBIT_USER 是否配置：是 / 否
```

## 日志 / 截图

```
（服务端日志，注意删除 token 与内网信息）
```

## 自查

- [ ] 挂载路径与 qBittorrent 保存路径一致（否则全部会误报僵尸）
- [ ] 已确认不是 qBittorrent 自身问题（WebUI 能正常登录/操作）
- [ ] 用的是最新 release
