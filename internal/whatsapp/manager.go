package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

var (
	sessionNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{3,50}$`)
	phonePattern       = regexp.MustCompile(`^[0-9]{8,15}$`)
)

type SessionSnapshot struct {
	Name      string    `json:"name"`
	JID       string    `json:"jid,omitempty"`
	Status    string    `json:"status"`
	Connected bool      `json:"connected"`
	LoggedIn  bool      `json:"logged_in"`
	HasQR     bool      `json:"has_qr"`
	LastError string    `json:"last_error,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type MessageLog struct {
	ID                int64     `json:"id"`
	SessionName       string    `json:"session_name"`
	Recipient         string    `json:"recipient"`
	MessageType       string    `json:"message_type"`
	Status            string    `json:"status"`
	WhatsAppMessageID string    `json:"whatsapp_message_id,omitempty"`
	ErrorMessage      string    `json:"error_message,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
}

type managedSession struct {
	opMu      sync.Mutex
	mu        sync.RWMutex
	name      string
	client    *whatsmeow.Client
	qrCode    string
	status    string
	lastError string
	createdAt time.Time
	updatedAt time.Time
	qrCancel  context.CancelFunc
}

type Manager struct {
	mu        sync.RWMutex
	db        *sql.DB
	container *sqlstore.Container
	sessions  map[string]*managedSession
	logger    waLog.Logger
}

func NewManager(ctx context.Context, db *sql.DB, logLevel string) (*Manager, error) {
	dbLog := waLog.Stdout("WhatsmeowDB", logLevel, true)
	container := sqlstore.NewWithDB(db, "postgres", dbLog)
	if err := container.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("upgrade whatsmeow schema: %w", err)
	}

	m := &Manager{
		db:        db,
		container: container,
		sessions:  make(map[string]*managedSession),
		logger:    waLog.Stdout("WhatsApp", logLevel, true),
	}
	if err := m.loadExisting(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) loadExisting(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `
		SELECT name, device_jid, status, COALESCE(last_error, ''), created_at, updated_at
		FROM wa_gateway_sessions
		ORDER BY created_at
	`)
	if err != nil {
		return fmt.Errorf("load sessions: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var name, status, lastError string
		var jidText sql.NullString
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&name, &jidText, &status, &lastError, &createdAt, &updatedAt); err != nil {
			return fmt.Errorf("scan session: %w", err)
		}
		if !jidText.Valid || jidText.String == "" {
			m.sessions[name] = &managedSession{
				name: name, status: status, lastError: lastError,
				createdAt: createdAt, updatedAt: updatedAt,
			}
			continue
		}
		jid, err := types.ParseJID(jidText.String)
		if err != nil {
			_ = m.updateState(ctx, name, "error", "invalid stored device JID")
			continue
		}
		device, err := m.container.GetDevice(ctx, jid)
		if err != nil || device == nil {
			_ = m.updateState(ctx, name, "logged_out", "whatsmeow device not found")
			continue
		}
		ms := &managedSession{
			name:      name,
			client:    whatsmeow.NewClient(device, m.logger),
			status:    status,
			lastError: lastError,
			createdAt: createdAt,
			updatedAt: updatedAt,
		}
		m.registerEvents(ms)
		m.sessions[name] = ms
		go m.connectBackground(ms)
	}
	return rows.Err()
}

func (m *Manager) CreateSession(ctx context.Context, name string) (SessionSnapshot, error) {
	name = strings.TrimSpace(name)
	if !sessionNamePattern.MatchString(name) {
		return SessionSnapshot{}, errors.New("session name must be 3-50 characters: letters, numbers, dash or underscore")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.sessions[name]; exists {
		return SessionSnapshot{}, errors.New("session already exists")
	}

	var exists bool
	if err := m.db.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM wa_gateway_sessions WHERE name=$1)", name,
	).Scan(&exists); err != nil {
		return SessionSnapshot{}, fmt.Errorf("check session: %w", err)
	}
	if exists {
		return SessionSnapshot{}, errors.New("session already exists")
	}

	now := time.Now()
	if _, err := m.db.ExecContext(ctx, `
		INSERT INTO wa_gateway_sessions(name, status, created_at, updated_at)
		VALUES($1, 'pending', $2, $2)
	`, name, now); err != nil {
		return SessionSnapshot{}, fmt.Errorf("create session record: %w", err)
	}

	ms := &managedSession{name: name, status: "pending", createdAt: now, updatedAt: now}
	m.sessions[name] = ms
	if err := m.startQRLocked(ms); err != nil {
		ms.setError(err)
		_ = m.updateState(context.Background(), name, "error", err.Error())
		return ms.snapshot(), err
	}
	return ms.snapshot(), nil
}

func (m *Manager) startQRLocked(ms *managedSession) error {
	ms.opMu.Lock()
	defer ms.opMu.Unlock()

	ms.mu.Lock()
	if ms.qrCancel != nil {
		ms.qrCancel()
	}
	if ms.client != nil {
		ms.client.Disconnect()
	}
	device := m.container.NewDevice()
	client := whatsmeow.NewClient(device, m.logger)
	ms.client = client
	ms.qrCode = ""
	ms.status = "connecting"
	ms.lastError = ""
	ms.updatedAt = time.Now()
	qrCtx, cancel := context.WithCancel(context.Background())
	ms.qrCancel = cancel
	ms.mu.Unlock()

	m.registerEvents(ms)
	qrChan, err := client.GetQRChannel(qrCtx)
	if err != nil {
		cancel()
		return fmt.Errorf("create QR channel: %w", err)
	}
	if err := client.Connect(); err != nil {
		cancel()
		return fmt.Errorf("connect WhatsApp: %w", err)
	}

	go m.consumeQR(ms, client, qrChan)
	return nil
}

func (m *Manager) consumeQR(ms *managedSession, client *whatsmeow.Client, qrChan <-chan whatsmeow.QRChannelItem) {
	for evt := range qrChan {
		ms.mu.RLock()
		isCurrent := ms.client == client
		ms.mu.RUnlock()
		if !isCurrent {
			return
		}
		switch evt.Event {
		case "code":
			ms.mu.Lock()
			ms.qrCode = evt.Code
			ms.status = "scan_qr"
			ms.updatedAt = time.Now()
			ms.mu.Unlock()
			_ = m.updateState(context.Background(), ms.name, "scan_qr", "")
		case "success":
			ms.mu.Lock()
			ms.qrCode = ""
			ms.status = "connected"
			ms.updatedAt = time.Now()
			var jid string
			if ms.client != nil && ms.client.Store.ID != nil {
				jid = ms.client.Store.ID.String()
			}
			ms.mu.Unlock()
			if jid != "" {
				_ = m.persistSessionJID(context.Background(), ms.name, jid)
			} else {
				_ = m.updateState(context.Background(), ms.name, "connected", "")
			}
		default:
			if strings.HasPrefix(evt.Event, "err") || evt.Event == "timeout" {
				message := evt.Event
				if evt.Error != nil {
					message = evt.Error.Error()
				}
				ms.setError(errors.New(message))
				_ = m.updateState(context.Background(), ms.name, "qr_expired", message)
			}
		}
	}
}

func (m *Manager) registerEvents(ms *managedSession) {
	ms.mu.RLock()
	client := ms.client
	ms.mu.RUnlock()
	if client == nil {
		return
	}
	client.AddEventHandler(func(evt any) {
		ms.mu.RLock()
		isCurrent := ms.client == client
		ms.mu.RUnlock()
		if !isCurrent {
			return
		}
		switch evt.(type) {
		case *events.Connected:
			ms.mu.Lock()
			ms.status = "connected"
			ms.lastError = ""
			ms.updatedAt = time.Now()
			var jid string
			if ms.client != nil && ms.client.Store.ID != nil {
				jid = ms.client.Store.ID.String()
			}
			ms.mu.Unlock()
			if jid != "" {
				_ = m.persistSessionJID(context.Background(), ms.name, jid)
			} else {
				_ = m.updateState(context.Background(), ms.name, "connected", "")
			}
		case *events.Disconnected:
			ms.mu.Lock()
			if ms.client != nil && ms.client.IsLoggedIn() {
				ms.status = "disconnected"
			}
			ms.updatedAt = time.Now()
			ms.mu.Unlock()
			_ = m.updateState(context.Background(), ms.name, "disconnected", "")
		case *events.LoggedOut:
			ms.mu.Lock()
			ms.status = "logged_out"
			ms.qrCode = ""
			ms.updatedAt = time.Now()
			ms.mu.Unlock()
			_ = m.updateState(context.Background(), ms.name, "logged_out", "WhatsApp session logged out")
		}
	})
}

func (m *Manager) connectBackground(ms *managedSession) {
	ms.mu.RLock()
	client := ms.client
	ms.mu.RUnlock()
	if client == nil || client.IsConnected() {
		return
	}
	if err := client.Connect(); err != nil {
		ms.setError(err)
		_ = m.updateState(context.Background(), ms.name, "error", err.Error())
	}
}

func (m *Manager) Connect(ctx context.Context, name string) (SessionSnapshot, error) {
	ms, err := m.get(name)
	if err != nil {
		return SessionSnapshot{}, err
	}

	ms.mu.RLock()
	client := ms.client
	pending := client == nil || client.Store.ID == nil
	ms.mu.RUnlock()
	if pending {
		if err := m.startQRLocked(ms); err != nil {
			return ms.snapshot(), err
		}
		return ms.snapshot(), nil
	}
	if !client.IsConnected() {
		if err := client.Connect(); err != nil {
			ms.setError(err)
			return ms.snapshot(), err
		}
	}
	return ms.snapshot(), nil
}

func (m *Manager) Disconnect(name string) (SessionSnapshot, error) {
	ms, err := m.get(name)
	if err != nil {
		return SessionSnapshot{}, err
	}
	ms.mu.RLock()
	client := ms.client
	ms.mu.RUnlock()
	if client != nil {
		client.Disconnect()
	}
	ms.mu.Lock()
	ms.status = "disconnected"
	ms.updatedAt = time.Now()
	ms.mu.Unlock()
	_ = m.updateState(context.Background(), name, "disconnected", "")
	return ms.snapshot(), nil
}

func (m *Manager) DeleteSession(ctx context.Context, name string) error {
	m.mu.Lock()
	ms, exists := m.sessions[name]
	if exists {
		delete(m.sessions, name)
	}
	m.mu.Unlock()
	if !exists {
		return errors.New("session not found")
	}

	ms.mu.Lock()
	if ms.qrCancel != nil {
		ms.qrCancel()
	}
	client := ms.client
	ms.mu.Unlock()
	if client != nil {
		if client.Store.ID != nil {
			logoutCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			_ = client.Logout(logoutCtx)
			cancel()
		} else {
			client.Disconnect()
		}
	}
	_, err := m.db.ExecContext(ctx, "DELETE FROM wa_gateway_sessions WHERE name=$1", name)
	return err
}

func (m *Manager) List() []SessionSnapshot {
	m.mu.RLock()
	list := make([]SessionSnapshot, 0, len(m.sessions))
	for _, ms := range m.sessions {
		list = append(list, ms.snapshot())
	}
	m.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	return list
}

func (m *Manager) QRCode(name string) (string, error) {
	ms, err := m.get(name)
	if err != nil {
		return "", err
	}
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	if ms.qrCode == "" {
		return "", errors.New("QR code is not available")
	}
	return ms.qrCode, nil
}

func (m *Manager) SendText(ctx context.Context, sessionName, recipient, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 4096 {
		return "", errors.New("text must contain 1-4096 characters")
	}
	client, normalized, err := m.readyClient(ctx, sessionName, recipient)
	if err != nil {
		m.logMessage(ctx, sessionName, normalizedOrOriginal(normalized, recipient), "text", "failed", "", err.Error())
		return "", err
	}

	jid := types.NewJID(normalized, types.DefaultUserServer)
	resp, err := client.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(text)})
	if err != nil {
		m.logMessage(ctx, sessionName, normalized, "text", "failed", "", err.Error())
		return "", fmt.Errorf("send WhatsApp text: %w", err)
	}
	m.logMessage(ctx, sessionName, normalized, "text", "sent", resp.ID, "")
	return resp.ID, nil
}

func (m *Manager) SendImage(ctx context.Context, sessionName, recipient, caption, mimeType string, image []byte) (string, error) {
	client, normalized, err := m.readyClient(ctx, sessionName, recipient)
	if err != nil {
		m.logMessage(ctx, sessionName, normalizedOrOriginal(normalized, recipient), "image", "failed", "", err.Error())
		return "", err
	}
	if len(image) == 0 {
		return "", errors.New("image is empty")
	}

	upload, err := client.Upload(ctx, image, whatsmeow.MediaImage)
	if err != nil {
		m.logMessage(ctx, sessionName, normalized, "image", "failed", "", err.Error())
		return "", fmt.Errorf("upload image to WhatsApp: %w", err)
	}

	jid := types.NewJID(normalized, types.DefaultUserServer)
	imageMessage := &waE2E.ImageMessage{
		Caption:       proto.String(strings.TrimSpace(caption)),
		Mimetype:      proto.String(mimeType),
		URL:           proto.String(upload.URL),
		DirectPath:    proto.String(upload.DirectPath),
		MediaKey:      upload.MediaKey,
		FileEncSHA256: upload.FileEncSHA256,
		FileSHA256:    upload.FileSHA256,
		FileLength:    proto.Uint64(upload.FileLength),
	}
	resp, err := client.SendMessage(ctx, jid, &waE2E.Message{ImageMessage: imageMessage})
	if err != nil {
		m.logMessage(ctx, sessionName, normalized, "image", "failed", "", err.Error())
		return "", fmt.Errorf("send WhatsApp image: %w", err)
	}
	m.logMessage(ctx, sessionName, normalized, "image", "sent", resp.ID, "")
	return resp.ID, nil
}

func (m *Manager) RecentMessages(ctx context.Context, limit int) ([]MessageLog, error) {
	if limit < 1 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	rows, err := m.db.QueryContext(ctx, `
		SELECT id, session_name, recipient, message_type, status,
		       COALESCE(whatsapp_message_id, ''), COALESCE(error_message, ''), created_at
		FROM wa_gateway_message_logs
		ORDER BY created_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	logs := make([]MessageLog, 0, limit)
	for rows.Next() {
		var item MessageLog
		if err := rows.Scan(&item.ID, &item.SessionName, &item.Recipient, &item.MessageType,
			&item.Status, &item.WhatsAppMessageID, &item.ErrorMessage, &item.CreatedAt); err != nil {
			return nil, err
		}
		logs = append(logs, item)
	}
	return logs, rows.Err()
}

