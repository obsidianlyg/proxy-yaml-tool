# Proxy YAML Tool

一个用 Go 编写的自托管节点订阅管理工具。它把分享链接 / 节点 YAML 转换成 Mihomo / Clash Meta 配置，并提供多订阅管理、用户登录、节点维护以及节点有效性、延迟与下载速度检测。

网页资源嵌入单个可执行文件，运行时不依赖 Go、Ruby、Python、Node.js 或前端构建工具。

项目地址：https://github.com/obsidianlyg/proxy-yaml-tool

---

## 功能

| 模块 | 说明 |
| --- | --- |
| 登录鉴权 | 用户名 + 密码登录；**不开放注册**；管理员创建、禁用、删除用户，重置密码 |
| 用户安全 | Argon2id 加盐哈希；会话 Cookie 为 HttpOnly / SameSite=Strict；CSRF 校验；登录限流与审计日志 |
| 订阅管理 | 创建、重命名、启用、停用、删除多个订阅；每个订阅独立节点列表与访问令牌 |
| 节点管理 | 在指定订阅内导入分享链接或节点 YAML；单个 / 批量删除、改名、自动去重、同步代理组与规则引用 |
| 订阅地址 | 每个订阅生成 Mihomo YAML 与 v2rayN Base64 两种地址，令牌可随时重置 |
| 节点检测 | 手动单节点 / 整订阅检测；后台定时自动检测；记录状态、TCP 延迟、代理延迟与下载速度 |
| 代理级检测 | 可选集成 mihomo 内核，通过节点实际访问测试地址，并执行真实下载测速 |
| 模板能力 | 合并 DNS、规则与代理组；支持自定义模板；不会覆盖原始 `template.yaml` |
| 命令行 | `convert` 批量转换、`bbr` 启用 BBR、`reset-password` 找回管理员密码 |

支持的协议：

| 协议 | 支持范围 |
| --- | --- |
| VLESS | TCP、REALITY / TLS、WS、H2、HTTPUpgrade、gRPC |
| VMess | TCP、TLS、WS、H2、HTTPUpgrade、gRPC |
| Trojan | TLS，以及链接中的 WS、H2、HTTPUpgrade、gRPC 参数转换 |
| Hysteria2 / HY2 | UDP / QUIC，支持密码、SNI、ALPN、Salamander 混淆等参数 |
| TUIC | UDP / QUIC，支持 UUID、密码、拥塞控制等参数 |
| AnyTLS | 密码、TLS、SNI 等参数 |
| Shadowsocks | 包含 Shadowsocks 2022，保留加密方法和认证信息 |

最终能否连接取决于客户端内核版本和服务器配置。工具只负责配置与探测，不会安装节点服务或修改远程服务器。

---

## 快速开始（源码 / 本机）

环境要求：Go 1.24 或更新版本；首次下载依赖需要网络。

```sh
go mod download
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o proxy-yaml-web .
```

首次启动会创建管理员账号。推荐通过环境变量指定初始密码：

```sh
ADMIN_INITIAL_PASSWORD='请替换为至少10位的强密码' ./proxy-yaml-web
```

未设置 `ADMIN_INITIAL_PASSWORD` 时，程序会随机生成一个初始密码并**只在终端打印一次**：

```text
已创建初始管理员账号：admin
初始密码（仅显示这一次，请立即登录并修改）：xxxxxxxxxxxxxxxx
节点订阅管理工具：http://127.0.0.1:8732
数据文件：/path/to/data/state.json（权限 0600，请定期备份）
```

打开 `http://127.0.0.1:8732` 登录。首次登录必须修改密码，修改完成前无法使用其他功能。

