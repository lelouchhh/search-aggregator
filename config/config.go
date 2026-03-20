package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	DatabaseURL  string
	PollInterval time.Duration
	LogFile      string // путь к файлу логов, пусто = только stdout
	Telegram     TelegramConfig
	Ntfy         NtfyConfig
	Email        EmailConfig
	Filters      Filters
	SPFAApiKey   string // ключ для spfa.ru (cookies для Avito)
}

type TelegramConfig struct {
	BotToken string
	ChatID   int64
}

type NtfyConfig struct {
	Topic string // имя канала ntfy.sh, например "rent-spb-alerts"
}

type EmailConfig struct {
	SMTPAddr string // host:port, например "smtp.mail.yahoo.com:587"
	From     string // отправитель (email)
	Password string // app password
	To       string // получатель (email)
}

type Filters struct {
	// Common
	Rooms    []int   // 0=студия, 1=1-комн, etc. Empty = any
	PriceMin int64   // руб/мес, 0 = no limit
	PriceMax int64   // руб/мес, 0 = no limit
	AreaMin  float64 // м², 0 = no limit
	AreaMax  float64 // м², 0 = no limit

	// Floor
	FloorMin      int  // 0 = no limit
	FloorMax      int  // 0 = no limit
	FloorNotFirst bool
	FloorNotLast  bool

	// Source-specific
	CianRegions    []int  // 1=Москва, 2=СПб, 4593=Московская обл.
	AvitoSearchURL string // полный URL поиска из браузера, напр. https://www.avito.ru/moskva/kvartiry/sdam-ASgB...?s=104
}

func Load() (*Config, error) {
	cfg := &Config{}

	cfg.DatabaseURL = os.Getenv("DATABASE_URL")
	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}

	interval := getEnvOrDefault("POLL_INTERVAL", "5m")
	var err error
	cfg.PollInterval, err = time.ParseDuration(interval)
	if err != nil {
		return nil, fmt.Errorf("invalid POLL_INTERVAL: %w", err)
	}

	cfg.LogFile = os.Getenv("LOG_FILE")

	cfg.Telegram.BotToken = os.Getenv("TELEGRAM_BOT_TOKEN")
	cfg.Telegram.ChatID, _ = strconv.ParseInt(os.Getenv("TELEGRAM_CHAT_ID"), 10, 64)

	// Filters
	cfg.Filters.Rooms = parseInts(os.Getenv("ROOMS"))

	cfg.Filters.PriceMin, _ = strconv.ParseInt(os.Getenv("PRICE_MIN"), 10, 64)
	cfg.Filters.PriceMax, _ = strconv.ParseInt(os.Getenv("PRICE_MAX"), 10, 64)

	cfg.Filters.AreaMin, _ = strconv.ParseFloat(os.Getenv("AREA_MIN"), 64)
	cfg.Filters.AreaMax, _ = strconv.ParseFloat(os.Getenv("AREA_MAX"), 64)

	cfg.Filters.FloorMin, _ = strconv.Atoi(os.Getenv("FLOOR_MIN"))
	cfg.Filters.FloorMax, _ = strconv.Atoi(os.Getenv("FLOOR_MAX"))
	cfg.Filters.FloorNotFirst = os.Getenv("FLOOR_NOT_FIRST") == "true"
	cfg.Filters.FloorNotLast = os.Getenv("FLOOR_NOT_LAST") == "true"

	cianRegions := parseInts(os.Getenv("CIAN_REGIONS"))
	if len(cianRegions) == 0 {
		cianRegions = []int{1} // Москва по умолчанию
	}
	cfg.Filters.CianRegions = cianRegions

	cfg.Filters.AvitoSearchURL = os.Getenv("AVITO_SEARCH_URL")

	cfg.SPFAApiKey = os.Getenv("SPFA_API_KEY")

	// Ntfy
	cfg.Ntfy.Topic = os.Getenv("NTFY_TOPIC")

	// Email
	cfg.Email.SMTPAddr = getEnvOrDefault("SMTP_ADDR", "smtp.mail.yahoo.com:587")
	cfg.Email.From = os.Getenv("SMTP_FROM")
	cfg.Email.Password = os.Getenv("SMTP_PASSWORD")
	cfg.Email.To = os.Getenv("SMTP_TO")

	return cfg, nil
}

func getEnvOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func parseInts(s string) []int {
	if s == "" {
		return nil
	}
	var result []int
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if v, err := strconv.Atoi(p); err == nil {
			result = append(result, v)
		}
	}
	return result
}