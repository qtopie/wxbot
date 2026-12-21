package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/qtopie/cosmos-plugin-sdk/starclient"
	wxclaw "github.com/qtopie/wxbot/pkg/wxclaw"
)

const (
	defaultBaseURL     = wxclaw.DefaultBaseURL
	pollTimeout        = 35 * time.Second
	mediaAckDebounce   = 3 * time.Second
	defaultHTTPTimeout = 30 * time.Second
	defaultLockTTL     = 45 * time.Second
	defaultLockRenew   = 15 * time.Second
	defaultLockRetry   = 10 * time.Second
)

// Config configures the WeChat (iLink) bot plugin.
type Config struct {
	Token               string `json:"token,omitempty"`
	AccountID           string `json:"account_id,omitempty"`
	BaseURL             string `json:"base_url,omitempty"`
	OwnerID             string `json:"owner_id,omitempty"`
	DefaultNotifyUserID string `json:"default_notify_user_id,omitempty"`
}

// Attachment represents a media attachment exchanged with Cosmos-Star chat/notify.
type Attachment struct {
	Type     string `json:"type,omitempty"`
	FilePath string `json:"file_path,omitempty"`
	FileName string `json:"file_name,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
	URL      string `json:"url,omitempty"`
	FileSize int64  `json:"file_size,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	Data     []byte `json:"data,omitempty"`
}

// IncomingMessage is published to StarClient Events ("messaging.incoming")
// and streamed via "messaging_stream".
type IncomingMessage struct {
	Provider           string       `json:"provider"`
	PluginID           string       `json:"plugin_id"`
	ChatID             string       `json:"chat_id"`
	From               string       `json:"from"`
	Text               string       `json:"text"`
	IsOwner            bool         `json:"is_owner"`
	SupportsStreamEdit bool         `json:"supports_stream_edit"`
	Attachments        []Attachment `json:"attachments,omitempty"`
}

// createDirectHTTPClient returns an HTTP client explicitly isolated from
// HTTP_PROXY/HTTPS_PROXY so WeChat iLink long-polling and CDN transfers bypass proxies.
func createDirectHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}
}

// contextTokenStore persists per-user WeChat context tokens to disk so passive
// replies and proactive notifications survive plugin restarts.
type contextTokenStore struct {
	path string

	mu     sync.RWMutex
	tokens map[string]string
}

func newContextTokenStore(path string) *contextTokenStore {
	s := &contextTokenStore{
		path:   path,
		tokens: make(map[string]string),
	}
	s.load()
	return s
}

func (s *contextTokenStore) load() {
	if s.path == "" {
		return
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		return
	}
	s.mu.Lock()
	for k, v := range m {
		if v != "" {
			s.tokens[k] = v
		}
	}
	s.mu.Unlock()
}

func (s *contextTokenStore) Set(accountID, userID, token string) {
	if userID == "" || token == "" {
		return
	}
	key := accountID + ":" + userID
	s.mu.Lock()
	if s.tokens[key] == token {
		s.mu.Unlock()
		return
	}
	s.tokens[key] = token
	snapshot := make(map[string]string, len(s.tokens))
	for k, v := range s.tokens {
		snapshot[k] = v
	}
	s.mu.Unlock()

	if s.path != "" {
		if err := writeJSONFileAtomic(s.path, snapshot, 0o600); err != nil {
			slog.Warn("wxbot: failed to persist context tokens", "path", s.path, "error", err)
		}
	}
}

func (s *contextTokenStore) Get(accountID, userID string) string {
	if userID == "" {
		return ""
	}
	s.mu.RLock()
	tok := s.tokens[accountID+":"+userID]
	s.mu.RUnlock()
	if tok != "" {
		return tok
	}
	return wxclaw.GetContextToken(accountID, userID)
}

type mediaCount struct {
	images int
	files  int
	videos int
}

