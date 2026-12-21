package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Token string
	// CaptchaStageInterval — пауза между сообщениями серии капчи (и серии
	// напоминаний «ответь на приветствие»). Вся серия = одна попытка.
	CaptchaStageInterval time.Duration
	MaxAttempts          int
	LogLevel             slog.Level
	AllowedChats         map[int64]struct{} // nil = разрешены все
	DBPath               string
	NewcomerDays         int
	SilentAnnounceDays   int                // 0 = выключено
	OwnerIDs             map[int64]struct{} // ID пользователей Telegram с правами суперадмина
	LogFile              string             // пусто = только stdout; задано = дублировать в файл (для команды /logs)
	CaptchaDelay         time.Duration      // пауза между вступлением и отправкой капчи
	DailyStatsUTCHour    int                // час суток (UTC), в который/после которого постятся ежедневные дайджесты
	GroqAPIKey           string             // пусто = Groq выключен
	GroqModel            string             // пусто = groq.DefaultModel
	GeminiAPIKey         string             // пусто = Gemini выключен
	GeminiModel          string             // пусто = gemini.DefaultModel
	GigaChatAuthKey      string             // пусто = GigaChat выключен
	GigaChatScope        string             // пусто = gigachat.DefaultScope
	GigaChatModel        string             // пусто = gigachat.DefaultModel
	CloudflareAccountID  string
	CloudflareAPIToken   string
	CloudflareModel      string
	ZAIAPIKey            string
	ZAIModel             string
	VercelAPIKey         string
	VercelModel          string
	OpenRouterAPIKey     string
	OpenRouterModel      string
	AIProviderOrder      []string // порядок цепочки ИИ-провайдеров; пусто = по умолчанию

	// Расширенный сбор статистики: хранить ли текстовый след всех сообщений
	// обслуживаемых чатов (таблица messages + дневные zstd-архивы). Выключено
	// по умолчанию — включается явно на проде.
	MessageCaptureEnabled bool
	// ArchiveDir — каталог дневных zstd-архивов; пусто = рядом с БД
	// (filepath.Dir(DBPath)/archive). Создаётся при старте.
	ArchiveDir string
	// ArchiveHotDays — сколько дней текст держится «горячим» в SQLite,
	// прежде чем архиватор упакует день в zstd и удалит hot-строки.
	// Это окно БЫСТРОГО доступа, а НЕ срок хранения: сами дневные архивы
	// не удаляются никогда (удаление/пурж — ручная операция на VDS).
	ArchiveHotDays int

	// ReplyWatchEnabled — отслеживать ли удаление/правку осмысленного ответа
	// на «приветствие с ответом» (проба copyMessage через 1/5/15/60 минут).
	// По умолчанию включено.
	ReplyWatchEnabled bool
	// ReplyWatchChatID — служебный чат, куда проба копирует сообщение перед
	// немедленным удалением. 0 = ЛС владельца (низший по id из OWNER_IDS).
	ReplyWatchChatID int64
}

