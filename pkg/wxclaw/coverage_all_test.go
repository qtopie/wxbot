package wxclaw

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBuildClientVersionVariations(t *testing.T) {
	t.Parallel()

	cases := []struct {
		ver      string
		expected uint32
	}{
		{"1.0.0", 0x00010000},
		{"2.4.5", 0x00020405},
		{"1", 0x00010000},
		{"1.2", 0x00010200},
		{"invalid.version.number", 0},
		{"", 0},
	}

	for _, tc := range cases {
		actual := buildClientVersion(tc.ver)
		if actual != tc.expected {
			t.Errorf("buildClientVersion(%q) = %d (0x%X), expected %d (0x%X)", tc.ver, actual, actual, tc.expected, tc.expected)
		}
	}
}

func TestClassifyNetworkErrorDeep(t *testing.T) {
	t.Parallel()

	// DNS Error
	dnsErr := &net.DNSError{Err: "no such host", Name: "example.com"}
	if res := ClassifyNetworkError(dnsErr); res != NetworkErrorDNS {
		t.Errorf("expected dns, got %s", res)
	}

	// TCP OpError with ECONNREFUSED
	opErr := &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
	}
	if res := ClassifyNetworkError(opErr); res != NetworkErrorTCP {
		t.Errorf("expected tcp, got %s", res)
	}

	// TCP OpError with ECONNRESET
	resetErr := &net.OpError{
		Op:  "read",
		Net: "tcp",
		Err: &os.SyscallError{Syscall: "read", Err: syscall.ECONNRESET},
	}
	if res := ClassifyNetworkError(resetErr); res != NetworkErrorTCP {
		t.Errorf("expected tcp, got %s", res)
	}

	// URL Error wrapper
	urlErr := &url.Error{
		Op:  "Get",
		URL: "http://example.com",
		Err: dnsErr,
	}
	if res := ClassifyNetworkError(urlErr); res != NetworkErrorDNS {
		t.Errorf("expected dns, got %s", res)
	}

	// TLS Cert Error
	certErr := &tls.CertificateVerificationError{}
	if res := ClassifyNetworkError(certErr); res != NetworkErrorTLS {
		t.Errorf("expected tls, got %s", res)
	}
}

func TestNotifyStartAndStopErrorBranches(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/msg/notifystart":
			json.NewEncoder(w).Encode(NotifyStartResponse{Ret: -1, ErrMsg: "start fail"})
		case "/ilink/bot/msg/notifystop":
			json.NewEncoder(w).Encode(NotifyStopResponse{Ret: -2, ErrMsg: "stop fail"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	api := NewAPIClient(APIOptions{
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})

	ctx := context.Background()
	if err := api.NotifyStart(ctx, time.Second); err == nil || !strings.Contains(err.Error(), "start fail") {
		t.Errorf("expected notifyStart failure, got: %v", err)
	}

	if err := api.NotifyStop(ctx, time.Second); err == nil || !strings.Contains(err.Error(), "stop fail") {
		t.Errorf("expected notifyStop failure, got: %v", err)
	}
}

func TestSendTypingErrorBranch(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(SendTypingResponse{Ret: -1, ErrMsg: "typing failed"})
	}))
	defer server.Close()

	api := NewAPIClient(APIOptions{
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})

	err := api.SendTyping(context.Background(), SendTypingRequest{
		ILinkUserID:  "u1",
		TypingTicket: "ticket",
		Status:       TypingStatusTyping,
	}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "typing failed") {
		t.Errorf("expected sendTyping failure, got: %v", err)
	}
}

func TestDownloadPlainCDNBufferDirect(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("plain cdn content"))
	}))
	defer server.Close()

	data, err := DownloadPlainCDNBuffer(context.Background(), server.Client(), "query_param", server.URL)
	if err != nil {
		t.Fatalf("DownloadPlainCDNBuffer failed: %v", err)
	}
	if string(data) != "plain cdn content" {
		t.Errorf("unexpected content: %s", string(data))
	}
}

