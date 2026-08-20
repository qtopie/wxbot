# API Spec: Weixin iLink Bot Protocol

- **Scope:** `openclaw-weixin` 插件对接的微信 **iLink bot** 协议（个人微信号 bot 通道，非公众号/企业微信官方 API）。
- **Status:** Draft（基于源码逆向整理，待用户 Sign-off）
- **Source of Truth:** 本文档为协议契约 SSOT；实现以 `src/api/*`、`src/auth/*`、`src/cdn/*`、`src/messaging/*`、`src/monitor/*` 为准。
- **Peer dependency:** `openclaw >= 2026.5.12`

---

## 0. 功能矩阵（Feature ↔ Endpoint）

本表为协议能力总览；逐项细节见后续章节与 §11 / §10。

### 0.1 按能力分组

#### 1. 登录与账号绑定
| 功能 | 接口 / 机制 |
|---|---|
| 获取登录二维码 | `POST /ilink/bot/get_bot_qrcode?bot_type=3`（带 `local_token_list` 加速复用） |
| 轮询扫码状态（长轮询） | `GET /ilink/bot/get_qrcode_status?qrcode=...`（状态机：wait / scaned / confirmed / expired / need_verifycode / verify_code_blocked / scaned_but_redirect / binded_redirect） |
| 保存凭证 / 多账号 | 本地 `saveWeixinAccount` + `normalizeAccountId`（bot ID 归一为文件安全名） |

#### 2. 消息收取
| 功能 | 接口 / 机制 |
|---|---|
| 拉取入站消息（长轮询，hold ≤35s） | `POST /ilink/bot/getupdates`（带 `get_updates_buf` 同步游标） |
| 断点续拉 | `get_updates_buf` 落盘，重启后恢复 |
| 命令鉴权 | DM 策略 `pairing`（allowFrom 白名单 / 遗留 userId） |

#### 3. 消息发送（结构化 `item_list`）
| 功能 | 接口 / 机制 |
|---|---|
| 发送文本 / 图片 / 语音 / 文件 / 视频 | `POST /ilink/bot/sendmessage`（每条 `item_list` 单元素；媒体先发 caption 再发媒体项） |
| 对话关联 | 下行必须 echo 入站 `context_token`（按 `accountId:userId` 缓存/落盘） |
| 引用消息 | `MessageItem.ref_msg`（图片引用可提取为传入媒体） |

> 支持的消息类型（`item_list[].type`）：文本 1 / 图片 2 / 语音 3 / 文件 4 / 视频 5；语音带 `text` 字段即语音转文字。

#### 4. 媒体文件传输（CDN + AES-128-ECB）
| 功能 | 接口 / 机制 |
|---|---|
| 预签名上传地址 | `POST /ilink/bot/getuploadurl`（`media_type`: IMAGE 1 / VIDEO 2 / FILE 3 / VOICE 4） |
| 加密上传 | `POST {cdnBaseUrl}/upload?encrypted_query_param=<upload_param>&filekey=<filekey>`（密文放 body，读响应头 `x-encrypted-param`） |
| 加密下载 | `GET {cdnBaseUrl}/download?encrypted_query_param=...` + `decryptAesEcb` |
| 加解密 | AES-128-ECB（PKCS7），key 随机生成 / base64 传递 |

#### 5. "正在输入"状态
| 功能 | 接口 / 机制 |
|---|---|
| 取输入指示票据 | `POST /ilink/bot/getconfig` → `typing_ticket` |
| 发送 typing / 取消 | `POST /ilink/bot/sendtyping`（`status`: 1=typing / 2=cancel） |

#### 6. Channel 生命周期
| 功能 | 接口 / 机制 |
|---|---|
| 通知服务端启动 | `POST /ilink/bot/msg/notifystart` |
| 通知服务端停止 | `POST /ilink/bot/msg/notifystop` |

#### 7. Agent 工具调用进度（结构化输出）
| 功能 | 接口 / 机制 |
|---|---|
| 展示工具调用开始/结果 | `sendmessage` 的 `tool_call_start_item`（type 11）/ `tool_call_result_item`（type 12） |
| 进度消息开关 | 配置 `replyProgressMessages`（默认 true） |

