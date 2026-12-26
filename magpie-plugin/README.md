# opencode-freecode-auth（magpie / OpenCode 提供方插件）

把 [freecode.sh](https://freecode.sh) 接成 [magpie](https://github.com/yetone/magpie) 的一个提供方：
设备流登录、DPoP 自证、按账号派生的设备指纹、用量卡片与每日模型凭证。装好之后 Claude Code、
Codex、Gemini CLI、OpenCode 都能用 `freecode/free`、`freecode/gemini-neon` 这些模型，多账号、
故障切换、路由策略由 magpie 负责。

实现与仓库里的 Go 版网关同协议（`internal/freecode`）；机器指纹算法逐字节对齐
（测试里用同一个指纹常量做交叉验证）。

## 安装与登录

```sh
magpie plugin add ./magpie-plugin          # 本地文件夹，就地加载
magpie plugin login freecode               # 打开浏览器，确认设备码
magpie plugin                               # freecode (FreeCode, 2 models) signed in
magpie provider test freecode              # ✓ chat … · free
magpie quota                               # freecode · 今日额度 40% ↻
```

在 app 里：**Plugins → Add a plugin** 选这个文件夹，然后在提供方那一行点登录。

## 它做了什么

| 环节 | 实现 |
| --- | --- |
| 登录 | OAuth 设备流：`POST /api/auth/device/code` → 浏览器确认设备码 → `POST /api/auth/oauth2/token`（带 DPoP）。`auth.methods[0]` 是 `type:"oauth"`，magpie 负责开浏览器、显示设备码 |
| DPoP | P-256 私钥（WebCrypto 生成，JWK 随账号保存在 `plugin-auth.json`）；每个请求签一次 proof，带 `ath`（access token 的 sha256） |
| 设备指纹 | 复刻 `calculateMachineIdentity`：`machineId` / 硬件 UUID / hostname / CPU / MAC / 内存桶 → `x-freecode-machine-identity`（quality=strong） |
| 按账号设备 | 每个账号在登录时得到一个新的**设备盐** `deviceSalt`；`machineId` / 系统 UUID 由盐派生成本地合法 UUID，hostname 加盐后缀，安装号 `h1_…` 也按盐派生 —— 上游看到的是 N 台互不关联的设备（上游按设备限流 `429 model_device_rate_limited`） |
| 凭据轮换 | `auth.refresh`：refresh token 上游每次刷新都会轮换；magpie 保证同一账号一次只续期一个；`invalid_grant` 抛 `signIn:"expired"` 让 magpie 提示重新登录 |
| 设备登记自愈 | 403 `device_verification_required` → 用同一份身份调一次 `get-session` 登记，然后重试一次 |
| 模型目录 | `provider.models`：`GET /api/workspace/funded-models`（带 `x-freecode-desktop-funded-catalog: 1`），按账号返回；拉不到就保留上次列表 |
| 上游协议 | `config` 里 `npm: "@ai-sdk/anthropic"`（Anthropic Messages），`api: https://api.freecode.sh/api/workspace/inference/v1`（magpie 自动拼 `/messages`），`passthrough: true` 让 Claude Code 的原样请求体与 `anthropic-beta` 头直通上游 |
| 会话亲和 | `chat.headers`：把 magpie 的 `sessionID` 映射成 `x-freecode-conversation`，并记住该会话的 `created-at`（复用上游会话级前缀缓存） |
| 用量卡片 | `auth.usage`：`GET /api/workspace/usage` → `windows[{name:"今日额度", used: usedRatio*100, resetsAt}]` + `display`（tokens / 消息数） |
| 每日凭证 | `auth.checkin`：`GET /funded-models` 找 `ergoVoucher.nextClaimableVoucherId` → `POST /api/workspace/model-vouchers/claim`；已领过返回 `done` |

## 测试

```sh
cd magpie-plugin && node --test test/*.test.mjs
```

- `identity.test.mjs`：同一份快照的指纹必须等于 Go 版/桌面端原型常量 `s8YmnQW…`；派生稳定性、quality 等级、安装号形状
- `dpop.test.mjs`：JWK 生成、proof 签名可验证、绑定方法/URL、`ath` 计算
- `flow.test.mjs`：对着本地假上游跑完整链路（登录 → 目录 → 推理头 → 403 登记重试 → 刷新 → 用量 → 凭证 → 错误透传）

## 已知边界

- **没有在真实 magpie 上跑过端到端**（开发机没装 magpie / Bun）；插件契约按官方文档实现，本地测试只覆盖到插件钩子本身。
- 设备指纹探测要 spawn 系统命令：Windows 走 `reg query` + PowerShell CIM，Linux 读 `/etc/machine-id` 与 `/sys/class/dmi/id/*`，macOS 走 `ioreg`/`sysctl`。读不到机器码时 `quality` 会退化为 `medium`，上游推理会以 `403 device_verification_required` 拒绝。
- 客户端版本是常量 `CLIENT_VERSION`（当前 `0.1.0-rc.2037`）；上游发新版后在 `src/constants.mjs` 改一处即可。
- 与 Go 版网关各自是「一台设备」：同一账号在两边各自登记一条设备记录，互不影响。
- `provider.models` 的模型元信息（上下文长度等）来自 `KNOWN_MODELS` 兜底；上游目录只给 `id` 与展示名。
- 出口代理用 magpie 自己的「按提供方/账号设置代理」；Go 网关里的「死出口退役」在插件侧没有对应（那是本机出口池才需要的事）。
