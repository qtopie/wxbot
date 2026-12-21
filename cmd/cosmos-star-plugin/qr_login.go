package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	wxclaw "github.com/qtopie/wxbot/pkg/wxclaw"
	"rsc.io/qr"
)

var (
	errQRSessionNotFound = errors.New("wxbot: qr login session not found")
	errQRSessionExpired  = errors.New("wxbot: qr login session expired")
)

type qrLoginState struct {
	Ticket        string
	QRCode        string
	QRCodeDataURL string
	QRContent     string
	Status        string // "wait", "confirmed", "expired", "error"
	AccountID     string
	UserID        string
	BotToken      string
	BaseURL       string
	Error         string
	ExpiresAt     time.Time
	applied       bool
}

type qrLoginManager struct {
	mu          sync.RWMutex
	sessions    map[string]*qrLoginState
	ttl         time.Duration
	httpClient  *http.Client
	onConfirmed func(*wxclaw.Account) error
	stopCh      chan struct{}
	stopOnce    sync.Once
}

func newQRLoginManager(onConfirmed func(*wxclaw.Account) error) *qrLoginManager {
	m := &qrLoginManager{
		sessions:    make(map[string]*qrLoginState),
		ttl:         5 * time.Minute,
		httpClient:  createDirectHTTPClient(),
		onConfirmed: onConfirmed,
		stopCh:      make(chan struct{}),
	}
	go m.cleanupLoop()
	return m
}

func (m *qrLoginManager) Close() {
	m.stopOnce.Do(func() {
		close(m.stopCh)
	})
}

func (m *qrLoginManager) Start(ctx context.Context, baseURL string) (*qrLoginState, error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	client := wxclaw.NewClient(wxclaw.Options{
		BaseURL:      baseURL,
		HTTPClient:   m.httpClient,
		Output:       io.Discard,
		QRSessionTTL: m.ttl,
	})

	loginSess, err := client.StartLogin(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("wxbot: start qr login: %w", err)
	}

	b := make([]byte, 12)
	_, _ = rand.Read(b)
	ticket := "wxqr_" + hex.EncodeToString(b)

	qrTarget := loginSess.QRContent
	if qrTarget == "" {
		qrTarget = loginSess.QRCode
	}
	var dataURL string
	if qrTarget != "" {
		if code, err := qr.Encode(qrTarget, qr.M); err == nil {
			dataURL = "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG())
		}
	}

	state := &qrLoginState{
		Ticket:        ticket,
		QRCode:        loginSess.QRCode,
		QRCodeDataURL: dataURL,
		QRContent:     loginSess.QRContent,
		Status:        "wait",
		BaseURL:       baseURL,
		ExpiresAt:     time.Now().Add(m.ttl),
	}

	m.mu.Lock()
	m.sessions[ticket] = state
	m.mu.Unlock()

	go m.waitLoop(client, loginSess, ticket)
	return state, nil
}

func (m *qrLoginManager) waitLoop(client *wxclaw.Client, loginSess *wxclaw.LoginSession, ticket string) {
	ctx, cancel := context.WithTimeout(context.Background(), m.ttl)
	defer cancel()

	acct, err := client.WaitLogin(ctx, loginSess, wxclaw.WaitOptions{
		Timeout: m.ttl,
		Output:  io.Discard,
	})

	var confirmedAcct *wxclaw.Account
	m.mu.Lock()
	state, ok := m.sessions[ticket]
	if ok {
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				state.Status = "expired"
			} else {
				state.Status = "error"
				state.Error = err.Error()
			}
		} else if acct != nil {
			state.Status = "confirmed"
			state.AccountID = acct.AccountID
			state.UserID = acct.UserID
			state.BotToken = acct.BotToken
			if acct.BaseURL != "" {
				state.BaseURL = acct.BaseURL
			}
			if !state.applied {
				state.applied = true
				confirmedAcct = acct
			}
		}
	}
	m.mu.Unlock()

	if confirmedAcct != nil && m.onConfirmed != nil {
		if err := m.onConfirmed(confirmedAcct); err != nil {
			m.mu.Lock()
			if s, exists := m.sessions[ticket]; exists {
				s.Status = "error"
				s.Error = err.Error()
			}
			m.mu.Unlock()
		}
	}
}

func (m *qrLoginManager) Poll(ticket string) (*qrLoginState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	state, ok := m.sessions[strings.TrimSpace(ticket)]
	if !ok {
		return nil, errQRSessionNotFound
	}
	if state.Status == "wait" && time.Now().After(state.ExpiresAt) {
		return nil, errQRSessionExpired
	}
	cp := *state
	return &cp, nil
}

func (m *qrLoginManager) cleanupLoop() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			now := time.Now()
			m.mu.Lock()
			for k, s := range m.sessions {
				if now.After(s.ExpiresAt.Add(time.Minute)) {
					delete(m.sessions, k)
				}
			}
			m.mu.Unlock()
		}
	}
}