type botSession struct {
	cfg        Config
	client     *wxclaw.APIClient
	sender     *wxclaw.Sender
	httpClient *http.Client
	tokenStore *contextTokenStore
	cancel     context.CancelFunc
	wg         sync.WaitGroup

	lockClient starclient.LockStore
	lockOwner  string
	lockTTL    time.Duration
	lockRenew  time.Duration
	lockRetry  time.Duration
	lockHeld   atomic.Bool

	mu             sync.Mutex
	onMsg          func(IncomingMessage)
	streams        map[chan IncomingMessage]struct{}
	getUpdatesBuf  string
	lastSeenUserID string

	mediaDebounceMu sync.Mutex
	mediaAccum      map[string]mediaCount
	mediaTimers     map[string]*time.Timer
	mediaTokens     map[string]string

	lastPollUnix atomic.Int64
}

type sessionOptions struct {
	lockClient starclient.LockStore
	lockOwner  string
	lockTTL    time.Duration
	lockRenew  time.Duration
	lockRetry  time.Duration
	onMsg      func(IncomingMessage)
}

func newBotSession(ctx context.Context, cfg Config, tokenStore *contextTokenStore) (*botSession, error) {
	return newBotSessionWithOptions(ctx, cfg, tokenStore, sessionOptions{})
}

func newBotSessionWithOptions(ctx context.Context, cfg Config, tokenStore *contextTokenStore, opts sessionOptions) (*botSession, error) {
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, fmt.Errorf("wxbot: token is required")
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	httpClient := createDirectHTTPClient()
	apiClient := wxclaw.NewAPIClient(wxclaw.APIOptions{
		BaseURL:    baseURL,
		Token:      cfg.Token,
		AccountID:  cfg.AccountID,
		HTTPClient: httpClient,
	})
	sender := wxclaw.NewSender(wxclaw.SenderOptions{
		API:        apiClient,
		BaseURL:    baseURL,
		Token:      cfg.Token,
		AccountID:  cfg.AccountID,
		HTTPClient: httpClient,
		Timeout:    defaultHTTPTimeout,
	})

	sessCtx, cancel := context.WithCancel(ctx)
	s := &botSession{
		cfg:         cfg,
		client:      apiClient,
		sender:      sender,
		httpClient:  httpClient,
		tokenStore:  tokenStore,
		cancel:      cancel,
		lockClient:  opts.lockClient,
		lockOwner:   opts.lockOwner,
		lockTTL:     opts.lockTTL,
		lockRenew:   opts.lockRenew,
		lockRetry:   opts.lockRetry,
		onMsg:       opts.onMsg,
		streams:     make(map[chan IncomingMessage]struct{}),
		mediaAccum:  make(map[string]mediaCount),
		mediaTimers: make(map[string]*time.Timer),
		mediaTokens: make(map[string]string),
	}

	s.wg.Add(1)
	go s.pollLoop(sessCtx)
	return s, nil
}

func (s *botSession) updateConfig(cfg Config) {
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
}

func (s *botSession) getConfig() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func lockResourceID(cfg Config) string {
	if id := strings.TrimSpace(cfg.AccountID); id != "" {
		return "wxbot:" + id
	}
	return "wxbot:default"
}

func (s *botSession) IsLockHeld() bool {
	if s.lockClient == nil {
		return true
	}
	return s.lockHeld.Load()
}

func (s *botSession) LockResourceID() string {
	return lockResourceID(s.getConfig())
}

func (s *botSession) LastPollAt() time.Time {
	ts := s.lastPollUnix.Load()
	if ts <= 0 {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

func (s *botSession) lastSeen() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSeenUserID
}

func (s *botSession) subscribeStream() (<-chan IncomingMessage, func()) {
	ch := make(chan IncomingMessage, 32)
	s.mu.Lock()
	s.streams[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		if _, ok := s.streams[ch]; ok {
			delete(s.streams, ch)
			close(ch)
		}
		s.mu.Unlock()
	}
}

func (s *botSession) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.mediaDebounceMu.Lock()
	for k, t := range s.mediaTimers {
		t.Stop()
		delete(s.mediaTimers, k)
	}
	s.mediaDebounceMu.Unlock()
	s.wg.Wait()
}

