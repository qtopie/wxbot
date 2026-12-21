package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/qtopie/cosmos-plugin-sdk/pluginsdk"
	"github.com/qtopie/cosmos-plugin-sdk/starclient"
	wxclaw "github.com/qtopie/wxbot/pkg/wxclaw"
)

const (
	pluginID              = "ext.chat.wxbot"
	topicMessageIn        = "messaging.incoming"
	actionSendMessage     = "send_message"
	actionEditMessage     = "edit_message"
	actionSendAction      = "send_action"
	actionSendNotify      = "send_notify"
	actionConfigure       = "configure"
	actionGetConfigStatus = "get_config_status"
	actionStartQRLogin    = "start_qr_login"
	actionPollQRLogin     = "poll_qr_login"
	streamMessagingName   = "messaging_stream"
)

type sendMessageReq struct {
	Target      string       `json:"target" jsonschema:"required,description=Target WeChat user ID"`
	Text        string       `json:"text" jsonschema:"description=Message text to send"`
	Attachments []Attachment `json:"attachments,omitempty" jsonschema:"description=Optional local media attachments to encrypt and send"`
}

type sendMessageResp struct {
	MessageID   string       `json:"message_id"`
	Attachments []Attachment `json:"attachments,omitempty"`
}

type editMessageReq struct {
	Target    string `json:"target"`
	MessageID string `json:"message_id"`
	Text      string `json:"text"`
}

type sendActionReq struct {
	Target string `json:"target"`
	Action string `json:"action"`
}

type sendNotifyReq struct {
	ChatID      string       `json:"chat_id,omitempty" jsonschema:"description=Target WeChat user ID"`
	UserID      string       `json:"user_id,omitempty" jsonschema:"description=Target WeChat user ID (alias of chat_id)"`
	Title       string       `json:"title" jsonschema:"description=Notification title"`
	Body        string       `json:"body" jsonschema:"required,description=Notification body"`
	Attachments []Attachment `json:"attachments,omitempty" jsonschema:"description=Optional attachments"`
}

type okResp struct {
	OK bool `json:"ok"`
}

