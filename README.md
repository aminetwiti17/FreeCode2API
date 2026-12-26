<div align="center">

<img src="docs/assets/logo.svg" alt="FreeCode2API" width="128" height="128">

# FreeCode2API

把 **freecode 桌面端（freecode.sh）** 的上游模型服务逆向复刻成一个
**OpenAI / Anthropic 双协议兼容的 Go 网关**。

复用桌面端同款的设备登录（OAuth device flow + DPoP 自证）与机器指纹，
纯 Go 标准库实现，单文件约 7 MB，零外部依赖。

</div>

> Logo 取自 freecode 桌面端自带品牌素材（`resources/app/dist/brand/mark.svg`）。

```text
┌──────────────┐  /v1/chat/completions   ┌────────────────┐  DPoP + 机器指纹  ┌──────────────────────────────┐
│ OpenAI SDK   │  /v1/messages           │  FreeCode2API  │  x-freecode-* 头  │ https://api.freecode.sh      │
│ Claude Code  │  /v1/models             │    （本网关）   │ ────────────────▶ │ /api/workspace/inference/v1/ │
│ pi / Cline   │  SSE 流式 / 非流式        │                │ ◀──────────────── │ messages（Anthropic 协议）    │
└──────────────┘                        └───────┬────────┘   Anthropic SSE    └──────────────────────────────┘
                                                │ 设备登录（浏览器输码）
                                                ▼
                            https://auth.freecode.sh/api/auth/device/code
                            https://auth.freecode.sh/api/auth/oauth2/token
```

## 能力

| 能力 | 说明 |
| --- | --- |
| 双协议 | OpenAI `/v1/chat/completions`（含工具调用 / 流式 / usage）；Anthropic `/v1/messages`（SSE 原样透传） |
| 协议对齐 | `Authorization: DPoP <token>` + `DPoP` 自证（RFC 9449，ES256）+ `x-freecode-machine-identity` 机器指纹 + 桌面端客户端头 |
| 号池治理 | 轮询、失败换号、冷却退避、凭据/策略失败自动封禁 |
| 出口代理池 | 按账号绑出口（轮询分配）、出口健康冷却、CONNECT/SOCKS5 预检（缓存+去重）、按出口分桶复用 `http.Client` |
| 账号接入 | 设备登录（控制台一键）、`/api/accounts/desktop-import` 导入桌面端明文凭据 |
| 模型目录 | 上游 `/api/workspace/funded-models` 缓存 10 分钟，`/v1/models` 输出 |
| 控制台 | 内嵌单页 UI（对齐 DeepAICode2API）：侧边栏六页签（概览 / 账号池 / 出口代理 / 密钥 / 日志 / 设置）、KPI 卡、运行健康、深浅主题、行内操作菜单、原生对话框、CSP 严格无内联脚本 |
| 安全 | 下游 API 密钥、管理口令、同源写保护、状态文件 0600 |

## 快速开始

```bash
make build              # 产物 bin/freecode2api.exe（或 go build -o bin/freecode2api.exe .）
./bin/freecode2api      # 默认监听 127.0.0.1:10088

# 打开控制台 → 点「设备登录」→ 浏览器输码确认一次 → 自动入池 + 拉取模型目录
# http://127.0.0.1:10088/
```

首次调用（尚未签发密钥时，仅本机回环可直连）：

```bash
curl http://127.0.0.1:10088/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"free","messages":[{"role":"user","content":"hi"}]}'

curl -N http://127.0.0.1:10088/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"free","stream":true,"messages":[{"role":"user","content":"hi"}]}'

# Anthropic 客户端（Claude Code 等）
curl http://127.0.0.1:10088/v1/messages \
  -H 'Content-Type: application/json' \
  -d '{"model":"free","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}'
```

Python OpenAI SDK：

```python
from openai import OpenAI
client = OpenAI(base_url="http://127.0.0.1:10088/v1", api_key="fc-...")
print(client.chat.completions.create(
    model="free",
    messages=[{"role": "user", "content": "hello"}],
).choices[0].message.content)
```

## 部署

### Docker

```bash
docker build -t freecode2api .
docker run -d --name freecode2api -p 10088:10088 \
  -v freecode2api-data:/data \
  -e FREECODE2API_ADMIN_PASSWORD=<管理口令> \
  freecode2api
```