func (s *botSession) getContextToken(userID string) string {
	if s.tokenStore != nil {
		if tok := s.tokenStore.Get(s.cfg.AccountID, userID); tok != "" {
			return tok
		}
	}
	return wxclaw.GetContextToken(s.cfg.AccountID, userID)
}

func (s *botSession) setContextToken(userID, token string) {
	if userID == "" || token == "" {
		return
	}
	if s.tokenStore != nil {
		s.tokenStore.Set(s.cfg.AccountID, userID, token)
	}
	wxclaw.SetContextToken(s.cfg.AccountID, userID, token)
}

func (s *botSession) cdnBaseURL() string {
	s.mu.Lock()
	base := strings.TrimSpace(s.cfg.BaseURL)
	s.mu.Unlock()
	if base != "" {
		return base
	}
	return defaultBaseURL
}

func (s *botSession) Send(ctx context.Context, target, text string, attachments []Attachment) (string, []Attachment, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", nil, fmt.Errorf("wxbot: target is required")
	}
	token := s.getContextToken(target)
	if token == "" {
		return "", nil, fmt.Errorf("wxbot: no context token for user %s", target)
	}

	conv := s.sender.Conversation(wxclaw.Target{
		ToUserID:     target,
		ContextToken: token,
	})

	var lastID string
	if text != "" {
		id, err := conv.SendText(ctx, text)
		if err != nil {
			return "", nil, fmt.Errorf("wxbot: send text: %w", err)
		}
		lastID = id
		slog.Info("wxbot: sent text", "target", target, "client_id", id)
	}

	uploadedAtts := make([]Attachment, 0, len(attachments))
	for _, att := range attachments {
		if att.FilePath == "" {
			return "", nil, fmt.Errorf("wxbot: attachment %q has no file_path", att.FileName)
		}
		if _, err := os.Stat(att.FilePath); err != nil {
			return "", nil, fmt.Errorf("wxbot: attachment file not accessible: %w", err)
		}

		uploaded, err := s.uploadMediaFile(ctx, att.FilePath, target, att.Type)
		if err != nil {
			return "", nil, fmt.Errorf("wxbot: upload %q: %w", att.FileName, err)
		}
		att.URL = uploaded.FileKey + "?" + uploaded.DownloadEncryptedQueryParam

		var id string
		switch att.Type {
		case "image":
			id, err = conv.SendImage(ctx, "", *uploaded)
		case "video":
			id, err = conv.SendVideo(ctx, "", *uploaded)
		default:
			fileName := att.FileName
			if fileName == "" {
				fileName = filepath.Base(att.FilePath)
			}
			id, err = conv.SendFile(ctx, "", fileName, *uploaded)
		}
		if err != nil {
			return "", nil, fmt.Errorf("wxbot: send attachment %q: %w", att.FileName, err)
		}
		lastID = id
		uploadedAtts = append(uploadedAtts, att)
		slog.Info("wxbot: sent attachment", "target", target, "type", att.Type, "file", att.FileName, "client_id", id)
	}

	if lastID == "" {
		return "", nil, fmt.Errorf("wxbot: nothing to send")
	}
	return lastID, uploadedAtts, nil
}

func (s *botSession) SendAction(ctx context.Context, target, action string) error {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil
	}
	token := s.getContextToken(target)
	cfgResp, err := s.client.GetConfig(ctx, target, token, 15*time.Second)
	if err != nil {
		return nil
	}
	status := wxclaw.TypingStatusTyping
	if action == "cancel" || action == "" {
		status = wxclaw.TypingStatusCancel
	}
	_ = s.client.SendTyping(ctx, wxclaw.SendTypingRequest{
		ILinkUserID:  target,
		TypingTicket: cfgResp.TypingTicket,
		Status:       status,
	}, 10*time.Second)
	return nil
}