#### 8. 会话韧性
| 功能 | 接口 / 机制 |
|---|---|
| token 过期暂停 | `errcode -14` → `pauseSession` |
| 失败退避 | 连续失败 3 次退避 30s，否则 2s 重试 |
| 热重载 | `abortSignal` 取消在途长轮询 |

### 0.2 接口总表

| 接口 | 方法 | 核心功能 |
|---|---|---|
| `get_bot_qrcode` | POST | 登录二维码 |
| `get_qrcode_status` | GET | 扫码状态轮询 |
| `getupdates` | POST | **收消息（长轮询）** |
| `sendmessage` | POST | **发消息（文本/媒体/工具进度）** |
| `getuploadurl` | POST | 媒体预签名上传 |
| `getconfig` | POST | 取 typing_ticket |
| `sendtyping` | POST | 正在输入指示 |
| `notifystart` / `notifystop` | POST | Channel 启停通知 |
| `{cdn}/upload` · `{cdn}/download` | POST/GET | 媒体加密上传/下载 |

### 0.3 已知限制
- **群聊未启用**：proto 预留 `group_id`，实际 `chatTypes: ["direct"]`，仅 1:1。
- **无历史消息 API**：仅有 `get_updates_buf` 游标，错过窗口不可回溯。
- **速率限制未公开**：需实测，避免触发限速/拦截。
- **`bot_type=3` 含义**：硬编码，官方未说明。

---

## 1. Overview & Architecture

iLink bot 是面向个人微信账号的 bot 通道。客户端（本插件）作为 **长轮询消费者 + 下行发送方**：

```mermaid
sequenceDiagram
    participant WX as 微信服务端
    participant C as openclaw-weixin (client)
    participant AG as OpenClaw 核心 (agent pipeline)

    Note over C,WX: 登录: get_bot_qrcode + get_qrcode_status (长轮询)
    C->>WX: POST ilink/bot/get_bot_qrcode?bot_type=3
    WX-->>C: { qrcode, qrcode_img_content }
    loop 长轮询
        C->>WX: GET ilink/bot/get_qrcode_status?qrcode=...
        WX-->>C: { status: wait|scaned|confirmed|... }
    end

    Note over C,WX: 运行期: 启停通知
    C->>WX: POST ilink/bot/msg/notifystart

    loop 收消息长轮询
        C->>WX: POST ilink/bot/getupdates (get_updates_buf)
        WX-->>C: { msgs[], get_updates_buf }
        C->>AG: 派发消息 (带 context_token)
        AG-->>C: 回复文本/媒体
        C->>WX: POST ilink/bot/sendmessage (echo context_token)
    end

    Note over C,WX: 媒体: 下行需经 CDN 加解密
    C->>WX: POST ilink/bot/getuploadurl
    WX-->>C: { upload_full_url / upload_param }
    C->>WX: POST {cdnBaseUrl}/upload (AES-128-ECB 密文)
    WX-->>C: x-encrypted-param (响应头)
```

**两种 Base URL：**
- 登录 API：`https://ilinkai.weixin.qq.com`（固定，`login-qr.ts:31 FIXED_BASE_URL`）。
- 运行期 API：`account.baseUrl`（登录成功由服务端 `baseurl` 下发；默认 `DEFAULT_BASE_URL`）。
- 媒体 CDN：`account.cdnBaseUrl`（与 `baseUrl` 分离）。源码 `auth/accounts.ts:12` 硬编码默认 `CDN_BASE_URL = "https://novac2c.cdn.weixin.qq.com/c2c"`，可由配置 `cdnBaseUrl` 覆盖（`config/config-schema.ts:13`）。**与外部逆向文档一致，无冲突**。

**两个 npm 包（接入形态）：**
- `@tencent-weixin/openclaw-weixin`：协议实现包（本仓库），含 `auth/ api/ cdn/ messaging/ monitor/ config/ storage/`。
- `@tencent-weixin/openclaw-weixin-cli`：CLI 安装器（`npx @tencent-weixin/openclaw-weixin-cli install`，检测 openclaw CLI → 装插件 → 引导扫码 → 重启 Gateway）。

