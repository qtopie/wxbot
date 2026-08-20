# wxbot

微信 (WeChat / Weixin) iLink Bot 官方协议 Go 原生 SDK 与 CLI 自动化工具。

基于最新版本的微信 iLink Bot 协议标准（对齐 openclaw-weixin v2.4.5），提供扫码登录、长轮询消息监听、消息发送、多媒体 AES-ECB 加解密传输与生命周期管理能力。

---

## 🌟 核心特性

- **最新协议对齐 (v2.4.5)**: 
  - 支持 `local_token_list` 识别已有连接与 `binded_redirect` 状态。
  - 支持 `need_verifycode` 与 `verify_code_blocked` 配对码输入与校验流程。
  - 支持 IDC 机房重定向 (`scaned_but_redirect`)。
  - 支持 `TOOL_CALL_START` (11) 与 `TOOL_CALL_RESULT` (12) 进度与工具调用消息。
  - 支持 `run_id` 链路追踪与 `NotifyStart` / `NotifyStop` 账号生命周期状态上报。
  - 支持 `UploadFullURL` / `FullURL` 优先的 CDN 媒体加速上传下载。
- **开箱即用的 CLI 工具**: 包含扫码登录、监听并自动回复、消息单发、账号凭据管理。
- **高可用与网络韧性**: 内置 DNS / TCP / TLS / Timeout 错误分类器与 Stale Token (-14) 冷却隔离保护。
- **零外部繁重依赖**: 遵循 Effective Go 标准，仅依赖终端二维码渲染库。

---

## 📁 目录结构

```text
.
├── cmd/
│   └── main.go           # CLI 入口工具 (login, monitor, send, accounts)
├── pkg/
│   └── wxclaw/           # SDK 核心实现包 (Go package: wxclaw)
│       ├── types.go      # 协议模型与请求/响应结构体
│       ├── client.go     # 扫码登录客户端与状态机
│       ├── api.go        # 底层 iLink CGI Client
│       ├── send.go       # 高级消息外发 (Conversation / Typing / Markdown 处理)
│       ├── monitor.go    # 长轮询监听引擎
│       ├── cdn.go        # CDN 多媒体 AES-ECB 加解密上传/下载
│       ├── session_guard.go # Token 冷却隔离保护
│       ├── bot_agent.go  # BotAgent UA 清洗器
│       ├── error_classifier.go # 网络错误分类器
│       └── storage.go    # 凭据与 SyncBuf 本地持久化
└── specs/                # Spec-First 契约与 BDD 验收标准
```

---

## 🚀 快速开始

### 1. 安装与构建

```bash
# 获取源码
git clone https://github.com/qtopie/wxbot.git
cd wxbot

# 编译 CLI 工具
go build -o bin/wxbot cmd/main.go
```

### 2. CLI 使用指南

#### 扫码登录
在终端渲染二维码并等待微信扫码确认：
```bash
./bin/wxbot login --hint my-bot
```

#### 启动消息监听 (支持 ping 自动回复 pong + 正在输入状态)
```bash
./bin/wxbot monitor
```

#### 手动发送消息
```bash
./bin/wxbot send --to "user@im.wechat" --context-token "<TOKEN>" --text "Hello from wxbot Go SDK!"
```

#### 查看已保存的账号
```bash
./bin/wxbot accounts
```

---

### 3. SDK 库调用示例

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/qtopie/wxbot/pkg/wxclaw"
)

func main() {
	ctx := context.Background()

	// 1. 初始化客户端并扫码登录
	client := wxclaw.NewClient(wxclaw.Options{})
	account, err := client.LoginInteractive(ctx, wxclaw.InteractiveLoginOptions{
		SaveDir: ".weixin-accounts",
	})
	if err != nil {
		log.Fatalf("login failed: %v", err)
	}

	fmt.Printf("Login success: AccountID=%s\n", account.AccountID)

	// 2. 发送消息与触发“正在输入...”
	sender := wxclaw.NewSender(wxclaw.SenderOptions{
		Token: account.BotToken,
	})
	conv := sender.Conversation(wxclaw.Target{
		ToUserID:     "user@im.wechat",
		ContextToken: "CONTEXT_TOKEN",
	})

	// 触发输入状态
	_ = conv.SendTyping(ctx, wxclaw.TypingStatusTyping)

	// 发送文本
	clientID, err := conv.SendText(ctx, "Hello from Go SDK!")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Message sent: %s\n", clientID)
}
```

---

## 🧪 运行测试

```bash
# 运行全部单元测试及并发竞争检测
go test -race -cover ./pkg/wxclaw/...
```
