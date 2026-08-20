package wxclaw

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSanitizeBotAgent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		input    string
		expected string
	}{
		{"", DefaultBotAgent},
		{"   ", DefaultBotAgent},
		{"MyApp/1.0.0", "MyApp/1.0.0"},
		{"MyApp/1.0.0 (Linux x86_64) Bot/2.0", "MyApp/1.0.0 (Linux x86_64) Bot/2.0"},
		{"Invalid Product Format", DefaultBotAgent},
		{"Valid/1.0 (some comment) InvalidToken Another/2.0", "Valid/1.0 (some comment) Another/2.0"},
		{strings.Repeat("A/1 ", 100), DefaultBotAgent}, // exceeds 256 bytes
	}

	for _, tc := range cases {
		actual := SanitizeBotAgent(tc.input)
		if actual != tc.expected {
			t.Errorf("SanitizeBotAgent(%q) = %q, expected %q", tc.input, actual, tc.expected)
		}
	}
}

func TestClassifyNetworkError(t *testing.T) {
	t.Parallel()

	if res := ClassifyNetworkError(nil); res != "" {
		t.Errorf("expected empty for nil, got %s", res)
	}

	if res := ClassifyNetworkError(context.DeadlineExceeded); res != NetworkErrorTimeout {
		t.Errorf("expected timeout, got %s", res)
	}

	if res := ClassifyNetworkError(errors.New("dial tcp: lookup example.com: no such host")); res != NetworkErrorDNS {
		t.Errorf("expected dns, got %s", res)
	}

	if res := ClassifyNetworkError(errors.New("read: connection reset by peer")); res != NetworkErrorTCP {
		t.Errorf("expected tcp, got %s", res)
	}

	if res := ClassifyNetworkError(errors.New("tls: certificate has expired")); res != NetworkErrorTLS {
		t.Errorf("expected tls, got %s", res)
	}

	if res := ClassifyNetworkError(errors.New("something totally unknown")); res != NetworkErrorUnknown {
		t.Errorf("expected unknown, got %s", res)
	}
}

func TestLifecycleNotificationsAndErrorCheck(t *testing.T) {
	t.Parallel()

	startCalled := false
	stopCalled := false
	sendChecked := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/msg/notifystart":
			startCalled = true
			json.NewEncoder(w).Encode(NotifyStartResponse{Ret: 0})
		case "/ilink/bot/msg/notifystop":
			stopCalled = true
			json.NewEncoder(w).Encode(NotifyStopResponse{Ret: 0})
		case "/ilink/bot/sendmessage":
			sendChecked = true
			json.NewEncoder(w).Encode(SendMessageResponse{Ret: -1, ErrMsg: "rate limit exceeded"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	api := NewAPIClient(APIOptions{
		BaseURL:    server.URL,
		Token:      "test-token",
		HTTPClient: server.Client(),
		BotAgent:   "MyBot/1.0",
		AppID:      "test-app",
	})

	ctx := context.Background()
	if err := api.NotifyStart(ctx, time.Second); err != nil {
		t.Fatalf("unexpected notifyStart error: %v", err)
	}
	if !startCalled {
		t.Fatalf("expected notifystart endpoint to be called")
	}

	if err := api.NotifyStop(ctx, time.Second); err != nil {
		t.Fatalf("unexpected notifyStop error: %v", err)
	}
	if !stopCalled {
		t.Fatalf("expected notifystop endpoint to be called")
	}

	err := api.SendMessage(ctx, SendMessageRequest{
		Message: &WeixinMessage{ToUserID: "user1", ClientID: "c1"},
	}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Fatalf("expected SendMessage to fail with server error, got: %v", err)
	}
	if !sendChecked {
		t.Fatalf("expected sendmessage endpoint to be called")
	}
}

func TestToolCallMessageItems(t *testing.T) {
	t.Parallel()

	msg := WeixinMessage{
		RunID: "run-12345",
		ItemList: []MessageItem{
			{
				Type: MessageItemTypeToolCallStart,
				ToolCallStartItem: &ToolCallStartItem{
					ToolName:   "search_weather",
					ToolCallID: "call_abc",
				},
			},
			{
				Type: MessageItemTypeToolCallResult,
				ToolCallResultItem: &ToolCallResultItem{
					ToolName:   "search_weather",
					ToolCallID: "call_abc",
					Status:     "success",
				},
			},
		},
	}

	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	var decoded WeixinMessage
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}

	if decoded.RunID != "run-12345" {
		t.Errorf("expected run_id run-12345, got %s", decoded.RunID)
	}
	if len(decoded.ItemList) != 2 {
		t.Fatalf("expected 2 items, got %d", len(decoded.ItemList))
	}
	if decoded.ItemList[0].Type != MessageItemTypeToolCallStart || decoded.ItemList[0].ToolCallStartItem.ToolName != "search_weather" {
		t.Errorf("unexpected item 0: %#v", decoded.ItemList[0])
	}
	if decoded.ItemList[1].Type != MessageItemTypeToolCallResult || decoded.ItemList[1].ToolCallResultItem.Status != "success" {
		t.Errorf("unexpected item 1: %#v", decoded.ItemList[1])
	}
}

func TestQRLoginBindedRedirect(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/get_bot_qrcode":
			json.NewEncoder(w).Encode(qrCodeResponse{
				QRCode:       "qr-data",
				QRCodeImgRaw: "http://example.com/qr.png",
			})
		case "/ilink/bot/get_qrcode_status":
			json.NewEncoder(w).Encode(qrStatusResponse{
				Status: "binded_redirect",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient(Options{
		BaseURL:      server.URL,
		HTTPClient:   server.Client(),
		PollInterval: 10 * time.Millisecond,
	})

	session, err := client.StartLogin(context.Background(), "hint", []string{"token-1", "token-2"})
	if err != nil {
		t.Fatalf("StartLogin failed: %v", err)
	}

	account, err := client.WaitLogin(context.Background(), session, WaitOptions{
		Timeout: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("WaitLogin failed: %v", err)
	}

	if !account.AlreadyConnected {
		t.Errorf("expected AlreadyConnected to be true")
	}
}
