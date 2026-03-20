package main

import (
	"context"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"rent-aggregator/config"
	"rent-aggregator/cookies"
	"rent-aggregator/db"
	"rent-aggregator/notifier"
	"rent-aggregator/proxy"
	"rent-aggregator/scraper"
	"rent-aggregator/scraper/avito"
	"rent-aggregator/scraper/cian"
)

func main() {
	_ = godotenv.Load()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	// Logging: file + stdout.
	if cfg.LogFile != "" {
		f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			log.Fatalf("open log file: %v", err)
		}
		defer f.Close()
		log.SetOutput(io.MultiWriter(os.Stdout, f))
		log.Printf("Логи пишутся в %s", cfg.LogFile)
	}

	// Migrations.
	log.Println("Запуск миграций...")
	if err := db.RunMigrations(cfg.DatabaseURL); err != nil {
		log.Fatalf("migrations: %v", err)
	}
	log.Println("Миграции применены")

	// DB pool.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pool, err := db.New(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	defer pool.Close()

	repo := db.NewRepository(pool)

	// Notifiers.
	var notifiers []notifier.Notifier

	if cfg.Telegram.BotToken != "" {
		tg, err := notifier.NewTelegram(cfg.Telegram.BotToken, cfg.Telegram.ChatID)
		if err != nil {
			log.Printf("Telegram недоступен: %v", err)
		} else {
			notifiers = append(notifiers, tg)
		}
	}

	if cfg.Ntfy.Topic != "" {
		notifiers = append(notifiers, notifier.NewNtfy(cfg.Ntfy.Topic))
	}

	var emailNotifier *notifier.Email
	if cfg.Email.From != "" && cfg.Email.Password != "" && cfg.Email.To != "" {
		em, err := notifier.NewEmail(cfg.Email.SMTPAddr, cfg.Email.From, cfg.Email.Password, cfg.Email.To)
		if err != nil {
			log.Printf("Email недоступен: %v", err)
		} else {
			emailNotifier = em
			notifiers = append(notifiers, em)
		}
	}

	if len(notifiers) == 0 {
		log.Println("Нет настроенных нотификаторов — уведомления будут только в лог")
	} else {
		var names []string
		for _, n := range notifiers {
			names = append(names, n.Name())
		}
		log.Printf("Нотификаторы: %s", strings.Join(names, ", "))
	}

	// Proxy rotator.
	var rotator *proxy.Rotator
	if proxyFile := os.Getenv("PROXY_FILE"); proxyFile != "" {
		rotator, err = proxy.NewFromFile(proxyFile)
		if err != nil {
			log.Printf("прокси из файла: %v (работаем без прокси)", err)
		}
	} else if proxyList := os.Getenv("PROXY_LIST"); proxyList != "" {
		rotator, err = proxy.NewFromList(strings.Split(proxyList, ","))
		if err != nil {
			log.Printf("прокси из списка: %v (работаем без прокси)", err)
		}
	}
	const safeIntervalNoProxy = 10 * time.Minute

	if rotator != nil {
		log.Printf("Proxy ротатор: %d прокси", rotator.Len())
	} else {
		log.Println("Прокси не заданы — работаем напрямую")
		if cfg.PollInterval < safeIntervalNoProxy {
			log.Printf("Интервал увеличен с %s до %s (нет прокси, безопасный режим)", cfg.PollInterval, safeIntervalNoProxy)
			cfg.PollInterval = safeIntervalNoProxy
		}
	}

	// Cookies provider для Avito (spfa.ru).
	var cp cookies.Provider
	if cfg.SPFAApiKey != "" {
		cp = cookies.NewSPFA(cfg.SPFAApiKey, repo)
		log.Println("SPFA cookies provider активирован")
	} else {
		log.Println("SPFA_API_KEY не задан — Avito будет работать без внешних cookies")
	}

	// Scrapers.
	scrapers := []scraper.Scraper{
		cian.New(cfg.Filters, rotator),
		avito.New(cfg.Filters, rotator, cp),
	}

	// Graceful shutdown.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	if emailNotifier != nil {
		defer emailNotifier.Close()
	}

	// Запускаем run в goroutine, чтобы graceful shutdown
	// дождался завершения текущего цикла.
	var wg sync.WaitGroup

	log.Printf("Запуск. Интервал: %s", cfg.PollInterval)

	wg.Add(1)
	go func() {
		defer wg.Done()
		run(ctx, scrapers, repo, notifiers)
	}()
	wg.Wait()

	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			wg.Add(1)
			go func() {
				defer wg.Done()
				run(ctx, scrapers, repo, notifiers)
			}()
			wg.Wait()
		case <-sig:
			log.Println("Получен сигнал завершения, ожидание текущего цикла...")
			cancel()
			wg.Wait()
			log.Println("Завершено.")
			return
		}
	}
}

