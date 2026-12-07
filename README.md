# he-ipv6-proxy

轻量级 HTTP 正向代理：监听指定 TCP 地址（默认 `:28888`），并从已路由的 IPv6 `/64` 地址池中按请求/隧道随机轮换出站源地址。

## 特性

- **双模式代理**：支持明文 HTTP（absolute-form）与 HTTPS `CONNECT` 端到端隧道。
- **逐连接源地址轮换**：明文 HTTP 每个请求、`CONNECT` 每条隧道绑定新的随机 IPv6 源地址（自动排除 RFC 4291 与 RFC 2526 保留任播后缀，启用 `IPV6_FREEBIND` 与 `IP_BIND_ADDRESS_NO_PORT` 无需 root 特权且不污染宿主机临时端口池）。
- **有界分片去重**：默认 24 小时窗口内不重复分配同一后缀，64 分片内存有界缓存（`dedup.max_entries`，超限 FIFO 淘汰并自动回收空闲桶）。
- **安全与高匿转发**：支持定长常量时间 Basic 认证、客户端来源网段白名单（`server.allow_cidrs`）、RFC 9112 `Host` 规范重写、自动剥离客户端溯源头，并在拨号前阻断回环/链路本地/内网 ULA/NAT64/本机 AnyIP 池等 SSRF 目标（`network.block_private`）。
- **纯 IPv6 出站**：强制 `tcp6` 出站，绝不静默回退 IPv4。

## 环境要求

- Linux（内核 4.15+，支持 `IPV6_FREEBIND`）
- 一个已路由至本机的 IPv6 `/64` 地址池
- `iproute2`（仅执行 `env-setup` 写入路由时需要；运行时自检原生读取 `/proc/net/ipv6_route`）
- Go 1.24+ 与 `make`（仅源码构建需要）

## 快速开始

```sh
make build
cp config.example.toml config.toml
```

编辑 `config.toml`：

```toml
[server]
listen = "127.0.0.1:28888"
allow_cidrs = ["127.0.0.0/8"]

[network]
ipv6_pool = "2001:db8:abcd::/64" # 替换为实际已路由的 /64 前缀

[auth]
enabled = true
user = "alice"
pass = "请替换为强密码"

[doctor]
test_target = "[2606:4700:4700::1111]:443" # 可选：带方括号的目标 IPv6 字面量与端口，留空则跳过
```

校验配置、初始化 AnyIP 路由、自检环境并启动服务：

```sh
bin/he-ipv6-proxy check-config -c config.toml
sudo bin/he-ipv6-proxy env-setup -c config.toml
bin/he-ipv6-proxy doctor -c config.toml
bin/he-ipv6-proxy run -c config.toml
```

完整配置项说明见 [`config.example.toml`](config.example.toml)。凭据也可通过环境变量 `HE_IPV6_PROXY_AUTH_USER` 与 `HE_IPV6_PROXY_AUTH_PASS` 注入；未知 TOML 配置键会在加载阶段直接报错，避免拼写错误静默失效。

## 命令行用法

```text
he-ipv6-proxy [run] [-c config.toml]          启动代理服务（默认子命令）
he-ipv6-proxy doctor [-c config.toml]         检查内核绑定、本地路由与可选回程连通性
he-ipv6-proxy env-setup [-c config.toml]      幂等写入本机 AnyIP 本地路由（需 root）
he-ipv6-proxy check-config [-c config.toml]   离线校验配置文件语法与约束
he-ipv6-proxy version                         输出构建版本信息（同 -v / --version）
```

退出码约定：`0` 成功、`1` 运行时错误、`2` 配置或命令行参数错误、`3` 环境前置检查未通过。

## 网络路由

轮换源地址正常收发包依赖以下路由配置：

### 1. 代理所在环境（本机 / 虚拟机 / 容器）

在代理所在网络命名空间添加 AnyIP 本地路由：

```sh
sudo ip -6 route replace local 2001:db8:abcd::/64 dev lo
```

`sudo he-ipv6-proxy env-setup -c config.toml` 会幂等地完成该配置。

### 2. 宿主机或上游路由器

当代理运行在 LXC 或 KVM 客户机内时，需在宿主机将整个 `/64` 下一跳指向客户机链路本地地址（不要直接配置为 on-link）：

```sh
sudo ip -6 route replace 2001:db8:abcd::/64 via fe80::1234 dev br0
```

KVM 环境还需确认：

