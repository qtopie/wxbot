package wxclaw

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	reCodeBlock = regexp.MustCompile("(?s)```[^\\n]*\\n?(.*?)```")
	reImageMD   = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	reLinkMD    = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	reTableSep  = regexp.MustCompile(`(?m)^\|[\s:|-]+\|$`)
	reTableRow  = regexp.MustCompile(`(?m)^\|(.+)\|$`)
	reEmphasis  = regexp.MustCompile(`[*_~` + "`" + `]+`)
)

var contextTokenStore struct {
	sync.RWMutex
	values map[string]string
}

func init() {
	contextTokenStore.values = make(map[string]string)
}

func MarkdownToPlainText(text string) string {
	result := reCodeBlock.ReplaceAllString(text, "$1")
	result = reImageMD.ReplaceAllString(result, "")
	result = reLinkMD.ReplaceAllString(result, "$1")
	result = reTableSep.ReplaceAllString(result, "")
	result = reTableRow.ReplaceAllStringFunc(result, func(row string) string {
		trimmed := strings.TrimPrefix(strings.TrimSuffix(row, "|"), "|")
		cells := strings.Split(trimmed, "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		return strings.Join(cells, "  ")
	})
	result = reEmphasis.ReplaceAllString(result, "")
	return strings.TrimSpace(result)
}

type MessageAPI interface {
	SendMessage(ctx context.Context, req SendMessageRequest, timeout time.Duration) error
	GetUploadURL(ctx context.Context, req GetUploadURLRequest, timeout time.Duration) (*GetUploadURLResponse, error)
	GetConfig(ctx context.Context, ilinkUserID, contextToken string, timeout time.Duration) (*GetConfigResponse, error)
	SendTyping(ctx context.Context, req SendTypingRequest, timeout time.Duration) error
}

type SenderOptions struct {
	API            MessageAPI
	BaseURL        string
	Token          string
	RouteTag       string
	ChannelVersion string
	HTTPClient     *http.Client
	Timeout        time.Duration
	AccountID      string
	CDNBaseURL     string
	ConfigManager  *ConfigManager
}

type Sender struct {
	api           MessageAPI
	httpClient    *http.Client
	timeout       time.Duration
	cdnBaseURL    string
	configManager *ConfigManager
}

type Target struct {
	ToUserID     string
	ContextToken string
}

type MessageSender interface {
	SendText(ctx context.Context, text string) (string, error)
	SendImage(ctx context.Context, text string, uploaded UploadedFileInfo) (string, error)
	SendVideo(ctx context.Context, text string, uploaded UploadedFileInfo) (string, error)
	SendFile(ctx context.Context, text, fileName string, uploaded UploadedFileInfo) (string, error)
	SendMediaFile(ctx context.Context, filePath, text string) (string, error)
	SendTyping(ctx context.Context, status int) error
}

type Conversation struct {
	sender *Sender
	target Target
}

type MessageContext struct {
	Body              string
	From              string
	To                string
	AccountID         string
	OriginatingTo     string
	MessageSID        string
	Timestamp         int64
	Provider          string
	ChatType          string
	SessionKey        string
	ContextToken      string
	MediaURL          string
	MediaPath         string
	MediaType         string
	CommandBody       string
	CommandAuthorized bool
}

type InboundMediaOptions struct {
	DecryptedPicPath   string
	DecryptedVoicePath string
	VoiceMediaType     string
	DecryptedFilePath  string
	FileMediaType      string
	DecryptedVideoPath string
}

func NewSender(opts SenderOptions) *Sender {
	api := opts.API
	if api == nil {
		api = NewAPIClient(APIOptions{
			BaseURL:        opts.BaseURL,
			Token:          opts.Token,
			RouteTag:       opts.RouteTag,
			ChannelVersion: opts.ChannelVersion,
			HTTPClient:     opts.HTTPClient,
			AccountID:      opts.AccountID,
		})
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		if apiClient, ok := api.(*APIClient); ok && apiClient.httpClient != nil {
			httpClient = apiClient.httpClient
		} else {
			httpClient = &http.Client{}
		}
	}

	cdnBaseURL := strings.TrimSpace(opts.CDNBaseURL)
	if cdnBaseURL == "" {
		if apiClient, ok := api.(*APIClient); ok {
			cdnBaseURL = strings.TrimSpace(apiClient.baseURL)
		}
	}
	if cdnBaseURL == "" {
		cdnBaseURL = strings.TrimSpace(opts.BaseURL)
	}
	if cdnBaseURL == "" {
		cdnBaseURL = DefaultBaseURL
	}

	configManager := opts.ConfigManager
	if configManager == nil {
		if apiClient, ok := api.(*APIClient); ok {
			configManager = NewConfigManager(apiClient)
		}
	}

	return &Sender{
		api:           api,
		httpClient:    httpClient,
		timeout:       opts.Timeout,
		cdnBaseURL:    cdnBaseURL,
		configManager: configManager,
	}
}

func (s *Sender) Conversation(target Target) *Conversation {
	return &Conversation{
		sender: s,
		target: target,
	}
}

func (c *Conversation) SendText(ctx context.Context, text string) (string, error) {
	return c.sender.sendText(ctx, c.target, text)
}

func (c *Conversation) SendImage(ctx context.Context, text string, uploaded UploadedFileInfo) (string, error) {
	return c.sender.sendImage(ctx, c.target, text, uploaded)
}

func (c *Conversation) SendVideo(ctx context.Context, text string, uploaded UploadedFileInfo) (string, error) {
	return c.sender.sendVideo(ctx, c.target, text, uploaded)
}

func (c *Conversation) SendFile(ctx context.Context, text, fileName string, uploaded UploadedFileInfo) (string, error) {
	return c.sender.sendFile(ctx, c.target, text, fileName, uploaded)
}

func (c *Conversation) SendMediaFile(ctx context.Context, filePath, text string) (string, error) {
	return c.sender.sendMediaFile(ctx, c.target, filePath, text)
}

func (c *Conversation) SendTyping(ctx context.Context, status int) error {
	return c.sender.sendTyping(ctx, c.target, status)
}

// TypingGuard manages a background typing keepalive loop.
type TypingGuard struct {
	conv       *Conversation
	cancelLoop context.CancelFunc
	done       chan struct{}
}

// Stop terminates the typing keepalive loop smoothly without sending TypingStatusCancel.
// This allows outbound messages (e.g. SendText) to naturally take over and clear the typing
// indicator in the WeChat UI, completely eliminating the blank delay gap.
func (g *TypingGuard) Stop() {
	if g == nil || g.cancelLoop == nil {
		return
	}
	g.cancelLoop()
	<-g.done
}

// Cancel immediately terminates the keepalive loop and explicitly sends TypingStatusCancel
// to WeChat. Use this when the conversation encountered an error or no message will be sent.
func (g *TypingGuard) Cancel() {
	if g == nil || g.cancelLoop == nil {
		return
	}
	g.cancelLoop()
	<-g.done

	if g.conv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = g.conv.SendTyping(ctx, TypingStatusCancel)
	}
}