func run(ctx context.Context, scrapers []scraper.Scraper, repo *db.Repository, notifiers []notifier.Notifier) {
	for _, s := range scrapers {
		if ctx.Err() != nil {
			return
		}

		source := s.Name()

		// Определяем, есть ли уже записи для этого источника.
		// Если нет — это seed-запуск: сохраняем всё без уведомлений.
		existingCount, err := repo.CountBySource(ctx, source)
		if err != nil {
			log.Printf("[%s] ошибка count: %v", source, err)
		}
		isSeed := existingCount == 0

		// Время последнего известного объявления — объявления старше будут пропущены.
		latestAt, err := repo.LatestPublishedAt(ctx, source)
		if err != nil {
			log.Printf("[%s] ошибка latest_at: %v", source, err)
		}

		if isSeed {
			log.Printf("[%s] первый запуск — объявления будут сохранены без уведомлений", source)
		} else if !latestAt.IsZero() {
			log.Printf("[%s] последнее известное объявление: %s", source, latestAt.Format("2006-01-02 15:04"))
		}

		listings, err := s.Fetch(ctx)
		if err != nil {
			log.Printf("[%s] ошибка fetch: %v", source, err)
			continue
		}
		log.Printf("[%s] получено %d объявлений", source, len(listings))

		newCount := 0
		skippedOld := 0
		for _, l := range listings {
			// Фильтр по свежести: пропускаем объявления старше последнего известного.
			// Это отсеивает "поднятые" и промотированные старые объявления.
			if !isSeed && !latestAt.IsZero() && !l.PublishedAt.IsZero() && l.PublishedAt.Before(latestAt) {
				skippedOld++
				continue
			}

			isNew, err := repo.SaveIfNew(ctx, l)
			if err != nil {
				log.Printf("[%s] ошибка сохранения %s: %v", source, l.ExternalID, err)
				continue
			}
			if !isNew {
				continue
			}

			newCount++

			// Seed-запуск: сохраняем без уведомлений.
			if isSeed {
				continue
			}

			log.Printf("[%s] новое: %s — %s (%s)", source, l.ExternalID, l.URL,
				l.PublishedAt.Format("15:04"))

			for _, n := range notifiers {
				if err := n.Send(l); err != nil {
					log.Printf("[%s] ошибка %s: %v", source, n.Name(), err)
				}
			}
		}

		if skippedOld > 0 {
			log.Printf("[%s] пропущено старых: %d", source, skippedOld)
		}
		if isSeed {
			log.Printf("[%s] seed: сохранено %d объявлений (без уведомлений)", source, newCount)
		} else {
			log.Printf("[%s] новых: %d", source, newCount)
		}
	}

	// Отправляем дайджесты (email и другие буферизующие нотификаторы).
	for _, n := range notifiers {
		if f, ok := n.(notifier.Flusher); ok {
			if err := f.Flush(); err != nil {
				log.Printf("[%s] ошибка flush: %v", n.Name(), err)
			}
		}
	}
}