### 启动参数

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-listen` | `127.0.0.1:8732` | 监听地址；`0.0.0.0:8732` 允许远程访问 |
| `-template` | `./template.yaml` | 新建订阅时使用的默认模板 |
| `-data` | `./data` | 数据目录；保存账号、订阅、节点、检测结果与审计日志 |
| `-mihomo` | 空 | 可选的 mihomo / clash-meta 可执行文件路径，启用代理级检测与测速 |

环境变量：

| 变量 | 说明 |
| --- | --- |
| `ADMIN_USERNAME` | 首次启动创建的管理员用户名，默认 `admin` |
| `ADMIN_INITIAL_PASSWORD` | 首次启动管理员密码；为空则随机生成并打印一次 |
| `MIHOMO_PATH` | 未传 `-mihomo` 时，可替代查找 mihomo 的路径 |

### 数据与备份

所有状态保存在 `<data>/state.json`：

- 文件权限自动设为 `0600`，目录为 `0700`；
- 密码只保存 Argon2id 哈希，不保存明文；
- 会话只保存 Cookie 令牌的 SHA-256 哈希；
- **节点密码、UUID 等配置需要还原 YAML，因此以明文保存在数据文件中。**

请像保护私钥一样保护该文件。备份时直接复制 `state.json` 即可；恢复时停止服务，替换文件后重新启动。

---

## Docker / Docker Compose

镜像内置默认 `template.yaml`，数据写入 `/app/data` 卷。

```sh
docker build -t proxy-yaml-tool .
docker run -d --name proxy-yaml-tool \
  -p 127.0.0.1:8732:8732 \
  -v proxy-yaml-data:/app/data \
  -e ADMIN_INITIAL_PASSWORD='请替换为强密码' \
  proxy-yaml-tool
```

查看随机生成的初始密码：

```sh
docker logs proxy-yaml-tool
```

使用 Compose：

```sh
ADMIN_INITIAL_PASSWORD='请替换为强密码' docker compose up -d --build
```

数据卷在 `docker compose down` 后仍保留；要连数据一起删除可执行 `docker compose down -v`。默认只绑定 `127.0.0.1`；需要远程访问时设置 `LISTEN_HOST=0.0.0.0`，并务必配置 HTTPS 反向代理。

### 在 Docker 中启用代理级检测

镜像不内置 mihomo（它是独立的第三方程序）。需要真实代理检测与测速时，把 mihomo 二进制挂载进容器并覆盖启动命令：

```sh
docker run -d --name proxy-yaml-tool \
  -p 127.0.0.1:8732:8732 \
  -v proxy-yaml-data:/app/data \
  -v /path/to/mihomo:/app/mihomo:ro \
  -e ADMIN_INITIAL_PASSWORD='请替换为强密码' \
  proxy-yaml-tool \
  -listen 0.0.0.0:8732 -template /app/template.yaml -data /app/data -mihomo /app/mihomo