镜像里 `FREECODE2API_HOST=0.0.0.0`、状态文件固定放 `/data/freecode2api-data.json`（挂卷持久化）。

### Altare 容器（Go 机器）

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/freecode2api-linux .
altr go -d --json                       # 起一台 Debian 13 容器
altr go cp bin/freecode2api-linux <机器>:/root/freecode2api
altr go expose <机器> 10088 --restart   # 公网 https 地址
altr go exec <机器> -- 'cat /etc/machine-id || head -c 16 /dev/urandom | od -An -tx1 | tr -d " \n" > /etc/machine-id'
altr go exec <机器> -- 'chmod +x /root/freecode2api && FREECODE2API_HOST=0.0.0.0 \
  FREECODE2API_DATA_PATH=/root/freecode2api-data/state.json \
  FREECODE2API_ADMIN_PASSWORD=<管理口令> nohup /root/freecode2api > /root/gw.log 2>&1 &'
```

> 容器里 **必须有 `/etc/machine-id`**（Debian 容器默认可能没有）：上游要求
> 机器指纹 `quality=strong`，Linux 下的 strong 来源就是 `/etc/machine-id` 或
> `/sys/class/dmi/id/product_uuid`；两者都拿不到时推理会被 `403 device_verification_required` 拒绝。
> 起来后在容器里用回环地址走一次设备登录（`POST /api/accounts/device` + 浏览器输码），
> 或把本机状态文件拷进去（注意 refresh token 会轮换，别让两台机器共用同一个）。

## 接口清单

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/v1/models` | 上游模型目录（OpenAI list 格式） |
| POST | `/v1/chat/completions` | OpenAI 协议（翻译成上游 Anthropic Messages） |
| POST | `/v1/messages` | Anthropic 协议（原样透传上游，含 `stream:true`） |
| GET | `/v1beta/models` | Gemini 协议：模型列表（`models/<id>`） |
| POST | `/v1beta/models/{model}:generateContent` | Gemini 协议：翻译成上游 Anthropic Messages |
| POST | `/v1beta/models/{model}:streamGenerateContent` | Gemini 协议流式（`?alt=sse`，SSE `data:` 分块） |
| GET | `/healthz` | 存活与可用账号数 |
| GET | `/` `/admin` | 内嵌控制台 |
| GET | `/api/status` | 版本 / 指纹质量 / 账号 / 模型 / 密钥数 / `clientUpdateRequired`（上游报过版本过旧） |
| POST | `/api/accounts/device` | 开始设备登录（返回 `userCode` 与浏览器链接） |
| GET | `/api/accounts/device/{id}` | 轮询兑换进度（`pending` / `ok` / `error`） |
| POST | `/api/accounts/desktop-import` | 导入桌面端 `session.json`（明文 `fcv3:` 记录） |
| GET/DELETE/PATCH | `/api/accounts[/{id}]` | 列表 / 删除 / 停用·启用·解封 / 绑出口 / 设备盐（`{"deviceSalt":"random"}` 开、`""` 关） |
| GET/POST/DELETE | `/api/keys[/{id}]` | 下游密钥管理 |
| POST | `/api/models/refresh` | 立即刷新模型目录 |
| GET | `/api/logs` | 最近 200 条请求日志 |
| GET | `/api/proxies` | 出口代理池：池内出口、健康状态、账号绑定 |
| POST | `/api/proxies/assign` | 给未绑定的账号按池轮询分配出口（`{"override":true}` 覆盖已有绑定） |
| POST | `/api/proxies/check` | 预检全部出口（`{"force":true}` 绕过 10 分钟缓存） |

上游模型 ID：当前目录只给了 `free`（默认，DeepSeek 4.1 Flash 12-14）与 `gemini-neon`（Gemini Helium）；
`muse-ember` / `gpt-astra` / `ergo` 是桌面端已知模型名，账号目录里出现时也能透传。
请求体里写 `free` 或 `freecode/free` 均可（前缀会被剥离）。

## Gemini 协议面（/v1beta）

