package httpapi

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akbaroke/wa-gateway-go/internal/config"
	wa "github.com/akbaroke/wa-gateway-go/internal/whatsapp"
	qrcode "github.com/skip2/go-qrcode"
)

//go:embed web/*
var embeddedWeb embed.FS

type Server struct {
	cfg     config.Config
	manager *wa.Manager
	logger  *slog.Logger
	limiter *ipLimiter
}

func New(cfg config.Config, manager *wa.Manager, logger *slog.Logger) *Server {
	return &Server{cfg: cfg, manager: manager, logger: logger, limiter: newIPLimiter(300, time.Minute)}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)

	mux.Handle("GET /api/v1/sessions", s.apiAuth(http.HandlerFunc(s.listSessions)))
	mux.Handle("POST /api/v1/sessions", s.apiAuth(http.HandlerFunc(s.createSession)))
	mux.Handle("POST /api/v1/sessions/{name}/connect", s.apiAuth(http.HandlerFunc(s.connectSession)))
	mux.Handle("POST /api/v1/sessions/{name}/disconnect", s.apiAuth(http.HandlerFunc(s.disconnectSession)))
	mux.Handle("DELETE /api/v1/sessions/{name}", s.apiAuth(http.HandlerFunc(s.deleteSession)))
	mux.Handle("GET /api/v1/sessions/{name}/qr.png", s.apiAuth(http.HandlerFunc(s.sessionQR)))
	mux.Handle("POST /api/v1/messages/text", s.apiAuth(http.HandlerFunc(s.sendText)))
	mux.Handle("POST /api/v1/messages/image", s.apiAuth(http.HandlerFunc(s.sendImage)))
	mux.Handle("GET /api/v1/messages/recent", s.apiAuth(http.HandlerFunc(s.recentMessages)))

	webRoot, err := fs.Sub(embeddedWeb, "web")
	if err != nil {
		panic(err)
	}
	mux.Handle("/", s.adminAuth(http.FileServer(http.FS(webRoot))))

	return s.recoverMiddleware(s.securityHeaders(s.requestLogger(s.limiter.middleware(s.clientIP, mux))))
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"time":   time.Now().UTC(),
	})
}

func (s *Server) listSessions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"data": s.manager.List()})
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(w, r, &input, 32*1024); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	session, err := s.manager.CreateSession(r.Context(), input.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": session})
}

func (s *Server) connectSession(w http.ResponseWriter, r *http.Request) {
	session, err := s.manager.Connect(r.Context(), r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": session})
}

func (s *Server) disconnectSession(w http.ResponseWriter, r *http.Request) {
	session, err := s.manager.Disconnect(r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": session})
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	if err := s.manager.DeleteSession(r.Context(), r.PathValue("name")); err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "session deleted and logged out"})
}

func (s *Server) sessionQR(w http.ResponseWriter, r *http.Request) {
	code, err := s.manager.QRCode(r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	png, err := qrcode.Encode(code, qrcode.Medium, 320)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(png)
}

func (s *Server) sendText(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Session string `json:"session"`
		To      string `json:"to"`
		Text    string `json:"text"`
	}
	if err := decodeJSON(w, r, &input, 64*1024); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := contextWithTimeout(r, 45*time.Second)
	defer cancel()
	messageID, err := s.manager.SendText(ctx, input.Session, input.To, input.Text)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"message_id": messageID,
	})
}

func (s *Server) sendImage(w http.ResponseWriter, r *http.Request) {
	maxBody := s.cfg.MaxImageBytes + 1024*1024
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseMultipartForm(maxBody); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("invalid multipart form or image too large"))
		return
	}
	file, header, err := r.FormFile("image")
	if err != nil {
		writeError(w, http.StatusBadRequest, errors.New("image field is required"))
		return
	}
	defer file.Close()

	image, mimeType, err := readImage(file, header, s.cfg.MaxImageBytes)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := contextWithTimeout(r, 90*time.Second)
	defer cancel()
	messageID, err := s.manager.SendImage(
		ctx,
		r.FormValue("session"),
		r.FormValue("to"),
		r.FormValue("caption"),
		mimeType,
		image,
	)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"message_id": messageID,
		"mime_type":  mimeType,
	})
}

func (s *Server) recentMessages(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	logs, err := s.manager.RecentMessages(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": logs})
}

func readImage(file multipart.File, header *multipart.FileHeader, max int64) ([]byte, string, error) {
	limited := io.LimitReader(file, max+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, "", fmt.Errorf("read image: %w", err)
	}
	if int64(len(data)) > max {
		return nil, "", errors.New("image exceeds configured size limit")
	}
	if len(data) < 12 {
		return nil, "", errors.New("invalid image")
	}
	mimeType := http.DetectContentType(data[:min(len(data), 512)])
	allowed := map[string]bool{
		"image/jpeg": true,
		"image/png":  true,
		"image/webp": true,
		"image/gif":  true,
	}
	if !allowed[mimeType] {
		return nil, "", fmt.Errorf("unsupported image type %q for %s", mimeType, header.Filename)
	}
	return data, mimeType, nil
}

func (s *Server) apiAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided := strings.TrimSpace(r.Header.Get("X-API-Key"))
		if provided == "" {
			provided = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		if secureEqual(provided, s.cfg.APIKey) || s.validBasicAuth(r) {
			next.ServeHTTP(w, r)
			return
		}
		writeError(w, http.StatusUnauthorized, errors.New("invalid API credentials"))
	})
}

func (s *Server) adminAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.validBasicAuth(r) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="WA Gateway Admin", charset="UTF-8"`)
		writeError(w, http.StatusUnauthorized, errors.New("admin login required"))
	})
}

func (s *Server) validBasicAuth(r *http.Request) bool {
	username, password, ok := r.BasicAuth()
	return ok && secureEqual(username, s.cfg.AdminUsername) && secureEqual(password, s.cfg.AdminPassword)
}

func secureEqual(a, b string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		s.logger.Info("http request", "method", r.Method, "path", r.URL.Path, "remote", s.clientIP(r), "duration", time.Since(start))
	})
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				s.logger.Error("panic recovered", "error", recovered)
				writeError(w, http.StatusInternalServerError, errors.New("internal server error"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxyHeaders {
		if forwarded := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); forwarded != "" {
			return forwarded
		}
		if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
			return realIP
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, max int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return errors.New("request body must contain one JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{
		"success": false,
		"error":   err.Error(),
	})
}

func contextWithTimeout(r *http.Request, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), timeout)
}

type ipLimiter struct {
	mu       sync.Mutex
	limit    int
	window   time.Duration
	visitors map[string]*visitor
}

type visitor struct {
	count int
	reset time.Time
}

func newIPLimiter(limit int, window time.Duration) *ipLimiter {
	return &ipLimiter{limit: limit, window: window, visitors: make(map[string]*visitor)}
}

func (l *ipLimiter) middleware(clientIP func(*http.Request) string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := clientIP(r)
		now := time.Now()
		l.mu.Lock()
		v := l.visitors[host]
		if v == nil || now.After(v.reset) {
			v = &visitor{count: 0, reset: now.Add(l.window)}
			l.visitors[host] = v
		}
		v.count++
		allowed := v.count <= l.limit
		l.mu.Unlock()
		if !allowed {
			writeError(w, http.StatusTooManyRequests, errors.New("too many requests"))
			return
		}
		next.ServeHTTP(w, r)
	})
}