type notifyResp struct {
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type configureReq struct {
	Enabled             *bool  `json:"enabled,omitempty" jsonschema:"description=Set false to stop and unbind the active WeChat session"`
	Token               string `json:"token,omitempty" jsonschema:"description=WeChat iLink bot token"`
	AccountID           string `json:"account_id,omitempty" jsonschema:"description=WeChat bot account ID"`
	BaseURL             string `json:"base_url,omitempty" jsonschema:"description=Optional iLink API base URL"`
	OwnerID             string `json:"owner_id,omitempty" jsonschema:"description=Optional authorized owner WeChat user ID"`
	DefaultNotifyUserID string `json:"default_notify_user_id,omitempty" jsonschema:"description=Default WeChat user ID for notifications"`
}

type configStatusResp struct {
	Configured          bool   `json:"configured"`
	SessionRunning      bool   `json:"session_running"`
	LockHeld            bool   `json:"lock_held"`
	LockResourceID      string `json:"lock_resource_id,omitempty"`
	LockOwner           string `json:"lock_owner,omitempty"`
	TokenMasked         string `json:"token_masked,omitempty"`
	AccountID           string `json:"account_id,omitempty"`
	BaseURL             string `json:"base_url,omitempty"`
	OwnerID             string `json:"owner_id,omitempty"`
	DefaultNotifyUserID string `json:"default_notify_user_id,omitempty"`
	LastPollAt          string `json:"last_poll_at,omitempty"`
	LastSeenUserID      string `json:"last_seen_user_id,omitempty"`
	ConfigPath          string `json:"config_path,omitempty"`
}

type configureResp struct {
	OK      bool             `json:"ok"`
	Message string           `json:"message"`
	Status  configStatusResp `json:"status"`
}

type startQRLoginReq struct {
	BaseURL string `json:"base_url,omitempty" jsonschema:"description=Optional WeChat iLink base URL"`
}

type startQRLoginResp struct {
	Ticket        string `json:"ticket"`
	QRCodeDataURL string `json:"qrcode_data_url"`
	QRContent     string `json:"qr_content,omitempty"`
	ExpiresIn     int    `json:"expires_in"`
}

type pollQRLoginReq struct {
	Ticket string `json:"ticket" jsonschema:"required,description=QR login ticket returned by start_qr_login"`
}

type pollQRLoginResp struct {
	Status    string `json:"status"`
	AccountID string `json:"account_id,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	BaseURL   string `json:"base_url,omitempty"`
	Error     string `json:"error,omitempty"`
}

type wxbotPlugin struct {
	pluginsdk.BasePlugin

	mu             sync.RWMutex
	session        *botSession
	tokenStore     *contextTokenStore
	qrMgr          *qrLoginManager
	client         starclient.Client
	cfg            Config
	configPath     string
	stateDir       string
	lockOwner      string
	lockTTL        time.Duration
	lockRenew      time.Duration
	lockRetry      time.Duration
	sessionFactory func(ctx context.Context, cfg Config, store *contextTokenStore, opts sessionOptions) (*botSession, error)
}

func generateLockOwner() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "node"
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(b[:]))
}

func newWxbotPlugin(client starclient.Client) *wxbotPlugin {
	if client == nil {
		client = starclient.Default()
	}
	p := &wxbotPlugin{
		BasePlugin:     pluginsdk.NewBase(pluginID, "WeChat Bot", "0.1.0", pluginsdk.TypeSidecar),
		client:         client,
		lockOwner:      generateLockOwner(),
		sessionFactory: newBotSessionWithOptions,
	}
	p.qrMgr = newQRLoginManager(p.applyQRAccount)
	return p
}

func (p *wxbotPlugin) createSession(cfg Config, tokenStore *contextTokenStore, factory func(ctx context.Context, cfg Config, store *contextTokenStore, opts sessionOptions) (*botSession, error)) (*botSession, error) {
	if factory == nil {
		factory = newBotSessionWithOptions
	}
	var lockClient starclient.LockStore
	if p.client != nil {
		lockClient = p.client.Locks()
	}
	opts := sessionOptions{
		lockClient: lockClient,
		lockOwner:  p.lockOwner,
		lockTTL:    p.lockTTL,
		lockRenew:  p.lockRenew,
		lockRetry:  p.lockRetry,
		onMsg:      p.publishIncoming,
	}
	return factory(context.Background(), cfg, tokenStore, opts)
}

func (p *wxbotPlugin) resolveStateDir() string {
	if p.stateDir != "" {
		return p.stateDir
	}
	if envDir := strings.TrimSpace(os.Getenv("WXBOT_STATE_DIR")); envDir != "" {
		return envDir
	}
	if p.configPath != "" {
		return filepath.Dir(p.configPath)
	}
	if envCfg := strings.TrimSpace(os.Getenv("WXBOT_CONFIG_PATH")); envCfg != "" {
		return filepath.Dir(envCfg)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		base := filepath.Join(home, ".cosmos-star", "plugins", pluginID)
		if tenantUID := strings.TrimSpace(os.Getenv("COSMOS_TENANT_USER_ID")); tenantUID != "" {
			if userDir, uerr := pluginsdk.UserStateDir(base, tenantUID); uerr == nil {
				return userDir
			}
		}
		return base
	}
	return filepath.Join(os.TempDir(), "cosmos-plugin-wxbot")
}

func (p *wxbotPlugin) resolveConfigPath() string {
	if p.configPath != "" {
		return p.configPath
	}
	if envPath := strings.TrimSpace(os.Getenv("WXBOT_CONFIG_PATH")); envPath != "" {
		return envPath
	}
	return filepath.Join(p.resolveStateDir(), "config.json")
}

func (p *wxbotPlugin) resolveContextTokenPath() string {
	return filepath.Join(p.resolveStateDir(), "context_tokens.json")
}

func (p *wxbotPlugin) Provision(ctx pluginsdk.Context) error {
	var cfg Config
	if err := ctx.LoadConfig(&cfg); err != nil {
		return fmt.Errorf("wxbot: invalid config: %w", err)
	}
	if persisted, err := p.loadPersistedConfig(); err == nil {
		cfg = mergeConfig(cfg, persisted)
	}
	if cfg.Token == "" {
		cfg.Token = strings.TrimSpace(os.Getenv("WXBOT_TOKEN"))
	}
	if cfg.AccountID == "" {
		cfg.AccountID = strings.TrimSpace(os.Getenv("WXBOT_ACCOUNT_ID"))
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = strings.TrimSpace(os.Getenv("WXBOT_BASE_URL"))
	}
	if cfg.OwnerID == "" {
		cfg.OwnerID = strings.TrimSpace(os.Getenv("WXBOT_OWNER_ID"))
	}
	if cfg.DefaultNotifyUserID == "" {
		cfg.DefaultNotifyUserID = strings.TrimSpace(os.Getenv("WXBOT_DEFAULT_NOTIFY_USER_ID"))
	}

	p.mu.Lock()
	if p.tokenStore == nil {
		p.tokenStore = newContextTokenStore(p.resolveContextTokenPath())
	}
	p.cfg = cfg
	needStart := cfg.Token != "" && p.session == nil
	factory := p.sessionFactory
	tokenStore := p.tokenStore
	p.mu.Unlock()

	if needStart {
		sess, err := p.createSession(cfg, tokenStore, factory)
		if err != nil {
			return err
		}
		p.mu.Lock()
		p.session = sess
		p.mu.Unlock()
	}

	ctx.HandleInvoke(actionSendMessage, "Send a WeChat message (and optional media attachments) to a target user", p.handleSendMessage)
	ctx.HandleInvoke(actionEditMessage, "No-op message edit compatibility handler for WeChat iLink", p.handleEditMessage)
	ctx.HandleInvoke(actionSendAction, "Send typing indicator to a WeChat user", p.handleSendAction)
	ctx.HandleInvoke(actionSendNotify, "Send a WeChat notification to the configured or specified user", p.handleSendNotify)
	ctx.HandleInvoke(actionConfigure, "Configure or unbind WeChat iLink credentials and hot-reload the polling session", p.handleConfigure)
	ctx.HandleInvoke(actionGetConfigStatus, "Get current WeChat Bot configuration and polling health status", p.handleGetConfigStatus)
	ctx.HandleInvoke(actionStartQRLogin, "Start a standalone WeChat iLink QR code login session", p.handleStartQRLogin)
	ctx.HandleInvoke(actionPollQRLogin, "Poll the status of a WeChat QR login ticket and activate on confirmation", p.handlePollQRLogin)

	ctx.HandleStream(streamMessagingName, "Stream incoming WeChat messages to the host chat router", p.handleMessagingStream)
	return nil
}

func (p *wxbotPlugin) Destroy(_ context.Context) error {
	p.mu.Lock()
	sess := p.session
	p.session = nil
	qrMgr := p.qrMgr
	p.mu.Unlock()

	if qrMgr != nil {
		qrMgr.Close()
	}
	if sess != nil {
		sess.Stop()
	}
	return nil
}

func (p *wxbotPlugin) getSession() (*botSession, error) {
	p.mu.RLock()
	sess := p.session
	p.mu.RUnlock()
	if sess == nil {
		return nil, fmt.Errorf("wxbot: bot token is not configured")
	}
	return sess, nil
}

func (p *wxbotPlugin) publishIncoming(msg IncomingMessage) {
	if p.client == nil {
		return
	}
	if err := p.client.Events().Publish(context.Background(), topicMessageIn, msg); err != nil {
		slog.Warn("wxbot: failed to publish incoming event", "error", err)
	}
}

func (p *wxbotPlugin) handleSendMessage(ctx context.Context, req sendMessageReq) (sendMessageResp, error) {
	sess, err := p.getSession()
	if err != nil {
		return sendMessageResp{}, err
	}
	msgID, atts, err := sess.Send(ctx, req.Target, req.Text, req.Attachments)
	if err != nil {
		return sendMessageResp{}, err
	}
	return sendMessageResp{MessageID: msgID, Attachments: atts}, nil
}

func (p *wxbotPlugin) handleEditMessage(_ context.Context, _ editMessageReq) (okResp, error) {
	// WeChat iLink does not support editing sent messages; return ok idempotently.
	return okResp{OK: true}, nil
}

func (p *wxbotPlugin) handleSendAction(ctx context.Context, req sendActionReq) (okResp, error) {
	sess, err := p.getSession()
	if err != nil {
		return okResp{}, err
	}
	if err := sess.SendAction(ctx, req.Target, req.Action); err != nil {
		return okResp{}, err
	}
	return okResp{OK: true}, nil
}

func (p *wxbotPlugin) handleSendNotify(ctx context.Context, req sendNotifyReq) (notifyResp, error) {
	sess, err := p.getSession()
	if err != nil {
		return notifyResp{Status: "failed", Detail: err.Error()}, err
	}
	target := strings.TrimSpace(req.ChatID)
	if target == "" {
		target = strings.TrimSpace(req.UserID)
	}
	if err := sess.SendNotify(ctx, target, req.Title, req.Body, req.Attachments); err != nil {
		return notifyResp{Status: "failed", Detail: err.Error()}, err
	}
	return notifyResp{Status: "delivered"}, nil
}

func (p *wxbotPlugin) handleConfigure(_ context.Context, req configureReq) (configureResp, error) {
	if req.Enabled != nil && !*req.Enabled {
		p.mu.Lock()
		oldSess := p.session
		p.session = nil
		p.cfg.Token = ""
		p.cfg.AccountID = ""
		nextCfg := p.cfg
		status := p.buildStatusLocked()
		p.mu.Unlock()

		if err := p.savePersistedConfig(nextCfg); err != nil {
			return configureResp{}, fmt.Errorf("wxbot: failed to persist unbound config: %w", err)
		}
		if oldSess != nil {
			oldSess.Stop()
		}
		return configureResp{
			OK:      true,
			Message: "WeChat Bot unbound and session stopped",
			Status:  status,
		}, nil
	}

	overlay := Config{
		Token:               strings.TrimSpace(req.Token),
		AccountID:           strings.TrimSpace(req.AccountID),
		BaseURL:             strings.TrimSpace(req.BaseURL),
		OwnerID:             strings.TrimSpace(req.OwnerID),
		DefaultNotifyUserID: strings.TrimSpace(req.DefaultNotifyUserID),
	}

	p.mu.RLock()
	prevCfg := p.cfg
	oldSess := p.session
	factory := p.sessionFactory
	tokenStore := p.tokenStore
	if tokenStore == nil {
		tokenStore = newContextTokenStore(p.resolveContextTokenPath())
	}
	p.mu.RUnlock()

	nextCfg := mergeConfig(prevCfg, overlay)
	if nextCfg.Token == "" {
		return configureResp{}, fmt.Errorf("wxbot: token is required for configuration")
	}

	needRestart := oldSess == nil || nextCfg.Token != prevCfg.Token || nextCfg.AccountID != prevCfg.AccountID || nextCfg.BaseURL != prevCfg.BaseURL
	var newSess *botSession
	if needRestart {
		var err error
		newSess, err = p.createSession(nextCfg, tokenStore, factory)
		if err != nil {
			return configureResp{}, fmt.Errorf("wxbot: start session: %w", err)
		}
	}

	if err := p.savePersistedConfig(nextCfg); err != nil {
		if newSess != nil {
			newSess.Stop()
		}
		return configureResp{}, fmt.Errorf("wxbot: persist config: %w", err)
	}

	p.mu.Lock()
	p.tokenStore = tokenStore
	p.cfg = nextCfg
	if newSess != nil {
		oldSess = p.session
		p.session = newSess
	} else if p.session != nil {
		p.session.updateConfig(nextCfg)
		oldSess = nil
	}
	status := p.buildStatusLocked()
	p.mu.Unlock()

	if oldSess != nil && newSess != nil {
		oldSess.Stop()
	}

	return configureResp{
		OK:      true,
		Message: "WeChat Bot configured and session is running",
		Status:  status,
	}, nil
}

func (p *wxbotPlugin) applyQRAccount(acct *wxclaw.Account) error {
	if acct == nil || strings.TrimSpace(acct.BotToken) == "" {
		return fmt.Errorf("wxbot: qr account missing bot_token")
	}
	p.mu.RLock()
	ownerID := p.cfg.OwnerID
	p.mu.RUnlock()
	if ownerID == "" {
		ownerID = acct.UserID
	}
	_, err := p.handleConfigure(context.Background(), configureReq{
		Token:     acct.BotToken,
		AccountID: acct.AccountID,
		BaseURL:   acct.BaseURL,
		OwnerID:   ownerID,
	})
	return err
}

func (p *wxbotPlugin) handleStartQRLogin(ctx context.Context, req startQRLoginReq) (startQRLoginResp, error) {
	p.mu.RLock()
	baseURL := strings.TrimSpace(req.BaseURL)
	if baseURL == "" {
		baseURL = p.cfg.BaseURL
	}
	qrMgr := p.qrMgr
	p.mu.RUnlock()

	state, err := qrMgr.Start(ctx, baseURL)
	if err != nil {
		return startQRLoginResp{}, err
	}
	return startQRLoginResp{
		Ticket:        state.Ticket,
		QRCodeDataURL: state.QRCodeDataURL,
		QRContent:     state.QRContent,
		ExpiresIn:     int(time.Until(state.ExpiresAt).Seconds()),
	}, nil
}

func (p *wxbotPlugin) handlePollQRLogin(_ context.Context, req pollQRLoginReq) (pollQRLoginResp, error) {
	p.mu.RLock()
	qrMgr := p.qrMgr
	p.mu.RUnlock()

	state, err := qrMgr.Poll(req.Ticket)
	if err != nil {
		if err == errQRSessionExpired {
			return pollQRLoginResp{Status: "expired", Error: err.Error()}, nil
		}
		return pollQRLoginResp{Status: "error", Error: err.Error()}, err
	}
	return pollQRLoginResp{
		Status:    state.Status,
		AccountID: state.AccountID,
		UserID:    state.UserID,
		BaseURL:   state.BaseURL,
		Error:     state.Error,
	}, nil
}

func (p *wxbotPlugin) handleGetConfigStatus(_ context.Context) (configStatusResp, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.buildStatusLocked(), nil
}

func (p *wxbotPlugin) buildStatusLocked() configStatusResp {
	var lastSeen string
	var lastPollAt string
	var lockHeld bool
	var lockResID string
	if p.session != nil {
		lastSeen = p.session.lastSeen()
		if ts := p.session.LastPollAt(); !ts.IsZero() {
			lastPollAt = ts.UTC().Format(time.RFC3339)
		}
		lockHeld = p.session.IsLockHeld()
		lockResID = p.session.LockResourceID()
	}
	return configStatusResp{
		Configured:          p.cfg.Token != "",
		SessionRunning:      p.session != nil,
		LockHeld:            lockHeld,
		LockResourceID:      lockResID,
		LockOwner:           p.lockOwner,
		TokenMasked:         maskToken(p.cfg.Token),
		AccountID:           p.cfg.AccountID,
		BaseURL:             p.cfg.BaseURL,
		OwnerID:             p.cfg.OwnerID,
		DefaultNotifyUserID: p.cfg.DefaultNotifyUserID,
		LastPollAt:          lastPollAt,
		LastSeenUserID:      lastSeen,
		ConfigPath:          p.resolveConfigPath(),
	}
}

func (p *wxbotPlugin) loadPersistedConfig() (Config, error) {
	data, err := os.ReadFile(p.resolveConfigPath())
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (p *wxbotPlugin) savePersistedConfig(cfg Config) error {
	return writeJSONFileAtomic(p.resolveConfigPath(), cfg, 0o600)
}

func mergeConfig(base, overlay Config) Config {
	out := base
	if v := strings.TrimSpace(overlay.Token); v != "" {
		out.Token = v
	}
	if v := strings.TrimSpace(overlay.AccountID); v != "" {
		out.AccountID = v
	}
	if v := strings.TrimSpace(overlay.BaseURL); v != "" {
		out.BaseURL = v
	}
	if v := strings.TrimSpace(overlay.OwnerID); v != "" {
		out.OwnerID = v
	}
	if v := strings.TrimSpace(overlay.DefaultNotifyUserID); v != "" {
		out.DefaultNotifyUserID = v
	}
	return out
}

func maskToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) <= 8 {
		return "****"
	}
	return token[:4] + "..." + token[len(token)-4:]
}

func (p *wxbotPlugin) handleMessagingStream(ctx context.Context, _ json.RawMessage, out pluginsdk.ResponseStream) error {
	sess, err := p.getSession()
	if err != nil {
		return err
	}
	ch, cancel := sess.subscribeStream()
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-ch:
			if !ok {
				return nil
			}
			b, err := json.Marshal(msg)
			if err != nil {
				continue
			}
			if err := out.Send(b); err != nil {
				return err
			}
		}
	}
}

func main() {
	p := newWxbotPlugin(nil)
	_ = p.Provision(p.ProvisionContext(nil))
	pluginsdk.Serve(p)
}