上游只有 **Anthropic Messages** 一种协议（没有 gemini / antigravity 平台账号，
也没有 `/v1beta` 上游），所以 Gemini 客户端（SDK 默认打
`/v1beta/models/<model>:generateContent`）由网关翻译成上游协议：

- 请求：`contents`（`role: user|model` → `user|assistant`）、`systemInstruction`、
  `generationConfig`（`maxOutputTokens` / `temperature` / `topP` / `stopSequences`）、
  `tools[].functionDeclarations` → Anthropic `tools`、`parts[].inlineData|fileData` → 图片块、
  `functionCall` / `functionResponse` → `tool_use` / `tool_result`（按名字回填 `tool_use_id`）。
- 响应：`candidates[].content.parts[]`（`text` / `functionCall`）、`finishReason`
  （`STOP` / `MAX_TOKENS` / `SAFETY`）、`usageMetadata`（`promptTokenCount` / `candidatesTokenCount`）。
- 流：`streamGenerateContent` 把上游 Anthropic SSE 转成 Gemini SSE 分块（`?alt=sse`）。
- 选号：**不按 platform 过滤**（没有 platform=gemini/antigravity 的账号），走同一个号池、
  同一个出口代理池；错误体是 Gemini 形状（`{"error":{"code","message","status"}}`）。
- shortcut: `countTokens` / `embedContent` / `batchEmbedContents` 等其它 Gemini 方法未实现（404）；
  流式 `functionCall` 的 `args` 不完整（`input_json_delta` 需要攒齐才是一个对象），
  需要完整工具参数时用 `generateContent`。

## 出口代理池

上游按出口 IP 做风控与限流，所以号池按**账号**绑出口，而不是全局限一条代理：

- **配置**：`FREECODE2API_PROXIES`（或 `FREECODE2API_PROXIES_FILE`）。新账号入池时按池轮询分配一条；
  启动时会给还没有出口的存量账号补齐；也可用控制台「出口代理池 → 按池分配出口」或
  `PATCH /api/accounts/{id}` `{"proxy":"socks5://user:pw@host:1080"}`（空串 = 回到默认出口）显式绑定。
- **分桶复用**：同一条出口共用一个 `http.Client`，其 `Transport` 的连接池按出口聚合
  （`http`/`https` 走标准库 CONNECT，`socks5`/`socks5h` 走内置 SOCKS5 拨号器，支持用户名密码认证）。
  不再被任何账号使用的出口客户端会被回收并关闭空闲连接。
- **健康台账**：传输层失败（多为出口问题）记到出口账上，连续失败按 30s → 1m → 2m … 10m 指数退避冷却；
  一次成功立刻清零。调度时**优先避开冷却中的出口**（`PickSkipping`），全部冷却时退回普通轮询，
  不会把账号本身标黑。
- **预检**：`POST /api/proxies/check` 对全部出口发 CONNECT（http/https）或 SOCKS5 握手（socks5），
  结果缓存 10 分钟、并发预检合并成一次拨号；`force: true` 强制重探。
- **死出口不分配**：被上游判为 IP 死刑（`vpn_blocked` / `proxy_blocked` / `ip_blocked` /
  `region_blocked` / `unsupported_region`）的出口落盘到状态文件 `retiredExits`，重启后也不分给新账号，
  控制台视图标 `retired`；池里只剩死出口时宁可不分（账号走默认出口）。
- **存量账号自动换出口**：绑在死出口上的账号（当场或重启后）会换到可用出口，优先换成没被其他账号
  占用的那条（一条 IP 对一个账号）；一条空位都没有时退回任意非死出口，全是死出口则不动。
- 没有配置代理池时，请求走 Go 默认出口（若设了 `HTTPS_PROXY` 等环境变量则走它）。

## 设备指纹（按账号派生）

上游按**设备**限流（`429 model_device_rate_limited`）：所有账号共用一份主机指纹时，
一个桶满了整池一起挂（线上实测：五个账号不同出口同一秒全部 429）。所以每个账号可以
持有一份派生的设备指纹：

- `PATCH /api/accounts/{id}` `{"deviceSalt":"random"}` → 给该账号生成并落盘一个盐；
  `{"deviceSalt":""}` → 回到主机指纹。列表里 `deviceSalt: true` 表示已配。