func Load() (*Config, error) {
	token := os.Getenv("BOT_TOKEN")
	if token == "" {
		return nil, errors.New("BOT_TOKEN is not set")
	}

	// 2 мин на сообщение серии: у молчуна три шанса (итог до ~6 мин),
	// а не один 30-секундный, как до серий.
	stageMinutes, err := parseInt("CAPTCHA_STAGE_MINUTES", 2)
	if err != nil {
		return nil, err
	}
	if stageMinutes <= 0 {
		return nil, errors.New("CAPTCHA_STAGE_MINUTES must be >= 1")
	}
	if int64(stageMinutes) > math.MaxInt64/int64(time.Minute) {
		return nil, fmt.Errorf("CAPTCHA_STAGE_MINUTES: %d is too large", stageMinutes)
	}

	maxAttempts, err := parseInt("MAX_ATTEMPTS", 3)
	if err != nil {
		return nil, err
	}
	if maxAttempts <= 0 {
		return nil, errors.New("MAX_ATTEMPTS must be > 0")
	}

	logLevel, err := parseLogLevel("LOG_LEVEL", slog.LevelInfo)
	if err != nil {
		return nil, err
	}

	allowedChats, err := parseChatIDs("ALLOWED_CHATS")
	if err != nil {
		return nil, err
	}

	dbPath := os.Getenv("DB_PATH")
	if dbPath == "" {
		dbPath = "bot.db"
	}

	newcomerDays, err := parseInt("NEWCOMER_DAYS", 7)
	if err != nil {
		return nil, err
	}
	if newcomerDays <= 0 {
		return nil, errors.New("NEWCOMER_DAYS must be > 0")
	}

	silentDays, err := parseInt("SILENT_ANNOUNCE_DAYS", 30)
	if err != nil {
		return nil, err
	}
	if silentDays < 0 {
		return nil, errors.New("SILENT_ANNOUNCE_DAYS must be >= 0 (0 disables announcements)")
	}

	ownerIDs, err := parseChatIDs("OWNER_IDS")
	if err != nil {
		return nil, err
	}

	// 3000: с 2000 эфемерная капча (ephemeral_enabled) стабильно попадала в
	// гонку отрисовки клиента — вживую в открывающуюся ленту эфемерное
	// сообщение не подклеивается, только при переоткрытии чата.
	captchaDelay, err := parseDuration("CAPTCHA_DELAY_MS", 3000*time.Millisecond, time.Millisecond)
	if err != nil {
		return nil, err
	}
	if captchaDelay < 0 {
		return nil, errors.New("CAPTCHA_DELAY_MS must be >= 0")
	}

	digestHour, err := parseInt("DAILY_STATS_UTC_HOUR", 6) // 06:00 UTC ≈ 09:00 MSK
	if err != nil {
		return nil, err
	}
	if digestHour < 0 || digestHour > 23 {
		return nil, errors.New("DAILY_STATS_UTC_HOUR must be 0..23")
	}

	account := strings.TrimSpace(os.Getenv("CLOUDFLARE_ACCOUNT_ID"))
	cfToken := strings.TrimSpace(os.Getenv("CLOUDFLARE_API_TOKEN"))
	if account != "" || cfToken != "" {
		if _, err := hex.DecodeString(account); err != nil || len(account) != 32 || cfToken == "" {
			return nil, errors.New("both CLOUDFLARE_ACCOUNT_ID (32 hex characters) and CLOUDFLARE_API_TOKEN are required for Cloudflare")
		}
	}
	aiOrder, err := parseAIProviderOrder(os.Getenv("AI_PROVIDER_ORDER"))
	if err != nil {
		return nil, err
	}

	// Расширенный сбор статистики: захват выключен по умолчанию (осознанное
	// включение на проде), окно удержания горячего текста — 7 дней.
	messageCapture, err := parseBool("MESSAGE_CAPTURE_ENABLED", false)
	if err != nil {
		return nil, err
	}
	archiveHotDays, err := parseInt("MESSAGE_ARCHIVE_HOT_DAYS", 7)
	if err != nil {
		return nil, err
	}
	if archiveHotDays < 0 {
		return nil, errors.New("MESSAGE_ARCHIVE_HOT_DAYS must be >= 0 (0 archives every elapsed day)")
	}

	// Отслеживание ответа на «приветствие с ответом»: по умолчанию включено,
	// служебный чат для проб задаётся явно (пусто = ЛС владельца).
	replyWatchEnabled, err := parseBool("REPLY_WATCH_ENABLED", true)
	if err != nil {
		return nil, err
	}
	var replyWatchChatID int64
	if raw := strings.TrimSpace(os.Getenv("REPLY_WATCH_CHAT_ID")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid REPLY_WATCH_CHAT_ID %q: %w", raw, err)
		}
		if id == 0 {
			return nil, errors.New("REPLY_WATCH_CHAT_ID must be non-zero (omit it for owner DM)")
		}
		replyWatchChatID = id
	}

	return &Config{
		Token:                token,
		CaptchaStageInterval: time.Duration(stageMinutes) * time.Minute,
		MaxAttempts:          maxAttempts,
		LogLevel:             logLevel,
		AllowedChats:         allowedChats,
		DBPath:               dbPath,
		NewcomerDays:         newcomerDays,
		SilentAnnounceDays:   silentDays,
		OwnerIDs:             ownerIDs,
		LogFile:              os.Getenv("LOG_FILE"),
		CaptchaDelay:         captchaDelay,
		DailyStatsUTCHour:    digestHour,
		GroqAPIKey:           os.Getenv("GROQ_API_KEY"),
		GroqModel:            os.Getenv("GROQ_MODEL"),
		GeminiAPIKey:         os.Getenv("GEMINI_API_KEY"),
		GeminiModel:          os.Getenv("GEMINI_MODEL"),
		GigaChatAuthKey:      os.Getenv("GIGACHAT_AUTH_KEY"),
		GigaChatScope:        os.Getenv("GIGACHAT_SCOPE"),
		GigaChatModel:        os.Getenv("GIGACHAT_MODEL"),
		CloudflareAccountID:  account,
		CloudflareAPIToken:   cfToken,
		CloudflareModel:      strings.TrimSpace(os.Getenv("CLOUDFLARE_MODEL")),
		ZAIAPIKey:            strings.TrimSpace(os.Getenv("ZAI_API_KEY")),
		ZAIModel:             strings.TrimSpace(os.Getenv("ZAI_MODEL")),
		VercelAPIKey:         strings.TrimSpace(os.Getenv("VERCEL_AI_API_KEY")),
		VercelModel:          strings.TrimSpace(os.Getenv("VERCEL_AI_MODEL")),
		OpenRouterAPIKey:     strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")),
		OpenRouterModel:      strings.TrimSpace(os.Getenv("OPENROUTER_MODEL")),
		AIProviderOrder:      aiOrder,

		MessageCaptureEnabled: messageCapture,
		ArchiveDir:            os.Getenv("ARCHIVE_DIR"),
		ArchiveHotDays:        archiveHotDays,
		ReplyWatchEnabled:     replyWatchEnabled,
		ReplyWatchChatID:      replyWatchChatID,
	}, nil
}

