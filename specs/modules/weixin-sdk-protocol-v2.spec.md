# Module Spec: weixin-clawbot Go SDK Protocol v2.4.5

- **Specification ID:** `SPEC-WXBOT-SDK-V2`
- **Target Package:** `github.com/daemon365/weixin-clawbot`
- **Protocol Reference:** `openclaw-weixin` (TypeScript v2.4.5)

---

## 1. Overview
`weixin-clawbot` 提供针对微信 iLink Bot 协议的高可用、安全且符合最新协议标准 (v2.4.5) 的 Go SDK 基础库。包含扫码登录、长轮询监听、消息收发、AES-ECB 媒体加解密上传下载、生命周期状态通知与网络韧性分类。

---

## 2. Interface / API Contract

### 2.1 Types (`types.go`)
- **MessageItemType:**
  - `MessageItemTypeNone = 0`
  - `MessageItemTypeText = 1`
  - `MessageItemTypeImage = 2`
  - `MessageItemTypeVoice = 3`
  - `MessageItemTypeFile = 4`
  - `MessageItemTypeVideo = 5`
  - `MessageItemTypeToolCallStart = 11`
  - `MessageItemTypeToolCallResult = 12`
- **ToolCall 结构:**
  - `ToolCallStartItem`: `{ ToolName: string, ToolCallID: string }`
  - `ToolCallResultItem`: `{ ToolName: string, ToolCallID: string, Status: string }`
- **BaseInfo 结构:**
  - `ChannelVersion string`
  - `BotAgent string`
- **WeixinMessage 结构:**
  - 增加 `RunID string`
- **Lifecycle Requests/Responses:**
  - `NotifyStartRequest` / `NotifyStartResponse`
  - `NotifyStopRequest` / `NotifyStopResponse`
  - `SendMessageResponse`: `{ Ret: int, ErrMsg: string }`
  - `GetUploadURLResponse`: 增加 `UploadFullURL string`
  - `CDNMedia`: 增加 `FullURL string`

### 2.2 Bot Agent Sanitizer (`bot_agent.go`)
- 函数: `SanitizeBotAgent(raw string) string`
- 规则:
  - 语法: `name/version [ (comment) ]`
  - `name`: 1-32 字符 (`[A-Za-z0-9_.\-]`)
  - `version`: 1-32 字符 (`[A-Za-z0-9_.+\-]`)
  - `comment`: 1-64 字符 (可打印 ASCII 排除 `(` `)`)
  - 最大字节限制: 256 bytes
  - 默认值: `"OpenClaw"`

### 2.3 QR Login & State Machine (`client.go`)
- `fetchQRCode`:
  - 支持传入 `local_token_list []string`
  - 请求 `ilink/bot/get_bot_qrcode?bot_type={bot_type}` (POST, body 带 `local_token_list`)
- `pollQRStatus`:
  - 支持参数 `verify_code`
  - 响应状态处理:
    - `"wait"`: 继续轮询
    - `"scaned"`: 已扫码，若携带 verify_code 则清除暂存
    - `"need_verifycode"`: 提示用户输入配对码并提交
    - `"verify_code_blocked"`: 配对码错误过多锁定，刷新二维码
    - `"scaned_but_redirect"`: 读取 `redirect_host` 切换后续轮询的 BaseURL
    - `"binded_redirect"`: 账号已绑定本端，返回 `AlreadyConnected = true` 且不报错
    - `"confirmed"`: 登录成功，返回凭据
    - `"expired"`: 二维码过期，最多重试刷新 3 次

### 2.4 Error Classifier (`error_classifier.go`)
- 函数: `ClassifyNetworkError(err error) NetworkErrorKind`
- 类型:
  - `NetworkErrorDNS`
  - `NetworkErrorTCP`
  - `NetworkErrorTLS`
  - `NetworkErrorTimeout`
  - `NetworkErrorUnknown`

### 2.5 API Client (`api.go`)
- 请求头:
  - 移除手动 `Content-Length`
  - 添加 `iLink-App-Id` 与 `iLink-App-ClientVersion` (0x00MMNNPP)
  - 保留 `Authorization`, `AuthorizationType`, `SKRouteTag`, `X-WECHAT-UIN`
- 接口方法:
  - `NotifyStart(ctx context.Context, timeout time.Duration) error`
  - `NotifyStop(ctx context.Context, timeout time.Duration) error`
  - `SendMessage`: 解析返回值 `SendMessageResponse`，当 `Ret != 0` 时返回具体错误

### 2.6 CDN Manager (`cdn.go`)
- 上传:
  - 优先支持 `GetUploadURLResponse.UploadFullURL`
  - 4xx 客户端错误快速失败，5xx / 网络错误重试最多 3 次
- 下载:
  - 优先支持 `CDNMedia.FullURL`

---

## 3. Acceptance Criteria (BDD)

### Feature 1: Bot Agent Sanitization
#### Scenario: [SPEC-WXBOT-001] Valid UA Sanitization
- **Given** 输入合法 UA `MyApp/1.0.0 (Linux x86_64) Bot/2.0`
- **When** 调用 `SanitizeBotAgent`
- **Then** 返回匹配原格式的合规字符串

#### Scenario: [SPEC-WXBOT-002] Invalid / Oversize UA Fallback
- **Given** 输入超长、含非法字符或空字符串
- **When** 调用 `SanitizeBotAgent`
- **Then** 非法 token 被剔除，为空时返回 `"OpenClaw"`

### Feature 2: QR Login State Machine
#### Scenario: [SPEC-WXBOT-003] Binded Redirect
- **Given** 二维码被已绑定账号扫描
- **When** 服务端返回 `status: "binded_redirect"`
- **Then** `WaitLogin` 返回 `AlreadyConnected = true` 且 `err == nil`

#### Scenario: [SPEC-WXBOT-004] IDC Redirection
- **Given** 服务端下发 `status: "scaned_but_redirect"`, `redirect_host: "sz.ilinkai.weixin.qq.com"`
- **When** Client 处理状态响应
- **Then** 后续轮询切换至 `https://sz.ilinkai.weixin.qq.com`

### Feature 3: API & Lifecycle Notifications
#### Scenario: [SPEC-WXBOT-005] NotifyStart & NotifyStop
- **Given** 配置好的 `APIClient`
- **When** 分别调用 `NotifyStart` 和 `NotifyStop`
- **Then** 正确请求 `ilink/bot/notifystart` 与 `ilink/bot/notifystop` 并在 `Ret == 0` 时成功返回

#### Scenario: [SPEC-WXBOT-006] SendMessage Return Value Checking
- **Given** 服务端返回 `{"ret": -1, "errmsg": "system busy"}`
- **When** 调用 `SendMessage`
- **Then** 函数返回包含 `-1` 与 `"system busy"` 的错误，不发生静默失败
