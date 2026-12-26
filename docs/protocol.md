# 逆向与协议细节

> 实测时间 2026-12-25（协议面复核 2026-12-26，上游仍接受 rc.2035/rc.2037；rc 渠道当前版 `0.1.0-rc.2037`），
> 桌面端 `freecode` 1.0.34.60（`resources/app/package.json` version `0.1.0-rc.2035`，
> Electron 44.9.3，引擎 `resources/engine/opencode.exe`）。所有结论都来自
> `resources/app/local/runtime.mjs`（未压缩前的源码已内联在 bundle 里）与真实上游探测。

## 一、桌面端形态

```text
freecode.exe（Electron 壳）
 ├─ resources/app/local/runtime.mjs   账号 / 授权 / DPoP / 机器指纹 / 上游请求 / 本地 relay
 ├─ resources/app/desktop/*.cjs       窗口、托盘、IPC、更新
 ├─ resources/engine/opencode.exe     本地编码引擎（走本地 relay 的 /v1/messages）
 └─ resources/tools/rg.exe
```

引擎请求本地 relay（`127.0.0.1:<port>/v1/messages`，Bearer relayKey），relay 把
Anthropic 协议请求加上桌面端头转发到 `https://api.freecode.sh/api/workspace/inference/v1/messages`。
**所以上游本来就是 Anthropic Messages 协议**：本网关的 `/v1/messages` 直接透传，
只有 `/v1/chat/completions` 需要翻译。

## 二、授权（OAuth 设备流 + DPoP）

```text
1) POST https://auth.freecode.sh/api/auth/device/code
   body: {"client_id":"freecode-cli","scope":"openid profile email offline_access freecode:inference",
          "resource":"https://api.freecode.sh"}
   → {"device_code","user_code","verification_uri":"https://freecode.sh/activate",
      "verification_uri_complete","expires_in":900,"interval":5}

2) 用户在浏览器打开 verification_uri_complete 并确认（或输入 user_code）

3) POST https://auth.freecode.sh/api/auth/oauth2/token
   form: grant_type=urn:ietf:params:oauth:grant-type:device_code&device_code=…&client_id=freecode-cli
   header: DPoP: <ES256 proof>            ← 还没 token，proof 里没有 ath
   → {"access_token","refresh_token":"fc_rt_…","expires_in":3600,"token_type":"DPoP",…}

4) 之后每次刷新：
   POST 同 URL，form: grant_type=refresh_token&refresh_token=…&client_id=freecode-cli，DPoP proof（无 ath）
   → 新的 access_token **与新的 refresh_token**（轮换，必须回写）
```

DPoP proof（RFC 9449，ES256 / P-256）：

```json
header : {"typ":"dpop+jwt","alg":"ES256","jwk":{"kty":"EC","crv":"P-256","x":…,"y":…}}
payload: {"htm":"POST","htu":"<完整 URL>","iat":<unix 秒>,"jti":"<uuid>","ath":"<sha256(access_token) 的 base64url>"}
```

`ath` 只在请求带 access token 时出现。access token 绑定了这把 DPoP 公钥（JWT 的 `cnf.jkt`），
换一把密钥就不认。

## 三、机器指纹与设备登记

设备受限端点（`/api/workspace/inference/v1/messages`、`/api/workspace/side-chat`、
`/api/workspace/gravity-index`、`/v1/alpha/web-search|web-read` 等）要求：

1. `x-freecode-machine-identity` 头为 **base64url(JSON)**：
   `{"v":1,"f":"<指纹>","q":"strong|medium|weak","c":{组件哈希…}}`
2. 该指纹已与当前用户登记过设备。

指纹算法（`local/runtime.mjs` → `calculateMachineIdentity`）：

```text
snapshot = normalize({
  machineId : Windows 注册表 HKLM\SOFTWARE\Microsoft\Cryptography\MachineGuid（去花括号校验；通用值丢弃）
  system    : {manufacturer, model, serial, uuid}  ← Win32_ComputerSystem / Win32_BIOS / Win32_ComputerSystemProduct
  cpu       : {brand, cores, manufacturer, physicalCores} ← Win32_Processor（缺 manufacturer 时按型号猜）
  os        : {platform:"win32", distro:"Windows 10.0.<build>", arch:"x64", hostname}
  runtime   : {nodeVersion, platform, arch, shell:"cmd.exe", cpuCount, memoryBucketGiB}
  network   : {macAddresses:[非回环网卡的 MAC，小写排序去重，最多 8 个], interfaceCount}
})

fingerprint = base64url(sha256("freecode:machine-fingerprint:v1\0" + stableJson(snapshot)))

quality = strong  ← machineId 或 system.uuid 非空
          medium  ← 只有 MAC
          weak    ← 都没有

components = {os_machine, hardware_uuid, hardware_serial, hostname, system_shape, mac[]}
  每项 = base64url(sha256("freecode:machine-component:v1:<type>\0<value>"))
  （mac 为数组；空值不进 components）
```

`stableJson` 是按键名排序、无空格的 JSON。本仓库 `internal/freecode/identity.go` 与桌面端
**逐字节一致**：`identity_test.go` 用同一份 snapshot 比对指纹常量
`s8YmnQWmcjQUYaBJFI2mPHtghOdc9ZF2w3WR_YQJNLs`。

设备登记走的是侧信道：**带强指纹调用 `GET https://api.freecode.sh/api/auth/get-session`**
（`Authorization: DPoP …`），服务端记下 `sentMachineIdentity`。桌面端只在发现指纹从
弱变强、或上游返回 `device_verification_required` 时才补这一步（见 `deviceRegistrationNeeded`），
本网关在账号入池时就会做一次。