func TestWaitLoginNeedVerifyCodeAndBlocked(t *testing.T) {
	t.Parallel()

	pollCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/get_bot_qrcode":
			json.NewEncoder(w).Encode(qrCodeResponse{
				QRCode:       "qr-data",
				QRCodeImgRaw: "http://example.com/qr.png",
			})
		case "/ilink/bot/get_qrcode_status":
			pollCount++
			switch pollCount {
			case 1:
				json.NewEncoder(w).Encode(qrStatusResponse{Status: "need_verifycode"})
			case 2:
				// verify code accepted -> scaned
				json.NewEncoder(w).Encode(qrStatusResponse{Status: "scaned"})
			case 3:
				json.NewEncoder(w).Encode(qrStatusResponse{
					Status:    "confirmed",
					AccountID: "bot-123",
					BotToken:  "token-456",
					UserID:    "user-789",
				})
			}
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

	session, err := client.StartLogin(context.Background(), "test")
	if err != nil {
		t.Fatalf("StartLogin failed: %v", err)
	}

	inputBuf := strings.NewReader("123456\n")
	account, err := client.WaitLogin(context.Background(), session, WaitOptions{
		Timeout: time.Second,
		Input:   inputBuf,
	})
	if err != nil {
		t.Fatalf("WaitLogin failed: %v", err)
	}
	if account.AccountID != "bot-123" {
		t.Errorf("expected bot-123, got %s", account.AccountID)
	}
}

func TestWaitLoginVerifyCodeBlockedAndRefresh(t *testing.T) {
	t.Parallel()

	pollCount := 0
	qrFetchCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/get_bot_qrcode":
			qrFetchCount++
			json.NewEncoder(w).Encode(qrCodeResponse{
				QRCode:       "qr-data-new",
				QRCodeImgRaw: "http://example.com/qr2.png",
			})
		case "/ilink/bot/get_qrcode_status":
			pollCount++
			if pollCount == 1 {
				json.NewEncoder(w).Encode(qrStatusResponse{Status: "verify_code_blocked"})
			} else {
				json.NewEncoder(w).Encode(qrStatusResponse{
					Status:    "confirmed",
					AccountID: "bot-refreshed",
					BotToken:  "token-refreshed",
				})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient(Options{
		BaseURL:      server.URL,
		HTTPClient:   server.Client(),
		PollInterval: 10 * time.Millisecond,
		MaxQRRefresh: 3,
	})

	session := &LoginSession{
		SessionKey:     "s1",
		QRCode:         "qr-initial",
		StartedAt:      time.Now(),
		CurrentBaseURL: server.URL,
	}

	account, err := client.WaitLogin(context.Background(), session, WaitOptions{
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("WaitLogin failed: %v", err)
	}
	if account.AccountID != "bot-refreshed" {
		t.Errorf("expected bot-refreshed, got %s", account.AccountID)
	}
	if qrFetchCount == 0 {
		t.Errorf("expected QR to be refreshed on verify_code_blocked")
	}
}

func TestWaitLoginScanedButRedirect(t *testing.T) {
	t.Parallel()

	pollCount := 0
	redirectServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(qrStatusResponse{
			Status:    "confirmed",
			AccountID: "bot-redirected",
			BotToken:  "token-redirected",
		})
	}))
	defer redirectServer.Close()

	mainServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pollCount++
		host := strings.TrimPrefix(redirectServer.URL, "https://")
		json.NewEncoder(w).Encode(qrStatusResponse{
			Status:       "scaned_but_redirect",
			RedirectHost: host,
		})
	}))
	defer mainServer.Close()

	client := NewClient(Options{
		BaseURL:      mainServer.URL,
		HTTPClient:   redirectServer.Client(),
		PollInterval: 10 * time.Millisecond,
	})

	session := &LoginSession{
		SessionKey:     "s-redir",
		QRCode:         "qr-redir",
		StartedAt:      time.Now(),
		CurrentBaseURL: mainServer.URL,
	}

	account, err := client.WaitLogin(context.Background(), session, WaitOptions{
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("WaitLogin failed: %v", err)
	}
	if account.AccountID != "bot-redirected" {
		t.Errorf("expected bot-redirected, got %s", account.AccountID)
	}
}