- 派生方式（`freecode.DetectIdentityFor`）：本机快照的 `machineId` / `system.uuid`
  变成 `HMAC(原值, 盐)` 派生的合法 UUID（保住 `quality=strong`），`hostname` 加 6 位盐后缀；
  cpu / mac / os 仍是本机真实值。盐持久化在状态文件里，同一账号重启后仍是同一台设备。
- 新设备第一次推理会吃一次 `403 device_verification_required`，`client.send` 会自动
  `get-session` 登记再重试，不需要人工干预。
- 非 Windows 的 `runtime.shell` 固定 `bash`：`$SHELL` 随启动方式变，会让每次重启都变成一台新设备。

## 鉴权约定

- **下游密钥**：`Authorization: Bearer fc-...`、`x-api-key`，或 Gemini SDK 用的
  `x-goog-api-key` 头 / `?key=` 查询参数（`/v1beta` 面）。
  尚未签发任何密钥时：本机回环放行，非回环一律 `503 setup_required`；
  签发过密钥后所有来源都校验。
- **管理接口**：`X-Admin-Password: <口令>`。未设口令时仅回环可用。
  写操作（非 GET/HEAD/OPTIONS）做同源校验，阻断跨站请求伪造。

## 配置（环境变量 / 命令行）

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `FREECODE2API_HOST` / `-host` | `127.0.0.1` | 监听地址 |
| `FREECODE2API_PORT` / `-port` | `10088` | 监听端口 |
| `FREECODE2API_DATA_PATH` / `-data` | 可执行文件同目录 `freecode2api-data.json` | 状态文件 |
| `FREECODE2API_ADMIN_PASSWORD` / `-admin-password` | 空 | 管理口令 |
| `FREECODE2API_CLIENT_VERSION` | `0.1.0-rc.2037` | 发给上游的 `x-freecode-version` / User-Agent 版本号 |
| `FREECODE2API_AUTH_URL` | `https://auth.freecode.sh` | 授权服务地址 |
| `FREECODE2API_API_URL` | `https://api.freecode.sh` | 业务 API 地址 |
| `FREECODE2API_PROXIES` | 空 | 出口代理池（换行/逗号分隔；支持 `http://`、`https://`、`socks5://`、`socks5h://`，也接受裸 `host:port`） |
| `FREECODE2API_PROXIES_FILE` | 空 | 代理池文件路径（`FREECODE2API_PROXIES` 为空时读取，每行一条，`#` 注释） |
| `FREECODE2API_ALLOW_INSECURE` / `-allow-insecure` | `false` | 允许非回环 + 无管理口令 |

## 逆向结论（协议面）

桌面端 `resources/app/local/runtime.mjs` 与实测（2026-12-25）：

| 环节 | 结论 |
| --- | --- |
| 应用形态 | Electron 壳（`app.asar` 外的 `resources/app`）+ 本地 opencode 引擎（`resources/engine/opencode.exe`）+ 本地 relay |
| 凭据落盘 | Windows `%LOCALAPPDATA%\freecode\session.json`（DPAPI / electron-safe-storage 加密，`version 2/3`）；非 Windows 或开发档位为明文 `fcv3:{refreshToken, dpopPrivateJwk}` |
| 授权 | OAuth 2.0 设备流：`POST {auth}/api/auth/device/code` → 用户在 `https://freecode.sh/activate` 确认 → `POST {auth}/api/auth/oauth2/token` 带 **DPoP** 兑换 access/refresh token（`client_id=freecode-cli`） |
| 鉴权头 | `Authorization: DPoP <access_token>` + `DPoP: <ES256 proof>`（`htm/htu/iat/jti`，带 access token 时附 `ath`） |
| 设备校验 | 设备受限端点（推理 / side-chat / 搜索等）要求 `x-freecode-machine-identity` 为 **strong**（取到 `MachineGuid` 或硬件 UUID），且该指纹已通过 `GET {api}/api/auth/get-session` 完成设备登记；否则 `403 device_verification_required` |
| 机器指纹 | `sha256("freecode:machine-fingerprint:v1\0" + stableJson(snapshot))`（base64url，43 字符）；`snapshot` 含 cpu / machineId / 网络 MAC / os / runtime / system 六段，components 逐段哈希；本网关与桌面端逐字节一致（见 `internal/freecode/identity_test.go`） |
| 安装号 | `%APPDATA%\freecode\installation.json` 的 `h1_<sha256 hex>`，直接复用桌面端已有值 |
| 客户端头 | `user-agent: FreeCode/<ver>`、`x-freecode-version/-platform/-architecture/-device-label/-timezone`、`x-freecode-installation` |
| 推理入口 | `POST {api}/api/workspace/inference/v1/messages`，**Anthropic Messages 协议**（请求/响应/SSE 都是 Anthropic 形状），额外头：`x-freecode-surface: desktop`、`x-freecode-conversation`、`x-freecode-conversation-created-at` |
| 模型目录 | `GET {api}/api/workspace/funded-models`（带 `x-freecode-desktop-funded-catalog: 1`） |
| 周期令牌 | access token 1 小时；refresh token 每次刷新都会轮换，必须回写 |
| 拒绝语义 | `409 client_update_required`（版本过旧）；`403 device_verification_required`（设备未登记 / 指纹弱）；`401` 凭据失效 |