## 四、上游请求头

| 头 | 值 |
| --- | --- |
| `user-agent` | `FreeCode/<version>` |
| `x-freecode-version` | 与 UA 同一版本号（过旧会 409 `client_update_required`） |
| `x-freecode-platform` | `win32` / `darwin` / `linux` |
| `x-freecode-architecture` | `x64` / `arm64` / `ia32` |
| `x-freecode-device-label` | `Free Code on Windows` 等 |
| `x-freecode-timezone` | IANA 时区名（桌面端用 Intl 解析） |
| `x-freecode-installation` | `%APPDATA%\freecode\installation.json` 的 `h1_<64 位 hex>` |
| `x-freecode-machine-identity` | 见上 |
| `authorization` | `DPoP <access_token>` |
| `dpop` | 本次请求的 DPoP proof（`htu` 必须等于完整 URL） |
| `x-freecode-surface` | `desktop`（推理） |
| `x-freecode-conversation` | 会话 ID（桌面端用 UUID；同会话复用可吃到上游前缀缓存） |
| `x-freecode-conversation-created-at` | 毫秒时间戳字符串 |
| `x-freecode-desktop-funded-catalog` | `1`（仅模型目录） |

## 五、端点一览

| 端点 | 方法 | 说明 |
| --- | --- | --- |
| `{auth}/api/auth/device/code` | POST | 申请设备码（不要 DPoP） |
| `{auth}/api/auth/oauth2/token` | POST | 设备码 / refresh token 兑换（要 DPoP） |
| `{api}/api/auth/get-session` | GET | 校验 token + 登记设备指纹；返回 `{session,user}` |
| `{api}/api/workspace/funded-models` | GET | 模型目录 `{models:[{id,label}],defaultModel,…}` |
| `{api}/api/workspace/inference/v1/messages` | POST | 推理（Anthropic Messages；`stream:true` 返回 Anthropic SSE） |
| `{api}/api/workspace/usage` | GET | 用量（网关暂未用） |

## 六、SSE 事件形状（上游）

```text
event: message_start
data: {"type":"message_start","message":{"id":"msg_…","role":"assistant","model":"free","content":[],…,"usage":{"input_tokens":0,"output_tokens":0}}}\n\n
event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}\n\n
event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"…"}}\n\n
event: content_block_stop / message_delta{"delta":{"stop_reason":"end_turn"},"usage":{…}} / message_stop\n\n
```

工具调用块为 `content_block_start{type:"tool_use",id,name}` +
`content_block_delta{type:"input_json_delta",partial_json}`。
`internal/gateway/stream.go` 据此翻译成 OpenAI `chat.completion.chunk`（含 `tool_calls`）。

## 七、错误语义

| 状态 | `code` | 含义 | 网关处理 |
| --- | --- | --- | --- |
| 409 | `client_update_required` | 客户端版本过旧 | 直接透传，需调 `FREECODE2API_CLIENT_VERSION`；`/api/status` 会标 `clientUpdateRequired` |
| 403 | `device_verification_required` | 设备未登记 / 指纹弱 | 先 `get-session` 登记设备再重试一次；仍失败则透传 |
| 401 | — | access token 失效 | 刷新 token 重试一次；仍 401 则封禁该账号 |
| 429 / 5xx | — | 限流 / 上游抖动 | 冷却该账号（`Retry-After`，无该头时默认 45s，上限 5 分钟）并换号 |
| 400 / 404 / 413 | — | 请求本身不合法 | 不换号，直接透传 |

## 八、浏览器会话 cookie 为什么不能直接用

`freecode.sh.har` 里抓到的是浏览器会话 cookie `__Secure-freecode.session_token`。
实测：

- 它能读钱包类接口：`GET https://auth.freecode.sh/api/workspace/funded-models` → 200；
- 但推理端点对 cookie 请求先报 `409 client_update_required`（版本头要跟桌面端一致），
  补齐版本头后仍是 `403 device_verification_required`——因为会话 cookie 走的不是
  DPoP 凭证，`get-session` 也返回 `null`，无法完成设备登记。

所以本网关的账号凭据是 **refresh token + DPoP 私钥**（设备登录产物），
而不是 cookie 转发。

## 九、飞书/设备层面的实测记录

```text
# 设备码（不要 DPoP）
POST /api/auth/device/code  → 200 {device_code, user_code, …}
# 兑换（DPoP + form）
POST /api/auth/oauth2/token → 200 {access_token(1h), refresh_token(fc_rt_…), token_type:"DPoP"}
# 刷新一次
POST /api/auth/oauth2/token (grant_type=refresh_token) → 200，refresh_token 变化
# 会话（同时完成设备登记）
GET  /api/auth/get-session → 200 {session:{clientType:"cli"}, user:{id,name,email}}
# 目录
GET  /api/workspace/funded-models → 200 {"models":[{"id":"free",…},{"id":"gemini-neon",…}],"defaultModel":"free"}
# 推理（非流式）
POST /api/workspace/inference/v1/messages
     {"model":"free","max_tokens":32,"messages":[{"role":"user","content":"say hi only"}]}
  → 200 {"id":"msg_…","type":"message","content":[{"type":"text","text":"Hi!"}],
         "stop_reason":"end_turn","usage":{"input_tokens":746,"output_tokens":4}}
     （上游有约 740 token 的固定前置提示，与网关无关）
# 推理（流式）
  → 200 text/event-stream，事件形状见 §6
# 模型前缀
  {"model":"freecode/free"} 同样 200（上游接受带前缀写法，网关统一剥离）
```

上游响应头里会带 `x-freecode-request-id` / `x-freecode-model-tier` / `x-freecode-trace-id`，
网关会转发给客户端。