// StartTypingKeepalive starts a background goroutine that periodically sends
// TypingStatusTyping (defaulting to 3.8s interval if <= 0) until Stop() or Cancel() is called
// or the parent context is cancelled. It immediately triggers an initial typing status.
func (c *Conversation) StartTypingKeepalive(ctx context.Context, interval ...time.Duration) *TypingGuard {
	pollInterval := 3800 * time.Millisecond
	if len(interval) > 0 && interval[0] > 0 {
		pollInterval = interval[0]
	}

	keepaliveCtx, cancelLoop := context.WithCancel(ctx)
	guard := &TypingGuard{
		conv:       c,
		cancelLoop: cancelLoop,
		done:       make(chan struct{}),
	}

	go func() {
		defer close(guard.done)

		// Initial immediate typing
		_ = c.SendTyping(keepaliveCtx, TypingStatusTyping)

		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-keepaliveCtx.Done():
				return
			case <-ticker.C:
				_ = c.SendTyping(keepaliveCtx, TypingStatusTyping)
			}
		}
	}()

	return guard
}

func (s *Sender) sendTyping(ctx context.Context, target Target, status int) error {
	if err := target.validate("sendTyping"); err != nil {
		return err
	}
	var ticket string
	if s.configManager != nil {
		cfg, err := s.configManager.GetForUser(ctx, target.ToUserID, target.ContextToken)
		if err == nil {
			ticket = cfg.TypingTicket
		}
	} else {
		resp, err := s.api.GetConfig(ctx, target.ToUserID, target.ContextToken, s.timeout)
		if err == nil && resp.Ret == 0 {
			ticket = resp.TypingTicket
		}
	}

	if ticket == "" {
		return fmt.Errorf("sendTyping: failed to get typing_ticket for %s", target.ToUserID)
	}

	return s.api.SendTyping(ctx, SendTypingRequest{
		ILinkUserID:  target.ToUserID,
		TypingTicket: ticket,
		Status:       status,
	}, s.timeout)
}