func TestAllTypesAndStructsMarshalling(t *testing.T) {
	t.Parallel()

	req := GetUploadURLRequest{
		FileKey:         "key1",
		MediaType:       UploadMediaTypeImage,
		ToUserID:        "user@im.wechat",
		RawSize:         1024,
		RawFileMD5:      "md5md5",
		FileSize:        1040,
		ThumbRawSize:    200,
		ThumbRawFileMD5: "thumbmd5",
		ThumbFileSize:   208,
		NoNeedThumb:     false,
		AESKey:          "aeskey",
	}

	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	var decodedReq GetUploadURLRequest
	if err := json.Unmarshal(data, &decodedReq); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if decodedReq.FileKey != "key1" || decodedReq.MediaType != UploadMediaTypeImage {
		t.Errorf("unexpected decoded request: %#v", decodedReq)
	}

	resp := GetUploadURLResponse{
		UploadParam:      "param",
		ThumbUploadParam: "thumb_param",
		UploadFullURL:    "https://upload.cdn.com/upload",
	}
	data, _ = json.Marshal(resp)
	var decodedResp GetUploadURLResponse
	json.Unmarshal(data, &decodedResp)
	if decodedResp.UploadFullURL != "https://upload.cdn.com/upload" {
		t.Errorf("unexpected upload_full_url: %s", decodedResp.UploadFullURL)
	}
}

func TestStorageSaveDirAccountPersistence(t *testing.T) {
	t.Parallel()

	tmpDir, err := os.MkdirTemp("", "wxbot-test-storage-*")
	if err != nil {
		t.Fatalf("temp dir error: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	acc := &Account{
		AccountID: "test-acc-1@im.bot",
		BotToken:  "test-token-1234",
		BaseURL:   "https://ilinkai.weixin.qq.com",
		UserID:    "user-1@im.wechat",
	}

	path, err := SaveAccount(tmpDir, acc)
	if err != nil {
		t.Fatalf("SaveAccount failed: %v", err)
	}
	if !strings.HasPrefix(path, tmpDir) {
		t.Errorf("unexpected path: %s", path)
	}

	loaded, err := LoadAccount(tmpDir, acc.AccountID)
	if err != nil {
		t.Fatalf("LoadAccount failed: %v", err)
	}
	if loaded.AccountID != acc.AccountID || loaded.BotToken != acc.BotToken {
		t.Errorf("unexpected loaded account: %#v", loaded)
	}

	accounts, err := ListAccounts(tmpDir)
	if err != nil {
		t.Fatalf("ListAccounts failed: %v", err)
	}
	if len(accounts) != 1 || accounts[0].AccountID != acc.AccountID {
		t.Errorf("unexpected listed accounts: %#v", accounts)
	}
}

func TestConversationSendTyping(t *testing.T) {
	t.Parallel()

	typingReceived := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getconfig":
			json.NewEncoder(w).Encode(GetConfigResponse{
				Ret:          0,
				TypingTicket: "ticket-1234",
			})
		case "/ilink/bot/sendtyping":
			typingReceived = true
			json.NewEncoder(w).Encode(SendTypingResponse{Ret: 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	api := NewAPIClient(APIOptions{
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	sender := NewSender(SenderOptions{
		API: api,
	})

	conv := sender.Conversation(Target{
		ToUserID:     "user1@im.wechat",
		ContextToken: "ctx1",
	})

	if err := conv.SendTyping(context.Background(), TypingStatusTyping); err != nil {
		t.Fatalf("SendTyping failed: %v", err)
	}
	if !typingReceived {
		t.Errorf("expected sendtyping to be called")
	}

	// invalid target validation
	invalidConv := sender.Conversation(Target{})
	if err := invalidConv.SendTyping(context.Background(), TypingStatusTyping); err == nil {
		t.Errorf("expected validation error for empty target")
	}
}

func TestConversationStartTypingKeepalive(t *testing.T) {
	t.Parallel()

	typingCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getconfig":
			json.NewEncoder(w).Encode(GetConfigResponse{
				Ret:          0,
				TypingTicket: "ticket-keepalive",
			})
		case "/ilink/bot/sendtyping":
			typingCalls++
			json.NewEncoder(w).Encode(SendTypingResponse{Ret: 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	api := NewAPIClient(APIOptions{
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	sender := NewSender(SenderOptions{
		API: api,
	})

	conv := sender.Conversation(Target{
		ToUserID:     "user2@im.wechat",
		ContextToken: "ctx2",
	})

	// Start with 50ms interval for quick test
	guard := conv.StartTypingKeepalive(context.Background(), 50*time.Millisecond)
	time.Sleep(120 * time.Millisecond)
	guard.Stop()

	// Stop idempotent check
	guard.Stop()

	if typingCalls < 2 {
		t.Errorf("expected multiple typing calls from keepalive, got %d", typingCalls)
	}

	// Test Cancel explicitly sends TypingStatusCancel
	guardCancel := conv.StartTypingKeepalive(context.Background(), 100*time.Millisecond)
	guardCancel.Cancel()
	guardCancel.Cancel() // idempotent
}