---

## 2. Transport & Common Headers（`api/api.ts`）

所有请求使用 `fetch`，JSON body（`Content-Type: application/json`）。

### 公共请求头（`buildCommonHeaders`，`api/api.ts:228`）

| Header | 取值 | 说明 |
|---|---|---|
| `iLink-App-Id` | `package.json` 顶层 `ilink_appid` | 渠道标识 |
| `iLink-App-ClientVersion` | `0x00MMNNPP`（uint32） | 由 `package.json` 版本 `major<<16\|minor<<8\|patch` 编码 |
| `SKRouteTag` | 配置 `routeTag`（可选） | 灰度路由标签 |

### 鉴权请求头（`buildHeaders`，`api/api.ts:240`）

| Header | 取值 | 说明 |
|---|---|---|
| `Authorization` | `Bearer <ilink_bot_token>` | 仅在 `token` 非空时附加 |
| `AuthorizationType` | `ilink_bot_token` | 固定值 |
| `X-WECHAT-UIN` | `base64(random uint32)` | 每次请求随机生成（`randomWechatUin`）。作用：**防重放**（replay protection），服务端据此拒绝复用/过期请求 |

> 登录类请求（`get_bot_qrcode`/`get_qrcode_status`）走 `apiGetFetch`，**不带** `Authorization` / `X-WECHAT-UIN`，仅带公共头。

### 超时约定（`api/api.ts:210`）

| 类型 | 默认超时 |
|---|---|
| 长轮询 `getupdates` / `get_qrcode_status` | `35_000 ms` |
| 常规 API（`sendmessage`/`getuploadurl`） | `15_000 ms` |
| 轻量 API（`getconfig`/`sendtyping`/`notify*`） | `10_000 ms` |

客户端对长轮询做超时兜底：超时或外部 abort 均返回 `ret:0` 的空响应，由监控循环重试（见 §9）。

---

## 3. Common Envelope: `base_info`（`api/types.ts:7`）

每个 API 请求体都内嵌 `base_info`：

```json
{ "base_info": { "channel_version": "2.4.6", "bot_agent": "OpenClaw" } }
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `channel_version` | string | 取自 `package.json` 版本 |
| `bot_agent` | string | UA 风格 `Name/Version [ (comment) ]`，经 `sanitizeBotAgent` 净化，≤256 字节；仅可观测，不参与鉴权/路由 |

---

## 4. Endpoints

### 4.1 `ilink/bot/getupdates` — 入站长轮询（`api/api.ts:430`）

**Request body：**
```json
{ "get_updates_buf": "<base64>", "base_info": { ... } }
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `get_updates_buf` | string | 上次响应下发的游标，首次/重置后传 `""`；`sync_buf` 为废弃字段。**必须每次用最新值回传，否则会重复收到消息**（类似 DB cursor） |

**Response `GetUpdatesResp`（`api/types.ts:207`）：**

| 字段 | 类型 | 说明 |
|---|---|---|
| `ret` | int | `0` = 成功 |
| `errcode` | int | 失败错误码（如 `-14` = token 过期） |
| `errmsg` | string | 错误描述 |
| `msgs` | `WeixinMessage[]` | 本次拉取到的消息 |
| `get_updates_buf` | string | 下次请求回传的游标，需落盘 |
| `longpolling_timeout_ms` | int | 服务端建议的下次轮询超时 |

### 4.2 `ilink/bot/sendmessage` — 下行发送（`api/api.ts:503`）

**Request body：** `{ ...SendMessageReq, base_info }`，`SendMessageReq = { msg: WeixinMessage }`。

**Response `SendMessageResp`（`api/types.ts:226`）：** `{ ret, errmsg }`；`ret != 0` 抛错。

### 4.3 `ilink/bot/getuploadurl` — 预签名上传 URL（`api/api.ts:474`）

**Request `GetUploadUrlReq`（`api/types.ts:32`）：**