func (s *Sender) sendText(ctx context.Context, target Target, text string) (string, error) {
	if err := target.validate("sendText"); err != nil {
		return "", err
	}

	clientID := GenerateID("openclaw-weixin")
	req := buildTextMessageRequest(target, text, clientID)
	if err := s.api.SendMessage(ctx, req, s.timeout); err != nil {
		return "", err
	}
	return clientID, nil
}

func (s *Sender) sendImage(ctx context.Context, target Target, text string, uploaded UploadedFileInfo) (string, error) {
	if err := target.validate("sendImage"); err != nil {
		return "", err
	}
	return s.sendMediaItems(ctx, target, text, buildImageMessageItem(uploaded))
}

func (s *Sender) sendVideo(ctx context.Context, target Target, text string, uploaded UploadedFileInfo) (string, error) {
	if err := target.validate("sendVideo"); err != nil {
		return "", err
	}
	return s.sendMediaItems(ctx, target, text, buildVideoMessageItem(uploaded))
}

func (s *Sender) sendFile(ctx context.Context, target Target, text, fileName string, uploaded UploadedFileInfo) (string, error) {
	if err := target.validate("sendFile"); err != nil {
		return "", err
	}
	return s.sendMediaItems(ctx, target, text, buildFileMessageItem(fileName, uploaded))
}

func (s *Sender) sendMediaFile(ctx context.Context, target Target, filePath, text string) (string, error) {
	if err := target.validate("sendMediaFile"); err != nil {
		return "", err
	}

	mime := MIMEFromFilename(filePath)
	switch {
	case strings.HasPrefix(mime, "video/"):
		uploaded, err := uploadMediaToCDNWithAPI(ctx, filePath, target.ToUserID, s.cdnBaseURL, UploadMediaTypeVideo, s.api, s.httpClient, s.timeout)
		if err != nil {
			return "", err
		}
		return s.sendVideo(ctx, target, text, *uploaded)
	case strings.HasPrefix(mime, "image/"):
		uploaded, err := uploadMediaToCDNWithAPI(ctx, filePath, target.ToUserID, s.cdnBaseURL, UploadMediaTypeImage, s.api, s.httpClient, s.timeout)
		if err != nil {
			return "", err
		}
		return s.sendImage(ctx, target, text, *uploaded)
	default:
		uploaded, err := uploadMediaToCDNWithAPI(ctx, filePath, target.ToUserID, s.cdnBaseURL, UploadMediaTypeFile, s.api, s.httpClient, s.timeout)
		if err != nil {
			return "", err
		}
		return s.sendFile(ctx, target, text, filepath.Base(filePath), *uploaded)
	}
}

func buildTextMessageRequest(target Target, text, clientID string) SendMessageRequest {
	items := make([]MessageItem, 0, 1)
	if text != "" {
		items = append(items, MessageItem{
			Type:     MessageItemTypeText,
			TextItem: &TextItem{Text: text},
		})
	}
	return SendMessageRequest{
		Message: &WeixinMessage{
			ToUserID:     target.ToUserID,
			ClientID:     clientID,
			MessageType:  MessageTypeBot,
			MessageState: MessageStateFinish,
			ItemList:     items,
			ContextToken: target.ContextToken,
		},
	}
}

func buildItemMessageRequest(target Target, item MessageItem, clientID string) SendMessageRequest {
	return SendMessageRequest{
		Message: &WeixinMessage{
			ToUserID:     target.ToUserID,
			ClientID:     clientID,
			MessageType:  MessageTypeBot,
			MessageState: MessageStateFinish,
			ItemList:     []MessageItem{item},
			ContextToken: target.ContextToken,
		},
	}
}

func (s *Sender) sendMediaItems(ctx context.Context, target Target, text string, mediaItem MessageItem) (string, error) {
	items := make([]MessageItem, 0, 2)
	if text != "" {
		items = append(items, MessageItem{Type: MessageItemTypeText, TextItem: &TextItem{Text: text}})
	}
	items = append(items, mediaItem)

	var lastID string
	for _, item := range items {
		lastID = GenerateID("openclaw-weixin")
		if err := s.api.SendMessage(ctx, buildItemMessageRequest(target, item, lastID), s.timeout); err != nil {
			return "", err
		}
	}
	return lastID, nil
}

func buildImageMessageItem(uploaded UploadedFileInfo) MessageItem {
	return MessageItem{
		Type: MessageItemTypeImage,
		ImageItem: &ImageItem{
			Media:   buildUploadedCDNMedia(uploaded),
			MidSize: uploaded.FileSizeCiphertext,
		},
	}
}