func (m *Manager) readyClient(ctx context.Context, sessionName, recipient string) (*whatsmeow.Client, string, error) {
	normalized := normalizePhone(recipient)
	if !phonePattern.MatchString(normalized) {
		return nil, normalized, errors.New("recipient must be an international number without +, spaces or leading 0")
	}
	ms, err := m.get(sessionName)
	if err != nil {
		return nil, normalized, err
	}
	ms.mu.RLock()
	client := ms.client
	ms.mu.RUnlock()
	if client == nil || !client.IsLoggedIn() {
		return nil, normalized, errors.New("session is not logged in")
	}
	if !client.IsConnected() {
		if err := client.Connect(); err != nil {
			return nil, normalized, fmt.Errorf("reconnect session: %w", err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for !client.IsConnected() && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return nil, normalized, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		if !client.IsConnected() {
			return nil, normalized, errors.New("session reconnect timeout")
		}
	}
	return client, normalized, nil
}

func (m *Manager) get(name string) (*managedSession, error) {
	m.mu.RLock()
	ms, exists := m.sessions[name]
	m.mu.RUnlock()
	if !exists {
		return nil, errors.New("session not found")
	}
	return ms, nil
}

func (m *Manager) persistSessionJID(ctx context.Context, name, jid string) error {
	_, err := m.db.ExecContext(ctx, `
		UPDATE wa_gateway_sessions
		SET device_jid=$2, status='connected', last_error=NULL, updated_at=NOW()
		WHERE name=$1
	`, name, jid)
	return err
}

func (m *Manager) updateState(ctx context.Context, name, status, lastError string) error {
	_, err := m.db.ExecContext(ctx, `
		UPDATE wa_gateway_sessions
		SET status=$2, last_error=NULLIF($3, ''), updated_at=NOW()
		WHERE name=$1
	`, name, status, lastError)
	return err
}

func (m *Manager) logMessage(ctx context.Context, session, recipient, kind, status, messageID, errorMessage string) {
	_, _ = m.db.ExecContext(ctx, `
		INSERT INTO wa_gateway_message_logs
		(session_name, recipient, message_type, status, whatsapp_message_id, error_message)
		VALUES($1, $2, $3, $4, NULLIF($5, ''), NULLIF($6, ''))
	`, session, recipient, kind, status, messageID, errorMessage)
}

func (ms *managedSession) snapshot() SessionSnapshot {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	var jid string
	connected, loggedIn := false, false
	if ms.client != nil {
		connected = ms.client.IsConnected()
		loggedIn = ms.client.IsLoggedIn()
		if ms.client.Store.ID != nil {
			jid = ms.client.Store.ID.String()
		}
	}
	status := ms.status
	if connected {
		status = "connected"
	} else if loggedIn && status == "connected" {
		status = "disconnected"
	}
	return SessionSnapshot{
		Name:      ms.name,
		JID:       jid,
		Status:    status,
		Connected: connected,
		LoggedIn:  loggedIn,
		HasQR:     ms.qrCode != "",
		LastError: ms.lastError,
		CreatedAt: ms.createdAt,
		UpdatedAt: ms.updatedAt,
	}
}

func (ms *managedSession) setError(err error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.status = "error"
	ms.lastError = err.Error()
	ms.updatedAt = time.Now()
}

func normalizePhone(value string) string {
	replacer := strings.NewReplacer("+", "", " ", "", "-", "", "(", "", ")", "")
	return replacer.Replace(strings.TrimSpace(value))
}

func normalizedOrOriginal(normalized, original string) string {
	if normalized != "" {
		return normalized
	}
	return original
}