```

Compose 中取消 `volumes` 和 `command` 两处注释即可。mihomo 会绑定在本机随机端口，仅用于检测，不对外监听。

---

## 使用流程

### 1. 创建订阅

登录后点击左上角 **+**：

- 填写订阅名称；
- 可选自定义 YAML 模板；留空时使用 `-template` 指向的文件，不存在则使用内置空白模板；
- 创建后自动生成 Clash Verge 与 v2rayN 两种订阅地址。

### 2. 导入节点

在订阅页点击 **导入节点**，可以同时粘贴：

- 分享链接：每行一条，支持 VLESS / VMess / Trojan / Hysteria2 / TUIC / AnyTLS / Shadowsocks；
- 节点 YAML：数组或包含 `proxies` 的对象；
- 可选按 IP 标记国家 / 地区（向 `ipwho.is` 查询，不发送认证信息）；
- 可选把本批节点复制到其他 IP。

节点会保存到当前订阅，并按协议、服务器、端口、认证与传输参数自动去重。导入结果会显示新增、跳过重复和不兼容数量。整批不兼容时不会破坏订阅原有内容。

### 3. 管理节点

- **改名**：同步更新代理组、规则、子规则和 `proxy` / `dialer-proxy` 引用；
- **删除**：单节点删除或勾选批量删除；清理代理组与直接指向该节点的规则；
- 若其他节点依赖该节点（`dialer-proxy` 等），删除会被拒绝并提示先处理依赖。

### 4. 节点检测

| 状态 | 含义 |
| --- | --- |
| 可用 | 通过 mihomo 实际访问测试地址成功（代理级） |
| TCP 可达 | 只完成 TCP 连接；配置 mihomo 后可升级为代理级 |
| 超时 / 连接失败 | TCP 连接失败 |
| TLS 失败 | TLS 握手失败 |
| 代理失败 | TCP 可达，但通过节点访问外网失败 |
| 需内核 | UDP / QUIC 节点未配置 mihomo，无法用 TCP 判断 |

检测操作：

- 单节点 **检测**、订阅页 **检测全部**；
- 任务在后台执行，前端显示进度，可取消；
- 检测结果保存最近一次，包括状态、TCP 延迟、代理延迟、下载速度与检测时间；
- 管理员可在 **检测设置** 中启用自动检测，配置间隔、超时、并发、测速大小与测试地址。

没有 mihomo 时只做 TCP / TLS 探测；这能发现端口不可达，但**不能证明代理真的可用**。需要判断真实可用性和测速时，请配置 mihomo。

### 5. 用户管理

管理员在 **用户** 页：

- 创建用户（可指定角色，密码留空则生成一次性随机密码）；
- 重置密码、禁用 / 启用、删除用户；
- 不能删除或禁用当前登录账号，也不能移除最后一个可用管理员；
- 被禁用、删除或重置密码的账号，其已有会话立即失效。

系统没有注册入口，新账号只能由管理员创建。

### 6. 订阅地址

每个订阅有两个地址：

```text
http://服务器地址/sub/<订阅ID>/<令牌>.yaml   # Clash Verge / Mihomo
http://服务器地址/sub/<订阅ID>/<令牌>.txt    # v2rayN Base64 分享链接
```

- 地址中的令牌为 192 bit 随机值，无法通过订阅 ID 枚举；
- 停用订阅后地址返回 404，数据保留；
- 重置地址后旧地址立即失效；
- 删除订阅后节点与地址一并删除，无法恢复。

在 Clash Verge 中添加 YAML 地址；在 v2rayN 中添加 Base64 地址。客户端刷新订阅即可获取最新节点。

---

## 安全说明

本项目按“可暴露到公网的自托管服务”设计，但仍建议遵循以下边界：

1. **远程访问必须使用 HTTPS**。程序本身不终结 TLS；请放在 Caddy / Nginx / Cloudflare Tunnel 等 HTTPS 反向代理之后。明文 HTTP 会暴露登录密码与订阅令牌。
2. 密码使用 Argon2id（m=64 MiB、t=3、p=2）加盐哈希；数据库中不存在明文或可逆密码。
3. 会话：
   - Cookie 为 `HttpOnly`、`SameSite=Strict`，HTTPS 下自动加 `Secure`；
   - 登录后轮换会话；闲置 30 分钟、绝对 12 小时过期；
   - 服务端只保存会话令牌哈希。
4. 所有写操作要求 CSRF 令牌，并校验 `Origin` / `Sec-Fetch-Site` 同源。
5. 登录失败按 IP + 用户名做指数退避锁定；错误提示统一，避免用户名枚举。
6. 关键操作写入审计日志（最近 1000 条）：登录、改密、用户与订阅变更、节点删除、检测设置。
7. 数据文件包含节点凭据，请限制文件访问权限并谨慎备份 / 分享。
8. 建议在反向代理层增加额外限流、访问控制或 VPN。

如果管理员忘记密码，可在服务器本机执行（不需要登录）：

```sh
./proxy-yaml-web reset-password -data ./data -username admin
```

会生成一次性新密码并打印；下次登录后仍需修改。也可以在命令后加 `-password '新密码'` 指定密码。

---

## 从源码交叉编译

```sh
# Linux amd64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags='-s -w' -o dist/linux-amd64/proxy-yaml-web .

# Linux arm64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags='-s -w' -o dist/linux-arm64/proxy-yaml-web .
```

修改 HTML / CSS / JavaScript 后需要重新编译，因为静态资源嵌入二进制。

启动脚本：

```sh
chmod +x run.sh
./run.sh
```

macOS 也可以双击 `run.command`。脚本会把参数继续传给程序：

```sh
./run.sh -listen 127.0.0.1:18080 -data ./data
```

---

## 命令行转换（可选）

不启动网页，直接从模板和分享链接文件生成配置：

```sh
./proxy-yaml-web convert \
  -template ./template.yaml \
  -links ./links.txt \
  -output ./mihomo-config.yaml \
  -dedup=true