| 字段 | 类型 | 说明 |
|---|---|---|
| `filekey` | string | 由客户端生成 |
| `media_type` | int | `UploadMediaType`: IMAGE=1, VIDEO=2, FILE=3, VOICE=4 |
| `to_user_id` | string | 接收方 |
| `rawsize` / `rawfilemd5` | int / string | 明文大小 / 明文 MD5 |
| `filesize` / `thumb_*` | int | AES-128-ECB 加密后大小；缩略图相关字段 IMAGE/VIDEO 必填 |
| `aeskey` | string | 加密 key |
| `no_need_thumb` | bool | 默认 false |

**Response `GetUploadUrlResp`（`api/types.ts:55`）：** `{ upload_param, thumb_upload_param, upload_full_url }`；优先用 `upload_full_url`（完整 URL），否则用 `upload_param`+`filekey` 客户端拼接。

### 4.4 `ilink/bot/getconfig` — 取 bot 配置（`api/api.ts:523`）

**Request：** `{ ilink_user_id, context_token?, base_info }`
**Response `GetConfigResp`（`api/types.ts:251`）：** `{ ret, errmsg, typing_ticket }`（base64 ticket，供 `sendtyping` 使用）。

### 4.5 `ilink/bot/sendtyping` — 输入中指示（`api/api.ts:543`）

**Request `SendTypingReq`（`api/types.ts:238`）：** `{ ilink_user_id, typing_ticket, status }`，`status`: 1=typing / 2=cancel。

### 4.6 `ilink/bot/msg/notifystart` · `notifystop`（`api/api.ts:561`）

channel 启停时通知服务端，body 仅 `{ base_info }`。`ret != 0` 仅告警不阻断。

### 4.7 登录端点（`auth/login-qr.ts`）

| 端点 | 方法 | 说明 |
|---|---|---|
| `ilink/bot/get_bot_qrcode?bot_type=3` | POST | body `{ local_token_list }`；响应 `{ qrcode, qrcode_img_content }` |
| `ilink/bot/get_qrcode_status?qrcode=...[&verify_code=...]` | GET 长轮询 | 响应 `StatusResponse`（§8） |

---

## 5. Message Model（`api/types.ts`）

统一消息 `WeixinMessage`（`api/types.ts:180`）：

| 字段 | 类型 | 说明 |
|---|---|---|
| `seq` / `message_id` | int | 序号 / 消息 ID |
| `from_user_id` / `to_user_id` | string | 发送方 / 接收方。**ID 格式规律**：用户为 `xxx@im.wechat`；bot 自身为 `xxx@im.bot`（上行消息 `to_user_id`、下行 `sendmessage` 的 `from_user_id` 留空，由服务端填入 bot ID） |
| `client_id` | string | 客户端幂等 ID |
| `create_time_ms` / `update_time_ms` / `delete_time_ms` | int | 毫秒时间戳 |
| `session_id` / `group_id` | string | 会话 / 群组（本通道仅 direct，group 未用） |
| `message_type` | int | `MessageType`: USER=1, BOT=2 |
| `message_state` | int | `MessageState`: NEW=0, GENERATING=1, FINISH=2 |
| `item_list` | `MessageItem[]` | 内容项（见下） |
| `context_token` | string | 每条消息下发、下行须 echo（§7.2） |
| `run_id` | string | 一次 agent 运行的关联 ID |

`MessageItem`（`api/types.ts:163`）：`type` 标签 + 对应内容字段之一。

`MessageItemType` 枚举（`api/types.ts:70`）：

| 值 | 名称 | 内容字段 |
|---|---|---|
| 1 | TEXT | `text_item.text` |
| 2 | IMAGE | `image_item`（`media`, `aeskey`, 尺寸/缩略图） |
| 3 | VOICE | `voice_item`（`media`, `encode_type`, `sample_rate`, `playtime`, `text` 语音转写） |
| 4 | FILE | `file_item`（`media`, `file_name`, `md5`, `len`） |
| 5 | VIDEO | `video_item`（`media`, `video_size`, `thumb_media`） |
| 11 | TOOL_CALL_START | `tool_call_start_item`（`tool_name`, `tool_call_id`） |
| 12 | TOOL_CALL_RESULT | `tool_call_result_item`（`tool_name`, `tool_call_id`, `status`） |

引用消息：`MessageItem.ref_msg`（`RefMessage`: `title` + `message_item`），图片引用可被提取为传入媒体。

