package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qtopie/cosmos-plugin-sdk/pluginsdk"
	"github.com/qtopie/cosmos-plugin-sdk/starclient"
	wxclaw "github.com/qtopie/wxbot/pkg/wxclaw"
)

type mockILinkServer struct {
	server *httptest.Server

	mu              sync.Mutex
	sentMessages    []wxclaw.SendMessageRequest
	typingCalls     []wxclaw.SendTypingRequest
	uploadReqCount  int
	cdnUploadCount  int
	incomingQueue   []wxclaw.WeixinMessage
	qrPollCount     atomic.Int32
	qrBaseURLTarget string
}

func newMockILinkServer(t *testing.T) *mockILinkServer {
	t.Helper()
	m := &mockILinkServer{}
	mux := http.NewServeMux()

	mux.HandleFunc("/ilink/bot/get_bot_qrcode", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"qrcode":             "qr-ticket-raw-1",
			"qrcode_img_content": "https://weixin.qq.com/qr/test-1",
		})
	})

	mux.HandleFunc("/ilink/bot/get_qrcode_status", func(w http.ResponseWriter, r *http.Request) {
		n := m.qrPollCount.Add(1)
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "wait"})
			return
		}
		base := m.qrBaseURLTarget
		if base == "" {
			base = m.server.URL
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":        "confirmed",
			"bot_token":     "qr-bot-token-999",
			"ilink_bot_id":  "qr-bot-acc-1",
			"ilink_user_id": "wx-owner-888@im.wechat",
			"baseurl":       base,
		})
	})

	mux.HandleFunc("/ilink/bot/getupdates", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		msgs := m.incomingQueue
		m.incomingQueue = nil
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret":             0,
			"errcode":         0,
			"get_updates_buf": "buf-1",
			"msgs":            msgs,
		})
	})

	mux.HandleFunc("/ilink/bot/sendmessage", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Msg *wxclaw.WeixinMessage `json:"msg"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		m.mu.Lock()
		m.sentMessages = append(m.sentMessages, wxclaw.SendMessageRequest{Message: body.Msg})
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0})
	})

	mux.HandleFunc("/ilink/bot/getconfig", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret":           0,
			"typing_ticket": "typing-ticket-1",
		})
	})

	mux.HandleFunc("/ilink/bot/sendtyping", func(w http.ResponseWriter, r *http.Request) {
		var req wxclaw.SendTypingRequest
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)
		m.mu.Lock()
		m.typingCalls = append(m.typingCalls, req)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0})
	})

	mux.HandleFunc("/ilink/bot/getuploadurl", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.uploadReqCount++
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"upload_full_url": m.server.URL + "/cdn/upload",
		})
	})

	mux.HandleFunc("/cdn/upload", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		m.mu.Lock()
		m.cdnUploadCount++
		m.mu.Unlock()
		w.Header().Set("x-encrypted-param", "enc-param-abc")
		w.WriteHeader(http.StatusOK)
	})

	m.server = httptest.NewServer(mux)
	m.qrBaseURLTarget = m.server.URL
	t.Cleanup(m.server.Close)
	return m
}

func TestDirectHTTPClient_BypassesProxyEnv(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok-direct"))
	}))
	defer srv.Close()

	// Point HTTP_PROXY to an invalid dead address; direct client must ignore it.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	client := createDirectHTTPClient()
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("direct client should bypass HTTP_PROXY, got error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status %d", resp.StatusCode)
	}
}

func TestWxbotPlugin_Configure_Messaging_Media_And_Restart(t *testing.T) {
	mockSrv := newMockILinkServer(t)
	mockSrv.mu.Lock()
	mockSrv.incomingQueue = []wxclaw.WeixinMessage{
		{
			FromUserID:   "wx-user-1@im.wechat",
			MessageType:  wxclaw.MessageTypeUser,
			ContextToken: "ctx-tok-1",
			ItemList: []wxclaw.MessageItem{
				{
					Type:     wxclaw.MessageItemTypeText,
					TextItem: &wxclaw.TextItem{Text: "hello wxbot"},
				},
			},
		},
	}
	mockSrv.mu.Unlock()

	stateDir := t.TempDir()
	mockClient := starclient.NewMockClient()

	p := newWxbotPlugin(mockClient)
	p.stateDir = stateDir
	defer func() { _ = p.Destroy(context.Background()) }()

	if err := pluginsdk.ProvisionWithConfig(p, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("Provision failed: %v", err)
	}

	// 1. Initial unconfigured status
	raw, err := p.Invoke(context.Background(), actionGetConfigStatus, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("get_config_status failed: %v", err)
	}
	var status configStatusResp
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if status.Configured || status.SessionRunning {
		t.Fatalf("expected unconfigured status initially, got %+v", status)
	}

	// 2. Configure plugin via RPC (simulating domour-id roaming credentials sync)
	cfgPayload, _ := json.Marshal(configureReq{
		Token:               "tok-secret-123456",
		AccountID:           "bot-acc-1",
		BaseURL:             mockSrv.server.URL,
		OwnerID:             "wx-user-1@im.wechat",
		DefaultNotifyUserID: "wx-user-1@im.wechat",
	})
	raw, err = p.Invoke(context.Background(), actionConfigure, cfgPayload)
	if err != nil {
		t.Fatalf("configure failed: %v", err)
	}
	var cfgResp configureResp
	if err := json.Unmarshal(raw, &cfgResp); err != nil {
		t.Fatalf("unmarshal configureResp: %v", err)
	}
	if !cfgResp.OK || !cfgResp.Status.Configured || !cfgResp.Status.SessionRunning {
		t.Fatalf("expected configured & running after configure, got %+v", cfgResp)
	}
	if cfgResp.Status.TokenMasked != "tok-...3456" {
		t.Fatalf("unexpected token mask: %q", cfgResp.Status.TokenMasked)
	}

	// 3. Wait for pollLoop to receive incoming message and publish messaging.incoming
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(mockClient.GetPublishedEvents(starclient.DefaultPubSub, topicMessageIn)) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	events := mockClient.GetPublishedEvents(starclient.DefaultPubSub, topicMessageIn)
	if len(events) != 1 {
		t.Fatalf("expected 1 incoming event, got %d", len(events))
	}
	var inc IncomingMessage
	switch ev := events[0].(type) {
	case IncomingMessage:
		inc = ev
	case []byte:
		if err := json.Unmarshal(ev, &inc); err != nil {
			t.Fatalf("unmarshal incoming event: %v", err)
		}
	default:
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("marshal event %T: %v", ev, err)
		}
		if err := json.Unmarshal(b, &inc); err != nil {
			t.Fatalf("unmarshal incoming event: %v", err)
		}
	}
	if inc.Provider != "wechat" || inc.PluginID != pluginID || inc.SupportsStreamEdit || !inc.IsOwner || inc.Text != "hello wxbot" {
		t.Fatalf("unexpected incoming event: %+v", inc)
	}

	// Verify context_tokens.json was persisted on disk
	tokBytes, err := os.ReadFile(filepath.Join(stateDir, "context_tokens.json"))
	if err != nil || !strings.Contains(string(tokBytes), "ctx-tok-1") {
		t.Fatalf("expected persisted context token in %s, err=%v content=%s", stateDir, err, string(tokBytes))
	}

	// 4. send_action & edit_message & send_message (with image attachment CDN upload)
	if _, err := p.Invoke(context.Background(), actionSendAction, json.RawMessage(`{"target":"wx-user-1@im.wechat","action":"typing"}`)); err != nil {
		t.Fatalf("send_action failed: %v", err)
	}
	if _, err := p.Invoke(context.Background(), actionEditMessage, json.RawMessage(`{"target":"wx-user-1@im.wechat","message_id":"1","text":"noop"}`)); err != nil {
		t.Fatalf("edit_message failed: %v", err)
	}

	imgPath := filepath.Join(t.TempDir(), "diagram.png")
	if err := os.WriteFile(imgPath, []byte("fake-png-bytes"), 0o600); err != nil {
		t.Fatalf("write temp image: %v", err)
	}
	sendPayload, _ := json.Marshal(sendMessageReq{
		Target: "wx-user-1@im.wechat",
		Text:   "Here is your diagram",
		Attachments: []Attachment{
			{Type: "image", FilePath: imgPath, FileName: "diagram.png"},
		},
	})
	sendRaw, err := p.Invoke(context.Background(), actionSendMessage, sendPayload)
	if err != nil {
		t.Fatalf("send_message with attachment failed: %v", err)
	}
	var sendResp sendMessageResp
	if err := json.Unmarshal(sendRaw, &sendResp); err != nil {
		t.Fatalf("unmarshal send_message resp: %v", err)
	}
	if sendResp.MessageID == "" || len(sendResp.Attachments) != 1 || !strings.HasSuffix(sendResp.Attachments[0].URL, "?enc-param-abc") {
		t.Fatalf("expected backfilled CDN URL in send_message resp, got %+v", sendResp)
	}

	// 5. send_notify
	notifyRaw, err := p.Invoke(context.Background(), actionSendNotify, json.RawMessage(`{"title":"Alert","body":"CPU normal"}`))
	if err != nil {
		t.Fatalf("send_notify failed: %v", err)
	}
	var nResp notifyResp
	if err := json.Unmarshal(notifyRaw, &nResp); err != nil || nResp.Status != "delivered" {
		t.Fatalf("expected delivered notify resp, got %s (err=%v)", string(notifyRaw), err)
	}

	mockSrv.mu.Lock()
	if mockSrv.uploadReqCount != 1 || mockSrv.cdnUploadCount != 1 || len(mockSrv.typingCalls) != 1 || len(mockSrv.sentMessages) < 3 {
		t.Fatalf("unexpected server call counts: upload=%d cdn=%d typing=%d sent=%d",
			mockSrv.uploadReqCount, mockSrv.cdnUploadCount, len(mockSrv.typingCalls), len(mockSrv.sentMessages))
	}
	mockSrv.mu.Unlock()

	// 6. Restart plugin -> auto-loads persisted config.json and context_tokens.json
	_ = p.Destroy(context.Background())
	p2 := newWxbotPlugin(starclient.NewMockClient())
	p2.stateDir = stateDir
	defer func() { _ = p2.Destroy(context.Background()) }()
	if err := pluginsdk.ProvisionWithConfig(p2, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("restart Provision failed: %v", err)
	}
	if _, err := p2.Invoke(context.Background(), actionSendNotify, json.RawMessage(`{"title":"Restarted","body":"Context token survived!"}`)); err != nil {
		t.Fatalf("send_notify after restart failed (context token should have persisted): %v", err)
	}

	// 7. Unbind via configure enabled=false
	unbindRaw, err := p2.Invoke(context.Background(), actionConfigure, json.RawMessage(`{"enabled":false}`))
	if err != nil {
		t.Fatalf("unbind configure failed: %v", err)
	}
	var unbindResp configureResp
	if err := json.Unmarshal(unbindRaw, &unbindResp); err != nil {
		t.Fatalf("unmarshal unbind resp: %v", err)
	}
	if unbindResp.Status.Configured || unbindResp.Status.SessionRunning {
		t.Fatalf("expected unbound status after enabled=false, got %+v", unbindResp.Status)
	}
}

func TestWxbotPlugin_StandaloneQRLogin(t *testing.T) {
	mockSrv := newMockILinkServer(t)
	stateDir := t.TempDir()

	p := newWxbotPlugin(starclient.NewMockClient())
	p.stateDir = stateDir
	defer func() { _ = p.Destroy(context.Background()) }()

	if err := pluginsdk.ProvisionWithConfig(p, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("Provision failed: %v", err)
	}

	startPayload, _ := json.Marshal(startQRLoginReq{BaseURL: mockSrv.server.URL})
	raw, err := p.Invoke(context.Background(), actionStartQRLogin, startPayload)
	if err != nil {
		t.Fatalf("start_qr_login failed: %v", err)
	}
	var startResp startQRLoginResp
	if err := json.Unmarshal(raw, &startResp); err != nil {
		t.Fatalf("unmarshal start_qr_login: %v", err)
	}
	if startResp.Ticket == "" || !strings.HasPrefix(startResp.QRCodeDataURL, "data:image/png;base64,") {
		t.Fatalf("unexpected start_qr_login response: %+v", startResp)
	}

	var pollResp pollQRLoginResp
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		pollRaw, err := p.Invoke(context.Background(), actionPollQRLogin, json.RawMessage(`{"ticket":"`+startResp.Ticket+`"}`))
		if err != nil {
			t.Fatalf("poll_qr_login failed: %v", err)
		}
		if err := json.Unmarshal(pollRaw, &pollResp); err != nil {
			t.Fatalf("unmarshal poll_qr_login: %v", err)
		}
		if pollResp.Status == "confirmed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if pollResp.Status != "confirmed" || pollResp.AccountID != "qr-bot-acc-1" {
		t.Fatalf("expected confirmed QR login, got %+v", pollResp)
	}

	// Verify session auto-started and config persisted
	statusRaw, err := p.Invoke(context.Background(), actionGetConfigStatus, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("get_config_status failed: %v", err)
	}
	var st configStatusResp
	_ = json.Unmarshal(statusRaw, &st)
	if !st.Configured || !st.SessionRunning || st.OwnerID != "wx-owner-888@im.wechat" {
		t.Fatalf("expected active session & owner auto-bound after QR login, got %+v", st)
	}
}

func TestWxbotPlugin_DebouncedMediaAck(t *testing.T) {
	mockSrv := newMockILinkServer(t)
	httpClient := createDirectHTTPClient()
	apiClient := wxclaw.NewAPIClient(wxclaw.APIOptions{
		BaseURL:    mockSrv.server.URL,
		Token:      "tok-media",
		AccountID:  "acc-media",
		HTTPClient: httpClient,
	})
	sender := wxclaw.NewSender(wxclaw.SenderOptions{
		API:        apiClient,
		BaseURL:    mockSrv.server.URL,
		Token:      "tok-media",
		AccountID:  "acc-media",
		HTTPClient: httpClient,
	})
	sess := &botSession{
		cfg:         Config{Token: "tok-media", AccountID: "acc-media", BaseURL: mockSrv.server.URL},
		client:      apiClient,
		sender:      sender,
		httpClient:  httpClient,
		mediaAccum:  make(map[string]mediaCount),
		mediaTimers: make(map[string]*time.Timer),
		mediaTokens: make(map[string]string),
	}

	sess.feedMedia("u1@im.wechat", "ctx-media", "image")
	sess.feedMedia("u1@im.wechat", "ctx-media", "image")
	sess.feedMedia("u1@im.wechat", "ctx-media", "file")
	sess.flushMediaAck("u1@im.wechat")

	mockSrv.mu.Lock()
	defer mockSrv.mu.Unlock()
	if len(mockSrv.sentMessages) != 1 {
		t.Fatalf("expected 1 debounced ack message, got %d", len(mockSrv.sentMessages))
	}
	gotText := mockSrv.sentMessages[0].Message.ItemList[0].TextItem.Text
	if gotText != "已收到 2 张图片、1 个文件" {
		t.Fatalf("unexpected debounced ack text: %q", gotText)
	}
}

func TestWxbotPlugin_DistributedLockSingleActiveAndFailover(t *testing.T) {
	mockSrv := newMockILinkServer(t)
	sharedClient := starclient.NewMockClient()

	makePlugin := func(owner string) *wxbotPlugin {
		dir := t.TempDir()
		p := newWxbotPlugin(sharedClient)
		p.stateDir = dir
		p.configPath = filepath.Join(dir, "config.json")
		p.lockOwner = owner
		p.lockTTL = 400 * time.Millisecond
		p.lockRenew = 100 * time.Millisecond
		p.lockRetry = 50 * time.Millisecond
		return p
	}

	rawCfg, _ := json.Marshal(Config{
		Token:     "tok-ha",
		AccountID: "acc-ha@im.bot",
		BaseURL:   mockSrv.server.URL,
	})

	p1 := makePlugin("node-1")
	p2 := makePlugin("node-2")

	if err := pluginsdk.ProvisionWithConfig(p1, rawCfg); err != nil {
		t.Fatalf("p1.Provision: %v", err)
	}
	defer func() { _ = p1.Destroy(context.Background()) }()

	// Wait until p1 holds the distributed lock.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		raw, _ := p1.Invoke(context.Background(), actionGetConfigStatus, json.RawMessage(`{}`))
		var st configStatusResp
		_ = json.Unmarshal(raw, &st)
		if st.LockHeld {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	raw1, _ := p1.Invoke(context.Background(), actionGetConfigStatus, json.RawMessage(`{}`))
	var st1 configStatusResp
	_ = json.Unmarshal(raw1, &st1)
	if !st1.LockHeld || st1.LockResourceID != "wxbot:acc-ha@im.bot" {
		t.Fatalf("expected p1 to hold lock, got %+v", st1)
	}

	// Start p2 with identical credentials; it must remain in standby while p1 is active.
	if err := pluginsdk.ProvisionWithConfig(p2, rawCfg); err != nil {
		t.Fatalf("p2.Provision: %v", err)
	}
	defer func() { _ = p2.Destroy(context.Background()) }()

	time.Sleep(250 * time.Millisecond)
	raw2, _ := p2.Invoke(context.Background(), actionGetConfigStatus, json.RawMessage(`{}`))
	var st2 configStatusResp
	_ = json.Unmarshal(raw2, &st2)
	if st2.LockHeld {
		t.Fatalf("expected p2 to stand by while p1 holds lock, got %+v", st2)
	}

	// Stop p1; p2 must acquire the lock and take over.
	if err := p1.Destroy(context.Background()); err != nil {
		t.Fatalf("p1.Destroy: %v", err)
	}

	deadline = time.Now().Add(2 * time.Second)
	var st2After configStatusResp
	for time.Now().Before(deadline) {
		raw, _ := p2.Invoke(context.Background(), actionGetConfigStatus, json.RawMessage(`{}`))
		_ = json.Unmarshal(raw, &st2After)
		if st2After.LockHeld {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !st2After.LockHeld {
		t.Fatalf("expected p2 to take over lock after p1 stopped, got %+v", st2After)
	}
}