// DefaultAIProviders — порядок цепочки ИИ-провайдеров при пустом AI_PROVIDER_ORDER.
var DefaultAIProviders = []string{"groq", "gigachat", "cloudflare", "openrouter", "gemini", "zai", "vercel"}

// parseAIProviderOrder читает AI_PROVIDER_ORDER: строгий комма-список имён
// из DefaultAIProviders. Пустая строка = дефолт; неизвестное имя или дубликат —
// ошибка (опечатка в env не должна молча менять цепочку фолбеков).
func parseAIProviderOrder(v string) ([]string, error) {
	if strings.TrimSpace(v) == "" {
		return append([]string(nil), DefaultAIProviders...), nil
	}
	var out []string
	seen := make(map[string]struct{})
	for _, raw := range strings.Split(v, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, fmt.Errorf("invalid AI_PROVIDER_ORDER %q: empty entry", v)
		}
		valid := false
		for _, allowed := range DefaultAIProviders {
			if name == allowed {
				valid = true
				break
			}
		}
		if !valid {
			return nil, fmt.Errorf("invalid AI_PROVIDER_ORDER %q: unknown provider %q (allowed: %s)", v, name, strings.Join(DefaultAIProviders, ","))
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("invalid AI_PROVIDER_ORDER %q: duplicate provider %q", v, name)
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out, nil
}

// parseDuration читает целочисленную env-переменную, выраженную в заданной
// единице (секунды, миллисекунды, …).
func parseDuration(name string, def time.Duration, unit time.Duration) (time.Duration, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", name, err)
	}
	// Переполнение int64 в наносекундах обернулось бы в ПОЛОЖИТЕЛЬную
	// длительность мимо всех проверок <= 0 — гигантский таймаут капчи
	// выглядел бы валидным.
	if int64(n) > math.MaxInt64/int64(unit) {
		return 0, fmt.Errorf("%s: %d is too large", name, n)
	}
	return time.Duration(n) * unit, nil
}

func parseInt(name string, def int) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", name, err)
	}
	return n, nil
}

// parseBool читает булеву env-переменную: пусто = дефолт; иначе разбор
// 1/0/true/false/yes/no/on/off (в любом регистре). Опечатка — ошибка запуска,
// а не молчаливое значение.
func parseBool(name string, def bool) (bool, error) {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(name)))
	if v == "" {
		return def, nil
	}
	switch v {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("invalid %s: %q (expected 1/0/true/false/yes/no/on/off)", name, v)
}

func parseLogLevel(name string, def slog.Level) (slog.Level, error) {
	v := strings.ToLower(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	switch v {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("invalid %s: %q (expected debug|info|warn|error)", name, v)
}

func parseChatIDs(name string) (map[int64]struct{}, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return nil, nil
	}
	out := make(map[int64]struct{})
	for _, raw := range strings.Split(v, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid %s entry %q: %w", name, raw, err)
		}
		out[id] = struct{}{}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