**下行构造规则（`messaging/send.ts`）：** 每条 `sendmessage` 的 `item_list` 仅含 1 项；媒体消息先发可选 TEXT caption 再发媒体项，各自独立请求。

---

## 6. Media & CDN Crypto（`cdn/`）

媒体一律经 CDN 中转并 **AES-128-ECB** 加密（PKCS7 填充，`cdn/aes-ecb.ts`）。JSON 中的字节字段（如 `aes_key`）以 base64 字符串传递。

### 6.1 入站（下载解密）

`CDNMedia`（`api/types.ts:92`）：`encrypt_query_param` + `aes_key`(base64) + `encrypt_type`(0=仅加密fileid / 1=打包缩略图等) + `full_url`。

下载：`${cdnBaseUrl}/download?encrypted_query_param=...`（`cdn-url.ts:9`）→ 取密文 → `decryptAesEcb(key)`。

### 6.2 出站（加密上传）

1. 客户端随机生成 16 字节 AES key（`send-media.ts`）。
2. `aesEcbPaddedSize` 计算密文大小，`getuploadurl` 预签名。
3. POST 密文到 `${cdnBaseUrl}/upload?encrypted_query_param=<upload_param>&filekey=<filekey>`（`Content-Type: application/octet-stream`）。

> **动词歧义（与外部文档冲突）：** 第三方逆向文档（`hao-ji-xing/openclaw-weixin`）将上传描述为 `PUT`，但**本插件源码 `cdn/cdn-upload.ts` 使用 `POST`**（`method: "POST"`，密文放 request body）。**以源码为准（POST）**；若对接其他客户端，需自行核实动词。
4. 读响应头 `x-encrypted-param` 作为下行 `encrypt_query_param`（`cdn/cdn-upload.ts:61`）。
5. `sendmessage` 媒体项填 `media.encrypt_query_param` + `media.aes_key`(base64) + `encrypt_type:1` + 大小字段。

上传重试：`UPLOAD_MAX_RETRIES=3`；4xx 立即失败，5xx 重试（`cdn/cdn-upload.ts:7`）。

---

## 7. Session Cursors & Per-Message Tokens

### 7.1 `get_updates_buf`（同步游标）

服务端下发、客户端须原样回传；落盘 `storage/sync-buf.ts`，`monitor.ts` 每次成功拉取后 `saveGetUpdatesBuf`，重启后 `loadGetUpdatesBuf` 断点续拉。

### 7.2 `context_token`（每条消息凭证）

- 入站每条消息由 `getupdates` 下发 `context_token`，下行 `sendmessage` **必须原样 echo**（否则服务端拒收/路由失败）。
- 按 `accountId:userId` 缓存（`messaging/inbound.ts` `contextTokenStore`），落盘 `*.context-tokens.json`，`startAccount` 时 `restoreContextTokens` 恢复，用于：
  - 下行时取回对应用户的最近 token；
  - 多账号场景下按收件人反查应使用的发送账号（`findAccountIdsByContextToken`）。

---

## 8. Login / QR State Machine（`auth/login-qr.ts`）

`startWeixinLoginWithQr` 取码（带 `local_token_list`，最多 10 个本地 token 加速复用）→ `waitForWeixinLogin` 长轮询 `get_qrcode_status`。

`StatusResponse.status` 状态机：

| 状态 | 客户端行为 |
|---|---|
| `wait` | 继续轮询（打印 `.`） |
| `scaned` | 提示"正在验证"；若已带 `pendingVerifyCode` 则清除（配对码被接受） |
| `need_verifycode` | 从 stdin 读手机端数字 → 暂存 `pendingVerifyCode` → 下次轮询携带 |
| `expired` | 刷新二维码（≤3 次 `MAX_QR_REFRESH_COUNT`），超限放弃 |
| `verify_code_blocked` | 多次输错，刷新二维码（≤3 次），超限放弃 |
| `scaned_but_redirect` | 切换轮询域名到 `redirect_host`（IDC 重定向） |
| `binded_redirect` | 已绑定本实例，视为成功（`alreadyConnected`，不重复发证） |
| `confirmed` | 返回 `bot_token` + `ilink_bot_id`(账号ID) + `ilink_user_id` + `baseurl` |

