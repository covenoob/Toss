package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Config holds runtime configuration loaded from environment variables.
type Config struct {
	Port            string
	DataDir         string
	GracePeriod     time.Duration
	IdleTTL         time.Duration
	EnableMDNS      bool
	MDNSName        string
	MaxTextBytes    int
	MaxFileBytes    int64
	MaxRooms        int
	MaxFilesPerRoom int
}

func (c Config) MDNSHost() string {
	if !c.EnableMDNS || c.MDNSName == "" {
		return ""
	}
	name := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(c.MDNSName)), ".local")
	if name == "" {
		return ""
	}
	return name + ".local"
}

func loadConfig() Config {
	return Config{
		Port:            getEnv("PORT", "8080"),
		DataDir:         getEnv("DATA_DIR", "/tmp/toss"),
		GracePeriod:     time.Duration(getEnvInt("GRACE_SECONDS", 5)) * time.Second,
		IdleTTL:         time.Duration(getEnvInt("IDLE_TTL_MINUTES", 120)) * time.Minute,
		EnableMDNS:      getEnvBool("ENABLE_MDNS", true),
		MDNSName:        getEnv("MDNS_NAME", "toss"),
		MaxTextBytes:    getEnvInt("MAX_TEXT_BYTES", 2*1024*1024),
		MaxFileBytes:    getEnvInt64("MAX_FILE_BYTES", 2*1024*1024*1024),
		MaxRooms:        getEnvInt("MAX_ROOMS", 100),
		MaxFilesPerRoom: getEnvInt("MAX_FILES_PER_ROOM", 50),
	}
}

func main() {
	cfg := loadConfig()

	rm := NewRoomManager(cfg.DataDir, cfg.GracePeriod, cfg.IdleTTL, cfg.MaxTextBytes, cfg.MaxRooms, cfg.MaxFilesPerRoom)
	srv, err := NewServer(rm, cfg)
	if err != nil {
		log.Fatalf("init server: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.EnableMDNS {
		startMDNS(ctx, cfg.MDNSName)
	}

	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		log.Printf("Toss listening on :%s (data=%s, grace=%v, idle_ttl=%v)", cfg.Port, cfg.DataDir, cfg.GracePeriod, cfg.IdleTTL)
		if host := cfg.MDNSHost(); host != "" {
			if cfg.Port == "80" {
				log.Printf("LAN URL: http://%s", host)
			} else {
				log.Printf("LAN URL: http://%s:%s", host, cfg.Port)
			}
		}
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
}

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return fallback
}

func getEnvInt64(key string, fallback int64) int64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			return n
		}
	}
	return fallback
}

func getEnvBool(key string, fallback bool) bool {
	if v := strings.TrimSpace(strings.ToLower(os.Getenv(key))); v != "" {
		return v == "1" || v == "true" || v == "yes" || v == "on"
	}
	return fallback
}