func buildVideoMessageItem(uploaded UploadedFileInfo) MessageItem {
	return MessageItem{
		Type: MessageItemTypeVideo,
		VideoItem: &VideoItem{
			Media:     buildUploadedCDNMedia(uploaded),
			VideoSize: uploaded.FileSizeCiphertext,
		},
	}
}

func buildFileMessageItem(fileName string, uploaded UploadedFileInfo) MessageItem {
	return MessageItem{
		Type: MessageItemTypeFile,
		FileItem: &FileItem{
			Media:    buildUploadedCDNMedia(uploaded),
			FileName: fileName,
			Length:   fmt.Sprintf("%d", uploaded.FileSize),
		},
	}
}

func buildUploadedCDNMedia(uploaded UploadedFileInfo) *CDNMedia {
	return &CDNMedia{
		EncryptQueryParam: uploaded.DownloadEncryptedQueryParam,
		AESKey:            base64.StdEncoding.EncodeToString([]byte(uploaded.AESKeyHex)),
		EncryptType:       1,
	}
}

func (t Target) validate(action string) error {
	if strings.TrimSpace(t.ToUserID) == "" {
		return fmt.Errorf("%s: toUserID is required", action)
	}
	if strings.TrimSpace(t.ContextToken) == "" {
		return fmt.Errorf("%s: contextToken is required", action)
	}
	return nil
}

func SetContextToken(accountID, userID, token string) {
	contextTokenStore.Lock()
	defer contextTokenStore.Unlock()
	contextTokenStore.values[accountID+":"+userID] = token
}

func GetContextToken(accountID, userID string) string {
	contextTokenStore.RLock()
	defer contextTokenStore.RUnlock()
	return contextTokenStore.values[accountID+":"+userID]
}

func IsMediaItem(item MessageItem) bool {
	return item.Type == MessageItemTypeImage ||
		item.Type == MessageItemTypeVideo ||
		item.Type == MessageItemTypeFile ||
		item.Type == MessageItemTypeVoice
}

func BodyFromItemList(items []MessageItem) string {
	for _, item := range items {
		if item.Type == MessageItemTypeText && item.TextItem != nil {
			text := item.TextItem.Text
			if item.RefMessage == nil {
				return text
			}
			if item.RefMessage.MessageItem != nil && IsMediaItem(*item.RefMessage.MessageItem) {
				return text
			}
			parts := make([]string, 0, 2)
			if item.RefMessage.Title != "" {
				parts = append(parts, item.RefMessage.Title)
			}
			if item.RefMessage.MessageItem != nil {
				if refBody := BodyFromItemList([]MessageItem{*item.RefMessage.MessageItem}); refBody != "" {
					parts = append(parts, refBody)
				}
			}
			if len(parts) == 0 {
				return text
			}
			return "[引用: " + strings.Join(parts, " | ") + "]\n" + text
		}
		if item.Type == MessageItemTypeVoice && item.VoiceItem != nil && item.VoiceItem.Text != "" {
			return item.VoiceItem.Text
		}
	}
	return ""
}

func WeixinMessageToContext(msg WeixinMessage, accountID string, opts *InboundMediaOptions) MessageContext {
	fromUserID := msg.FromUserID
	ctx := MessageContext{
		Body:          BodyFromItemList(msg.ItemList),
		From:          fromUserID,
		To:            fromUserID,
		AccountID:     accountID,
		OriginatingTo: fromUserID,
		MessageSID:    GenerateID("openclaw-weixin"),
		Timestamp:     msg.CreateTimeMS,
		Provider:      "openclaw-weixin",
		ChatType:      "direct",
		ContextToken:  msg.ContextToken,
	}
	if opts != nil {
		switch {
		case opts.DecryptedPicPath != "":
			ctx.MediaPath = opts.DecryptedPicPath
			ctx.MediaType = "image/*"
		case opts.DecryptedVideoPath != "":
			ctx.MediaPath = opts.DecryptedVideoPath
			ctx.MediaType = "video/mp4"
		case opts.DecryptedFilePath != "":
			ctx.MediaPath = opts.DecryptedFilePath
			ctx.MediaType = firstNonEmpty(opts.FileMediaType, "application/octet-stream")
		case opts.DecryptedVoicePath != "":
			ctx.MediaPath = opts.DecryptedVoicePath
			ctx.MediaType = firstNonEmpty(opts.VoiceMediaType, "audio/wav")
		}
	}
	return ctx
}

func GenerateID(prefix string) string {
	return fmt.Sprintf("%s:%d-%s", prefix, time.Now().UnixMilli(), randomHex(4))
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