登录成功后：`normalizeAccountId(ilink_bot_id)` 归一为文件系统安全名 → `saveWeixinAccount` + `registerWeixinAccountId`，并 `clearStaleAccountsForUserId` 清理同 `userId` 的旧账号。

---

## 9. Resilience & Monitor Loop（`monitor/monitor.ts`）

`monitorWeixinProvider` 长轮询循环：

- **退出条件**：`abortSignal.aborted`（支持 channel 热重载/停止）。
- **游标续拉**：成功则保存 `get_updates_buf`。
- **服务端建议超时**：用 `longpolling_timeout_ms` 更新下次轮询 `nextTimeoutMs`。
- **失败分类**：
  - `errcode/ret == STALE_TOKEN_ERRCODE`（`-14`）→ `pauseSession` 暂停全部请求后 `sleep(pauseMs)`。
  - 连续失败 `MAX_CONSECUTIVE_FAILURES=3` → 退避 `BACKOFF_DELAY_MS=30_000`；否则 `RETRY_DELAY_MS=2_000`。
- **网络错误分类**：`classifyFetchError` 区分 dns / tcp / tls / timeout / unknown，用于诊断日志。

每条消息处理（`messaging/process-message.ts`）：
`slash 命令 (/)` → 媒体下载（优先级 IMAGE>VIDEO>FILE>VOICE，引用媒体兜底）→ 命令鉴权(`dmPolicy: pairing`) → `resolveAgentRoute` → `recordInboundSession` + 写 `context_token` → `createReplyDispatcherWithTyping` 派发 agent → 下行 `sendMessageWeixin`/`sendWeixinMediaFile`，失败回发 `error-notice`。

---

## 10. Open Questions / TODO

- [ ] `group_id` / 群消息能力当前未启用（仅 `chatTypes: ["direct"]`），proto 已预留，后续是否支持群待确认。
- [ ] `tool_call_start_item` / `tool_call_result_item`（值 11/12）的端到端语义与本通道 reply-progress 的关系需补充契约。
- [ ] `sync_buf`（deprecated）字段计划移除时间未定。
- [ ] 错误码全集（如 `-14` 之外的 `errcode`）需从服务端补充官方定义。
- [ ] **历史消息**：无拉取历史消息的 API，仅有 `get_updates_buf` 游标机制（错过窗口的消息不可回溯）。
- [ ] **速率限制**：官方未公开；需实测，避免触发服务端限速/拦截。
- [ ] **`bot_type=3` 含义**：源码硬编码（默认 `DEFAULT_ILINK_BOT_TYPE`），可能对应特定账号类型/套餐，官方未说明。
- [ ] **OpenClaw 账号体系**：登录需经腾讯 iLink 服务器，推测需平台审核/注册；接入前置条件未完全公开。

## 11. 合规与使用边界（接入方须知）

腾讯随本 API 发布《微信 ClawBot 功能使用条款》（签订地深圳南山，适用中国大陆法律）。技术接入方必须了解：

- **腾讯仅是管道**：条款 3.2 明确腾讯仅提供消息收发通道，不存储输入/输出内容，不提供 AI 服务；接入的 Claude/GPT 等由接入方自行负责。
- **腾讯保留控制权**（条款 4.7）：有权决定可连接的第三方 AI 类型/范围/信息收发规模与频率，可对内容识别、风险提示、拦截、阻断。
- **数据隐私**（条款 5.3）：消息内容转发给第三方 AI 且不在腾讯存储；但 **IP 地址、操作记录、设备信息会被收集**用于安全审计。
- **禁止行为**（条款 4.6）：不得绕过/破解微信技术保护措施、不得违反法规、危害网络安全或侵犯他人权益。
- **可终止性**（条款 7.2）：腾讯有权变更/中断/终止本功能。**不应将核心业务完全依赖此 API，需有降级方案。**

> 本节基于第三方逆向文档整理（截至 2026-03，对应 `@tencent-weixin/openclaw-weixin@1.0.2`）；本仓库实现版本为 `2.4.6`，条款细节以腾讯官方最新文本为准。