HAR（`freecode.sh.har`）里只有浏览器的 `auth.freecode.sh/api/workspace/profile|preferences`：
会话 cookie（`__Secure-freecode.session_token`）能读钱包类接口，但推理端点仍然要
DPoP token + 已登记设备，所以账号接入走设备登录（与桌面端一致），而不是 cookie 转发。

完整细节与实测记录见 [docs/protocol.md](docs/protocol.md)。

## 开发

```bash
make build   # 构建 bin/freecode2api
make test    # go test ./...
make vet     # go vet ./...
make fmt     # gofmt -l -w
make live    # 可选：真实上游冒烟（需 FREECODE_LIVE_CRED=<凭据文件路径>）
```

`internal/` 分层（与 DeepAICode2API 同构）：

```text
internal/freecode   上游客户端：DPoP / 机器指纹 / token 刷新 / 设备流 / 端点
internal/proxy      出口代理池：解析 / 轮询 / 健康台账 / CONNECT+SOCKS5 预检 / 分桶 Client
internal/store      状态文件：账号、密钥、模型缓存、设置
internal/pool       号池运行时：轮询、冷却、失败换号
internal/gateway    协议翻译：OpenAI ⇄ Anthropic（请求 / 响应 / SSE）
internal/server     HTTP 路由、鉴权、管理接口、内嵌控制台（web/ 下的 index.html + style.css + js/*，go:embed）
```

## 已知限制（shortcut）

- `/v1/responses`（OpenAI Responses 协议）未实现。
- `reasoning_effort` / `thinking` 不翻译（Anthropic 的 thinking 预算需显式给出）。
- 桌面端 Windows 加密凭据（DPAPI / electron-safe-storage）不解密，导入只支持明文 `fcv3:` 记录。
- 流式请求的用量现在会入日志（OpenAI/Gemini 走 writer 的 `Usage()`，Anthropic 透传路径用 SSE 嗅探）。
- 客户端版本号是常量 `freecode.DefaultClientVersion`：上游发新版要手动跟进；被上游拒时 `/api/status` 会标 `clientUpdateRequired`。
- 机器指纹的 `runtime.nodeVersion` 用常量 `v22.20.0`：与桌面端指纹可能不同（各自都是合法 strong 设备），上游账号的设备列表里会各占一条。
- `x-freecode-timezone` 在 Windows 上退化为 `UTC`（不影响鉴权）。

## magpie 插件（本机 magpie / OpenCode 用）

仓库里的 [magpie-plugin/](magpie-plugin/) 是同一份协议的 magpie 提供方插件：设备流登录 + DPoP +
按账号派生设备身份 + 用量卡片 + 每日凭证，装好之后 Claude Code / Codex / Gemini CLI /
OpenCode 都能直接用 `freecode/free`。多账号与故障切换交给 magpie 自己的网关。

```sh
cd magpie-plugin && node --test test/*.test.mjs   # 插件自测（含与 Go 版指纹常量的交叉校验）
magpie plugin add ./magpie-plugin && magpie plugin login freecode
```

本仓库的 Go 网关仍然用于服务器部署（多用户、控制台、状态持久化、JSONL 日志）。

## License

MIT