func (s *botSession) SendNotify(ctx context.Context, targetOverride, title, body string, attachments []Attachment) error {
	s.mu.Lock()
	target := strings.TrimSpace(targetOverride)
	if target == "" {
		target = strings.TrimSpace(s.cfg.DefaultNotifyUserID)
	}
	if target == "" {
		target = strings.TrimSpace(s.cfg.OwnerID)
	}
	if target == "" {
		target = strings.TrimSpace(s.lastSeenUserID)
	}
	s.mu.Unlock()

	if target == "" {
		return fmt.Errorf("no target user_id configured (set default_notify_user_id, owner_id, or metadata wechat.user_id)")
	}

	text := title
	if body != "" {
		if text != "" {
			text += "\n\n"
		}
		text += body
	}
	_, _, err := s.Send(ctx, target, text, attachments)
	return err
}

func (s *botSession) uploadMediaFile(ctx context.Context, filePath, targetUser, attType string) (*wxclaw.UploadedFileInfo, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}

	md5sum := md5.Sum(data)
	fileSize := int64(len(data))
	fileSizeCiphertext := wxclaw.AESECBPaddedSize(fileSize)
	fileKey, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	aesKey := make([]byte, 16)
	if _, err := rand.Read(aesKey); err != nil {
		return nil, fmt.Errorf("generate aes key: %w", err)
	}

	mediaType := 3 // File
	switch attType {
	case "image":
		mediaType = 1
	case "video":
		mediaType = 2
	}

	payload := map[string]any{
		"filekey":       fileKey,
		"media_type":    mediaType,
		"to_user_id":    targetUser,
		"rawsize":       fileSize,
		"rawfilemd5":    hex.EncodeToString(md5sum[:]),
		"filesize":      fileSizeCiphertext,
		"no_need_thumb": true,
		"aeskey":        hex.EncodeToString(aesKey),
		"base_info": map[string]string{
			"channel_version": "go-port",
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	endpointURL := strings.TrimRight(s.cdnBaseURL(), "/") + "/ilink/bot/getuploadurl"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	req.Header.Set("AuthorizationType", "ilink_bot_token")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("getuploadurl request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("getuploadurl HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var uploadResp struct {
		UploadFullURL string `json:"upload_full_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&uploadResp); err != nil {
		return nil, fmt.Errorf("decode getuploadurl: %w", err)
	}
	if uploadResp.UploadFullURL == "" {
		return nil, fmt.Errorf("server returned empty upload_full_url")
	}

	ciphertext, err := wxclaw.EncryptAESECB(data, aesKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt file: %w", err)
	}

	uploadReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadResp.UploadFullURL, bytes.NewReader(ciphertext))
	if err != nil {
		return nil, err
	}
	uploadReq.Header.Set("Content-Type", "application/octet-stream")

	cdnResp, err := s.httpClient.Do(uploadReq)
	if err != nil {
		return nil, fmt.Errorf("cdn upload: %w", err)
	}
	defer cdnResp.Body.Close()
	if cdnResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(cdnResp.Body, 1024))
		return nil, fmt.Errorf("cdn upload HTTP %d: %s", cdnResp.StatusCode, strings.TrimSpace(string(raw)))
	}

	downloadParam := strings.TrimSpace(cdnResp.Header.Get("x-encrypted-param"))
	if downloadParam == "" {
		return nil, fmt.Errorf("cdn upload missing x-encrypted-param header")
	}

	return &wxclaw.UploadedFileInfo{
		FileKey:                     fileKey,
		DownloadEncryptedQueryParam: downloadParam,
		AESKeyHex:                   hex.EncodeToString(aesKey),
		FileSize:                    fileSize,
		FileSizeCiphertext:          fileSizeCiphertext,
	}, nil
}

func sleepOrDone(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *botSession) pollLoop(ctx context.Context) {
	defer s.wg.Done()
	if s.lockClient == nil {
		s.runPollUpdates(ctx)
		return
	}

	ttl := s.lockTTL
	if ttl <= 0 {
		ttl = defaultLockTTL
	}
	renew := s.lockRenew
	if renew <= 0 {
		renew = defaultLockRenew
	}
	retry := s.lockRetry
	if retry <= 0 {
		retry = defaultLockRetry
	}
	owner := s.lockOwner
	if owner == "" {
		owner = "wxbot-unknown"
	}

	standbyLogged := false
	for ctx.Err() == nil {
		resID := lockResourceID(s.getConfig())
		acquired, err := s.lockClient.TryLock(ctx, resID, owner, ttl)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.lockHeld.Store(false)
			slog.Warn("wxbot: failed to acquire distributed lock, retrying", "resource_id", resID, "owner", owner, "error", err)
			if !sleepOrDone(ctx, retry) {
				return
			}
			continue
		}
		if !acquired {
			s.lockHeld.Store(false)
			if !standbyLogged {
				slog.Info("wxbot: another node holds the WeChat session lock, standing by", "resource_id", resID, "owner", owner)
				standbyLogged = true
			}
			if !sleepOrDone(ctx, retry) {
				return
			}
			continue
		}

		standbyLogged = false
		s.lockHeld.Store(true)
		slog.Info("wxbot: acquired distributed session lock, starting WeChat polling", "resource_id", resID, "owner", owner)

		pollCtx, pollCancel := context.WithCancel(ctx)
		renewDone := make(chan struct{})
		go func() {
			defer close(renewDone)
			ticker := time.NewTicker(renew)
			defer ticker.Stop()
			for {
				select {
				case <-pollCtx.Done():
					return
				case <-ticker.C:
					ok, rErr := s.lockClient.TryLock(pollCtx, resID, owner, ttl)
					if rErr != nil || !ok {
						if pollCtx.Err() == nil {
							slog.Warn("wxbot: lost distributed session lock, stopping poll", "resource_id", resID, "owner", owner, "ok", ok, "error", rErr)
						}
						pollCancel()
						return
					}
				}
			}
		}()

		s.runPollUpdates(pollCtx)
		pollCancel()
		<-renewDone
		s.lockHeld.Store(false)

		unlockCtx, unlockCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if uErr := s.lockClient.Unlock(unlockCtx, resID, owner); uErr != nil {
			slog.Warn("wxbot: failed to release distributed lock", "resource_id", resID, "owner", owner, "error", uErr)
		} else {
			slog.Info("wxbot: released distributed session lock", "resource_id", resID, "owner", owner)
		}
		unlockCancel()

		if ctx.Err() != nil {
			return
		}
		if !sleepOrDone(ctx, retry) {
			return
		}
	}
}

func (s *botSession) runPollUpdates(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}

		resp, err := s.client.GetUpdates(ctx, wxclaw.GetUpdatesRequest{
			GetUpdatesBuf: s.getUpdatesBuf,
		}, pollTimeout)
		s.lastPollUnix.Store(time.Now().Unix())

		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("wxbot: GetUpdates error", "error", err)
			timer := time.NewTimer(5 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}

		if resp.ErrCode != 0 || resp.Ret != 0 {
			slog.Warn("wxbot: GetUpdates server error", "ret", resp.Ret, "errcode", resp.ErrCode, "errmsg", resp.ErrMsg)
			backoff := 5 * time.Second
			if resp.ErrCode == wxclaw.SessionExpiredErrCode || resp.Ret == wxclaw.SessionExpiredErrCode {
				wxclaw.PauseSession(s.cfg.AccountID)
				if rem := wxclaw.RemainingPause(s.cfg.AccountID); rem > 0 {
					backoff = rem
				}
			}
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}

		if resp.GetUpdatesBuf != "" {
			s.getUpdatesBuf = resp.GetUpdatesBuf
		}
		s.handleUpdatesBatch(resp.Messages)
	}
}

func (s *botSession) handleUpdatesBatch(messages []wxclaw.WeixinMessage) {
	for _, m := range messages {
		if m.MessageType != wxclaw.MessageTypeUser {
			continue
		}
		_, atts := extractMessageContent(m)
		if len(atts) > 0 {
			token := m.ContextToken
			if token == "" {
				token = s.getContextToken(m.FromUserID)
			}
			for _, att := range atts {
				s.feedMedia(m.FromUserID, token, att.Type)
			}
		}
	}

	for _, m := range messages {
		s.handleMessage(m)
	}
}

func (s *botSession) handleMessage(m wxclaw.WeixinMessage) {
	if m.MessageType != wxclaw.MessageTypeUser {
		return
	}

	s.setContextToken(m.FromUserID, m.ContextToken)
	text, attachments := extractMessageContent(m)

	s.mu.Lock()
	s.lastSeenUserID = m.FromUserID
	ownerID := strings.TrimSpace(s.cfg.OwnerID)
	isOwner := ownerID == "" || ownerID == m.FromUserID
	msg := IncomingMessage{
		Provider:           "wechat",
		PluginID:           pluginID,
		ChatID:             m.FromUserID,
		From:               m.FromUserID,
		Text:               text,
		IsOwner:            isOwner,
		SupportsStreamEdit: false,
		Attachments:        attachments,
	}
	cb := s.onMsg
	for ch := range s.streams {
		select {
		case ch <- msg:
		default:
		}
	}
	s.mu.Unlock()

	if cb != nil {
		cb(msg)
	}
}

func (s *botSession) feedMedia(target, token, attType string) {
	s.mediaDebounceMu.Lock()
	defer s.mediaDebounceMu.Unlock()

	c := s.mediaAccum[target]
	switch attType {
	case "image":
		c.images++
	case "file":
		c.files++
	case "video":
		c.videos++
	}
	s.mediaAccum[target] = c
	if token != "" {
		s.mediaTokens[target] = token
	}
	if t, ok := s.mediaTimers[target]; ok {
		t.Stop()
	}
	s.mediaTimers[target] = time.AfterFunc(mediaAckDebounce, func() {
		s.flushMediaAck(target)
	})
}

func (s *botSession) flushMediaAck(target string) {
	s.mediaDebounceMu.Lock()
	c := s.mediaAccum[target]
	token := s.mediaTokens[target]
	delete(s.mediaAccum, target)
	delete(s.mediaTimers, target)
	delete(s.mediaTokens, target)
	s.mediaDebounceMu.Unlock()

	if c.images == 0 && c.files == 0 && c.videos == 0 {
		return
	}
	var parts []string
	if c.images > 0 {
		parts = append(parts, fmt.Sprintf("%d 张图片", c.images))
	}
	if c.files > 0 {
		parts = append(parts, fmt.Sprintf("%d 个文件", c.files))
	}
	if c.videos > 0 {
		parts = append(parts, fmt.Sprintf("%d 个视频", c.videos))
	}
	text := "已收到 " + strings.Join(parts, "、")

	if s.sender == nil {
		return
	}
	if token == "" {
		token = s.getContextToken(target)
	}
	conv := s.sender.Conversation(wxclaw.Target{
		ToUserID:     target,
		ContextToken: token,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := conv.SendText(ctx, text); err != nil {
		slog.Warn("wxbot: media ack failed", "target", target, "error", err)
	}
}

func extractMessageContent(m wxclaw.WeixinMessage) (string, []Attachment) {
	var textParts []string
	var attachments []Attachment

	for _, item := range m.ItemList {
		switch {
		case item.Type == wxclaw.MessageItemTypeText && item.TextItem != nil:
			textParts = append(textParts, item.TextItem.Text)
		case item.Type == wxclaw.MessageItemTypeImage && item.ImageItem != nil:
			attachments = append(attachments, Attachment{
				Type: "image",
				URL:  item.ImageItem.URL,
			})
		case item.Type == wxclaw.MessageItemTypeFile && item.FileItem != nil:
			attachments = append(attachments, Attachment{
				Type:     "file",
				FileName: item.FileItem.FileName,
				FileSize: parseInt64(item.FileItem.Length),
			})
		case item.Type == wxclaw.MessageItemTypeVideo && item.VideoItem != nil:
			attachments = append(attachments, Attachment{
				Type:     "video",
				FileSize: item.VideoItem.VideoSize,
			})
		case item.Type == wxclaw.MessageItemTypeVoice && item.VoiceItem != nil:
			attachments = append(attachments, Attachment{
				Type: "voice",
			})
		}
	}

	return strings.Join(textParts, "\n"), attachments
}

func parseInt64(s string) int64 {
	var n int64
	_, _ = fmt.Sscanf(s, "%d", &n)
	return n
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("crypto/rand failed: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func writeJSONFileAtomic(path string, v any, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
