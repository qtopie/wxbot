package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/qtopie/wxbot/pkg/wxclaw"
)

func main() {
	loginCmd := flag.NewFlagSet("login", flag.ExitOnError)
	loginSaveDir := loginCmd.String("save-dir", ".weixin-accounts", "Directory to save account credentials")
	loginHint := loginCmd.String("hint", "", "Account hint / alias")

	monitorCmd := flag.NewFlagSet("monitor", flag.ExitOnError)
	monitorAccountID := monitorCmd.String("account", "", "Account ID (ilink_bot_id)")
	monitorToken := monitorCmd.String("token", "", "Bot Token")
	monitorBaseURL := monitorCmd.String("base-url", wxclaw.DefaultBaseURL, "iLink Base URL")
	monitorSaveDir := monitorCmd.String("save-dir", ".weixin-accounts", "Directory containing saved accounts")

	sendCmd := flag.NewFlagSet("send", flag.ExitOnError)
	sendTo := sendCmd.String("to", "", "Target user ID (e.g. user@im.wechat)")
	sendContextToken := sendCmd.String("context-token", "", "Context token for conversation")
	sendText := sendCmd.String("text", "", "Text message to send")
	sendToken := sendCmd.String("token", "", "Bot Token")
	sendBaseURL := sendCmd.String("base-url", wxclaw.DefaultBaseURL, "iLink Base URL")

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "login":
		loginCmd.Parse(os.Args[2:])
		runLogin(*loginSaveDir, *loginHint)

	case "monitor":
		monitorCmd.Parse(os.Args[2:])
		runMonitor(*monitorAccountID, *monitorToken, *monitorBaseURL, *monitorSaveDir)

	case "send":
		sendCmd.Parse(os.Args[2:])
		runSend(*sendTo, *sendContextToken, *sendText, *sendToken, *sendBaseURL)

	case "accounts":
		runListAccounts(".weixin-accounts")

	default:
		fmt.Printf("Unknown command: %s\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println("wxbot CLI - WeChat (Weixin) iLink Bot Tool")
	fmt.Println()
	fmt.Println("Usage:")
	fmt.Println("  wxbot login   [--save-dir .weixin-accounts] [--hint <name>]")
	fmt.Println("  wxbot monitor [--account <bot_id>] [--token <bot_token>] [--save-dir .weixin-accounts]")
	fmt.Println("  wxbot send    --to <user_id> --context-token <token> --text <message> [--token <bot_token>]")
	fmt.Println("  wxbot accounts")
	fmt.Println()
}

func runLogin(saveDir, hint string) {
	ctx := context.Background()
	client := wxclaw.NewClient(wxclaw.Options{
		Output: os.Stdout,
	})

	var localTokens []string
	if accounts, err := wxclaw.ListAccounts(saveDir); err == nil {
		for _, acc := range accounts {
			if acc.BotToken != "" {
				localTokens = append(localTokens, acc.BotToken)
			}
		}
	}

	fmt.Println("🚀 发起微信扫码登录...")
	account, err := client.LoginInteractive(ctx, wxclaw.InteractiveLoginOptions{
		AccountHint:    hint,
		Output:         os.Stdout,
		Input:          os.Stdin,
		SaveDir:        saveDir,
		LocalTokenList: localTokens,
	})
	if err != nil {
		log.Fatalf("❌ 登录失败: %v", err)
	}

	if account.AlreadyConnected {
		fmt.Println("✅ 当前设备已绑定该账号，无需重复连接。")
		return
	}

	fmt.Println()
	fmt.Println("🎉 登录成功！")
	fmt.Printf("  • Account ID : %s\n", account.AccountID)
	fmt.Printf("  • User ID    : %s\n", account.UserID)
	fmt.Printf("  • Base URL   : %s\n", account.BaseURL)
	fmt.Printf("  • Bot Token  : %s\n", maskToken(account.BotToken))
	fmt.Printf("  • 凭据保存路径: %s\n", saveDir)
}

func runMonitor(accountID, token, baseURL, saveDir string) {
	if accountID == "" || token == "" {
		accounts, err := wxclaw.ListAccounts(saveDir)
		if err != nil || len(accounts) == 0 {
			log.Fatalf("❌ 未指定账号且 %s 下无可用账号，请先执行 `wxbot login`", saveDir)
		}
		account := accounts[0]
		accountID = account.AccountID
		token = account.BotToken
		if account.BaseURL != "" {
			baseURL = account.BaseURL
		}
		fmt.Printf("ℹ️ 使用已保存账号: %s (User: %s)\n", accountID, account.UserID)
	}

	api := wxclaw.NewAPIClient(wxclaw.APIOptions{
		BaseURL:   baseURL,
		Token:     token,
		AccountID: accountID,
		BotAgent:  "wxbot-cli/1.0",
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		fmt.Println("\n🛑 收到退出信号，正在优雅停止监听...")
		_ = api.NotifyStop(context.Background(), 5*time.Second)
		cancel()
	}()

	fmt.Println("📡 发送上线通知 (NotifyStart)...")
	if err := api.NotifyStart(ctx, 10*time.Second); err != nil {
		log.Printf("⚠️ NotifyStart 失败: %v", err)
	}

	stateDir := wxclaw.ResolveStateDir()
	syncBufPath := wxclaw.SyncBufFilePath(stateDir, accountID)
	fmt.Printf("👂 开始监听消息 (Account: %s, SyncBuf: %s)...\n", accountID, syncBufPath)

	sender := wxclaw.NewSender(wxclaw.SenderOptions{
		API:        api,
		AccountID:  accountID,
		CDNBaseURL: baseURL,
	})

	err := wxclaw.Monitor(ctx, wxclaw.MonitorOptions{
		API:         api,
		AccountID:   accountID,
		SyncBufPath: syncBufPath,
		OnMessages: func(mCtx context.Context, messages []wxclaw.WeixinMessage) error {
			for _, msg := range messages {
				body := wxclaw.BodyFromItemList(msg.ItemList)
				fmt.Printf("\n📩 收到消息 | From: %s | ClientID: %s\n", msg.FromUserID, msg.ClientID)
				if msg.ContextToken != "" {
					wxclaw.SetContextToken(accountID, msg.FromUserID, msg.ContextToken)
				}
				fmt.Printf("   内容: %s\n", body)

				if msg.ContextToken != "" {
					conv := sender.Conversation(wxclaw.Target{
						ToUserID:     msg.FromUserID,
						ContextToken: msg.ContextToken,
					})

					// 1. 立即启动无延迟心跳输入状态
					fmt.Println("   💓 启动'正在输入'心跳保活 (Typing Keepalive)...")
					typing := conv.StartTypingKeepalive(mCtx)

					// 2. 模拟耗时处理 / 大模型思考 (2秒)
					time.Sleep(2 * time.Second)

					replyText := fmt.Sprintf("收到你的消息: %q (来自 wxbot Go SDK 自动回复)", body)
					if strings.TrimSpace(strings.ToLower(body)) == "ping" {
						replyText = "pong! (from wxbot Go SDK)"
					}

					// 3. 在消息发送过程中保持 Typing 状态活跃，直至新消息到达微信端自然冲掉
					replyID, err := conv.SendText(mCtx, replyText)
					if err != nil {
						// 异常路径：主动发送 Cancel 立即清除微信端状态
						typing.Cancel()
						fmt.Printf("   ❌ 回复失败: %v\n", err)
					} else {
						// 正常路径：停止后台心跳，微信端已被新消息无缝替换
						typing.Stop()
						fmt.Printf("   📤 回复成功 [ClientID: %s]\n", replyID)
					}
				}
			}
			return nil
		},
	})

	if err != nil && err != context.Canceled {
		log.Fatalf("❌ 监听异常终止: %v", err)
	}
	fmt.Println("👋 监听已退出。")
}

func runSend(to, contextToken, text, token, baseURL string) {
	if to == "" || contextToken == "" || text == "" {
		log.Fatal("❌ --to, --context-token 与 --text 均为必填项")
	}

	if token == "" {
		accounts, err := wxclaw.ListAccounts(".weixin-accounts")
		if err == nil && len(accounts) > 0 {
			token = accounts[0].BotToken
			if accounts[0].BaseURL != "" {
				baseURL = accounts[0].BaseURL
			}
		}
	}

	if token == "" {
		log.Fatal("❌ 未找到 Bot Token，请通过 --token 指定或先执行 `wxbot login`")
	}

	sender := wxclaw.NewSender(wxclaw.SenderOptions{
		BaseURL: baseURL,
		Token:   token,
		Timeout: 15 * time.Second,
	})

	conv := sender.Conversation(wxclaw.Target{
		ToUserID:     to,
		ContextToken: contextToken,
	})

	fmt.Printf("📤 正在向 %s 发送消息...\n", to)
	clientID, err := conv.SendText(context.Background(), text)
	if err != nil {
		log.Fatalf("❌ 发送失败: %v", err)
	}
	fmt.Printf("✅ 发送成功！ClientID: %s\n", clientID)
}

func runListAccounts(saveDir string) {
	accounts, err := wxclaw.ListAccounts(saveDir)
	if err != nil {
		log.Fatalf("❌ 读取账号列表失败: %v", err)
	}
	if len(accounts) == 0 {
		fmt.Printf("目录 %s 下没有保存的账号。\n", saveDir)
		return
	}

	fmt.Printf("📂 已保存账号 (%d 个):\n\n", len(accounts))
	for i, acc := range accounts {
		fmt.Printf("[%d] Account ID : %s\n", i+1, acc.AccountID)
		fmt.Printf("    User ID    : %s\n", acc.UserID)
		fmt.Printf("    Base URL   : %s\n", acc.BaseURL)
		fmt.Printf("    Saved At   : %s\n", acc.SavedAt)
		fmt.Printf("    Bot Token  : %s\n\n", maskToken(acc.BotToken))
	}
}

func maskToken(token string) string {
	if len(token) <= 8 {
		return "****"
	}
	return token[:4] + "..." + token[len(token)-4:]
}

func readLine() string {
	scanner := bufio.NewScanner(os.Stdin)
	if scanner.Scan() {
		return strings.TrimSpace(scanner.Text())
	}
	return ""
}