```

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-template` | `./template.yaml` | 输入模板路径 |
| `-links` | 空 | 每行一条分享链接的文本文件；省略时只整理模板 |
| `-output` | 空 | 输出文件；省略时写到标准输出 |
| `-dedup` | `true` | 清理模板内部重复节点 |
| `-country` | `false` | 查询公网 IP 的国家 / 地区 |

已有输出文件会先创建 `.bak` 备份。CLI 结果不会写入订阅数据，也不会启动网页服务。

## Linux BBR

```sh
./proxy-yaml-web bbr --dry-run   # 只打印将写入的配置
./proxy-yaml-web bbr             # 写入 /etc/sysctl.d/99-proxy-yaml-tool-bbr.conf 并生效
```

需要 root 权限；非 root 时会调用 `sudo`。网页不会执行该命令。

---

## 常见问题

### 首次启动没有看到密码

如果设置了 `ADMIN_INITIAL_PASSWORD`，程序不会回显密码。若未设置，密码只在首次创建管理员的终端输出一次；Docker 中可用 `docker logs proxy-yaml-tool` 查看。已经创建过账号后，环境变量不会再次生效；忘记密码请用 `reset-password`。

### 登录后提示“请先修改初始密码”

这是首次登录保护。点击弹窗修改密码后即可使用；密码至少 10 个字符，不能是常见弱口令。

### 检测一直显示“仅 TCP / TLS 探测”或“需内核”

说明没有找到 mihomo。设置 `MIHOMO_PATH`、将 `mihomo` 放入 `PATH`，或启动时加 `-mihomo /path/to/mihomo`。配置后刷新页面，设置页会显示“已发现 mihomo 内核”。

### 代理级检测失败，但 TCP 是通的

说明端口可连接，但协议握手或实际代理请求失败。检查 UUID / 密码 / SNI / Reality 公钥、服务器时间与客户端内核版本。也可以把测试地址改成可访问的 `https://...` 地址。

### 测速很慢或失败

测速会真实下载设置大小的文件，受服务器带宽、目标站点和网络影响。可减小“测速大小（MB）”或更换测速地址；不需要测速时可关闭。测试地址和测速地址都可以在检测设置中修改。

### 订阅地址返回 404

可能原因：订阅已停用或删除；令牌已重置；地址被截断；端口 / 域名不可达。停用的订阅可在页面重新启用；令牌重置后必须换用新地址。

### 容器启动后数据丢失

确认已挂载 `/app/data` 卷。仅重建容器不会删除命名卷；`docker compose down -v` 会删除数据卷。

### 端口被占用

换一个端口：

```sh
./proxy-yaml-web -listen 127.0.0.1:18080
```

### 名称修改后客户端仍旧

保存成功后，在 Clash Verge / v2rayN 中手动刷新订阅。名称未保存时页面会禁用相关操作。

### 大批量或格式错误

一次订阅最多 1000 个节点；HTTP 请求体上限 4 MiB；解析错误会中止本次导入并保留原有节点（明确可跳过的 VMess QUIC 除外）。

---

## 开发验证

```sh
gofmt -w *.go
go vet ./...
go test -race ./...
go build -trimpath -o proxy-yaml-web .
node --check static/console.js
node --check static/login.js
```

需要 CGO 环境运行 race 测试；发布构建不需要。测试使用本机回环监听，不会连接真实节点；代理级检测的 mihomo 集成可在具备内核与本地测试节点时手工验证。

## 目录结构

```text
main.go              HTTP 服务、路由、启动参数与 CLI 入口
store.go             状态持久化与数据模型
auth.go              登录、会话、用户管理与安全中间件
subscriptions.go     订阅 / 节点管理与公开订阅地址
checks.go            节点检测、异步任务、mihomo 集成与定时任务
convert.go           节点转换与模板合并
delete.go            节点删除与引用清理
protocol.go          分享链接解析
source.go            YAML / JSON / Xray / sing-box 节点导入
v2ray_export.go      节点转 v2rayN 分享链接
static/              登录页、控制台、样式与脚本
Dockerfile           多阶段构建
docker-compose.yml   Compose 编排与数据卷
template.yaml        默认模板
```