- 客户机网卡接入 Linux bridge（不使用 NAT 或 macvtap）。
- 宿主机开启 `net.ipv6.conf.all.forwarding=1` 且防火墙放行 IPv6 转发。
- 上游路由器（或 HE Tunnel Broker 6in4 隧道）已将该 `/64` 路由至宿主机或本机。

使用 Hurricane Electric 6in4 隧道时，可参考模板 [`deploy/systemd/he-ipv6.service.in`](deploy/systemd/he-ipv6.service.in)：模板采用源前缀限定默认路由（`default from <pool> dev he-ipv6`），不会覆盖双栈主机原有的原生默认 IPv6 路由。

## systemd 部署

源码构建或解压 Release 归档包后执行：

```sh
cp config.example.toml config.toml
# 编辑 config.toml
sudo scripts/install-systemd.sh
```

安装脚本会先执行 `check-config` 预检，创建无登录权限的 `he-ipv6-proxy` 系统用户与用户组，安装并重启单元：

- `/usr/local/bin/he-ipv6-proxy`
- `/etc/he-ipv6-proxy.toml`（`0640 root:he-ipv6-proxy`）
- `he-ipv6-proxy-envsetup.service`
- `he-ipv6-proxy.service`（默认工作目录 `/var/lib/he-ipv6-proxy`，文件日志位于 `/var/lib/he-ipv6-proxy/log/he-ipv6-proxy.log`）

常用运维命令：

```sh
systemctl status he-ipv6-proxy
systemctl reload he-ipv6-proxy     # 发送 SIGHUP 无损重开轮转后的日志文件
journalctl -u he-ipv6-proxy -f
scripts/verify-egress.sh /etc/he-ipv6-proxy.toml /usr/local/bin/he-ipv6-proxy
```

可将敏感凭据放入权限为 `0600` 的 `/etc/he-ipv6-proxy.env`（`HE_IPV6_PROXY_AUTH_USER` / `HE_IPV6_PROXY_AUTH_PASS`）。

## 验证

连续请求应返回地址池内不同的随机 IPv6 地址：

```sh
curl --proxy http://127.0.0.1:28888 --proxy-user 'alice:你的密码' http://api64.ipify.org
curl --proxy http://127.0.0.1:28888 --proxy-user 'alice:你的密码' http://api64.ipify.org
```

验证 HTTPS `CONNECT` 隧道：

```sh
curl --proxy http://127.0.0.1:28888 --proxy-user 'alice:你的密码' https://api64.ipify.org
```

返回状态码说明：`407` 缺少或错误的代理凭据；`403` 客户端 IP 不在 `allow_cidrs` 白名单内或目标命中内网/本机池 SSRF 拦截；`504` 上游连接/响应头超时；`502` 目标无 AAAA 记录或上游连接失败。

## 排错

| 现象 | 检查项 |
| --- | --- |
| 缺少 `AnyIP local route` | 运行 `sudo he-ipv6-proxy env-setup -c /etc/he-ipv6-proxy.toml`（或指定实际配置文件） |
| `live dial` 超时 | 检查宿主机回程路由、IPv6 转发、防火墙（6in4 需放行协议 41）与上游路由 |
| `connection refused` | 路由与回程已通，检查 `doctor.test_target` 目标端口是否开放 |
| 请求返回 `403` | 检查客户端来源是否匹配 `server.allow_cidrs`，或目标是否属于私网/本机池地址 |
| HTTPS 返回 `502` | 检查目标域名是否存在 AAAA 记录、IPv6 出站连通性及代理日志 |

## 注意事项

- Basic 认证不加密客户端到代理之间的流量；公网或跨网段部署时请通过 `server.listen`、`server.allow_cidrs` 或防火墙限制访问来源。
- 明文 HTTP 按请求轮换源地址；单条 `CONNECT` 隧道在其生命周期内固定使用建立连接时抽取的源地址，并在优雅退出或空闲超时后自动回收。
- 地址去重状态保存在内存中，进程重启后重置。
- 请求日志包含目标主机、路径与查询参数，日志文件默认权限为 `0640`。

## 开发与构建

```sh
make check     # 运行 gofmt -s、go vet、shellcheck 与 go test -race
make build     # 构建带版本元数据的静态二进制 bin/he-ipv6-proxy
make package   # 打包 linux/amd64 与 linux/arm64 发布归档及 checksums.txt
```

## 许可证

[MIT License](LICENSE)
