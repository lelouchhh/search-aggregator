package proxy

import (
	"bufio"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Rotator выдаёт HTTP клиенты с разными прокси по round-robin.
// При ошибках прокси временно исключается из ротации.
type Rotator struct {
	proxies []*proxyEntry
	idx     atomic.Uint64
}

type proxyEntry struct {
	raw      string
	parsed   *url.URL
	mu       sync.Mutex
	failures int
	cooldown time.Time
}

const (
	maxFailures    = 3
	cooldownPeriod = 5 * time.Minute
)

// NewFromFile загружает прокси из файла (по одному на строку).
// Формат: http://user:pass@host:port или socks5://host:port
func NewFromFile(path string) (*Rotator, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("открыть файл прокси: %w", err)
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return NewFromList(lines)
}

// NewFromList создаёт ротатор из списка строк прокси.
func NewFromList(rawList []string) (*Rotator, error) {
	if len(rawList) == 0 {
		return nil, fmt.Errorf("список прокси пустой")
	}
	r := &Rotator{}
	for _, raw := range rawList {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		// Добавляем схему если нет
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			log.Printf("[proxy] пропуск невалидного прокси %q: %v", raw, err)
			continue
		}
		r.proxies = append(r.proxies, &proxyEntry{raw: raw, parsed: parsed})
	}
	if len(r.proxies) == 0 {
		return nil, fmt.Errorf("нет валидных прокси")
	}
	log.Printf("[proxy] загружено %d прокси", len(r.proxies))
	return r, nil
}

// Client возвращает HTTP клиент и URL прокси, который используется.
// proxyRaw нужен для MarkFailed/MarkSuccess.
func (r *Rotator) Client(timeout time.Duration) (client *http.Client, proxyRaw string) {
	entry := r.next()
	transport := &http.Transport{
		Proxy: http.ProxyURL(entry.parsed),
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}, entry.raw
}

// MarkFailed помечает прокси как упавший по URL клиента.
// Вызывай при получении 403/429 или network error.
func (r *Rotator) MarkFailed(proxyURL string) {
	for _, e := range r.proxies {
		if e.raw == proxyURL {
			e.mu.Lock()
			e.failures++
			if e.failures >= maxFailures {
				e.cooldown = time.Now().Add(cooldownPeriod)
				log.Printf("[proxy] %s на cooldown до %s", e.raw, e.cooldown.Format("15:04:05"))
			}
			e.mu.Unlock()
			return
		}
	}
}

// MarkSuccess сбрасывает счётчик ошибок прокси.
func (r *Rotator) MarkSuccess(proxyURL string) {
	for _, e := range r.proxies {
		if e.raw == proxyURL {
			e.mu.Lock()
			e.failures = 0
			e.mu.Unlock()
			return
		}
	}
}

func (r *Rotator) next() *proxyEntry {
	n := uint64(len(r.proxies))
	for range n { // пробуем все прокси по кругу
		i := r.idx.Add(1) % n
		e := r.proxies[i]
		e.mu.Lock()
		onCooldown := time.Now().Before(e.cooldown)
		e.mu.Unlock()
		if !onCooldown {
			return e
		}
	}
	// Все на cooldown — сбрасываем и берём первый
	log.Println("[proxy] все прокси на cooldown, сбрасываем")
	for _, e := range r.proxies {
		e.mu.Lock()
		e.failures = 0
		e.cooldown = time.Time{}
		e.mu.Unlock()
	}
	return r.proxies[0]
}

// Len возвращает количество прокси.
func (r *Rotator) Len() int { return len(r.proxies) }
