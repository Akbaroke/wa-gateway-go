package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	AppEnv            string
	HTTPAddr          string
	DatabaseURL       string
	APIKey            string
	AdminUsername     string
	AdminPassword     string
	MaxImageBytes     int64
	TrustProxyHeaders bool
	LogLevel          string
}

func Load() (Config, error) {
	_ = loadDotEnv(".env")

	cfg := Config{
		AppEnv:            getenv("APP_ENV", "development"),
		HTTPAddr:          getenv("HTTP_ADDR", "127.0.0.1:8080"),
		DatabaseURL:       os.Getenv("DATABASE_URL"),
		APIKey:            os.Getenv("API_KEY"),
		AdminUsername:     getenv("ADMIN_USERNAME", "admin"),
		AdminPassword:     os.Getenv("ADMIN_PASSWORD"),
		MaxImageBytes:     getenvInt64("MAX_IMAGE_BYTES", 8*1024*1024),
		TrustProxyHeaders: getenvBool("TRUST_PROXY_HEADERS", false),
		LogLevel:          strings.ToUpper(getenv("LOG_LEVEL", "INFO")),
	}

	var missing []string
	if cfg.DatabaseURL == "" {
		missing = append(missing, "DATABASE_URL")
	}
	if len(cfg.APIKey) < 32 {
		missing = append(missing, "API_KEY (minimum 32 characters)")
	}
	if len(cfg.AdminPassword) < 12 {
		missing = append(missing, "ADMIN_PASSWORD (minimum 12 characters)")
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(missing, ", "))
	}
	if cfg.MaxImageBytes < 1024 || cfg.MaxImageBytes > 25*1024*1024 {
		return Config{}, errors.New("MAX_IMAGE_BYTES must be between 1 KiB and 25 MiB")
	}
	return cfg, nil
}

func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if key != "" {
			if _, exists := os.LookupEnv(key); !exists {
				_ = os.Setenv(key, value)
			}
		}
	}
	return scanner.Err()
}

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func getenvInt64(key string, fallback int64) int64 {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func getenvBool(key string, fallback bool) bool {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return parsed
}
