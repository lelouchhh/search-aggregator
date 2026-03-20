package avito

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"math/rand"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"

	"rent-aggregator/config"
	"rent-aggregator/cookies"
	"rent-aggregator/models"
	"rent-aggregator/proxy"
)

const (
	timeout   = 20 * time.Second
	baseURL   = "https://www.avito.ru"
	warmupURL = "https://www.avito.ru/"
	userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

var clientProfiles = []profiles.ClientProfile{
	profiles.Chrome_131,
	profiles.Chrome_124,
	profiles.Chrome_120,
}

type Scraper struct {
	rotator        *proxy.Rotator
	cookieProvider cookies.Provider
	searchURL      string

	mu          sync.Mutex
	jar         http.CookieJar
	client      tls_client.HttpClient
	clientProxy string
	profileIdx  int
}

// New создаёт Avito-скрапер. cookieProvider может быть nil — тогда работаем без внешних cookies.
func New(filters config.Filters, rotator *proxy.Rotator, cp cookies.Provider) *Scraper {
	return &Scraper{
		rotator:        rotator,
		cookieProvider: cp,
		searchURL:      filters.AvitoSearchURL,
		jar:            tls_client.NewCookieJar(),
	}
}

func (s *Scraper) Name() string { return "avito" }

// ensureClient создаёт или переиспользует TLS-клиент.
func (s *Scraper) ensureClient(forceNew bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.client != nil && !forceNew {
		return nil
	}

	profile := clientProfiles[s.profileIdx%len(clientProfiles)]
	log.Printf("[avito] creating TLS client, profile=%s", profile.GetClientHelloStr())

	options := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(int(timeout / time.Second)),
		tls_client.WithClientProfile(profile),
		tls_client.WithRandomTLSExtensionOrder(),
		tls_client.WithNotFollowRedirects(),
		tls_client.WithCookieJar(s.jar),
	}

	proxyURL := ""
	if s.rotator != nil {
		_, proxyURL = s.rotator.Client(timeout)
		options = append(options, tls_client.WithProxyUrl(proxyURL))
	}

	client, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), options...)
	if err != nil {
		return fmt.Errorf("avito: create tls client: %w", err)
	}

	s.client = client
	s.clientProxy = proxyURL
	return nil
}

// rotateSession сбрасывает клиент и переключает TLS-профиль.
func (s *Scraper) rotateSession() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client = nil
	s.profileIdx++
}

// applyCookies загружает cookies от провайдера и устанавливает в jar.
func (s *Scraper) applyCookies() error {
	if s.cookieProvider == nil {
		return nil
	}

	cookieMap, err := s.cookieProvider.Get()
	if err != nil {
		return fmt.Errorf("avito: get cookies: %w", err)
	}

	u, _ := url.Parse(baseURL)
	var httpCookies []*http.Cookie
	for name, value := range cookieMap {
		httpCookies = append(httpCookies, &http.Cookie{
			Name:   name,
			Value:  value,
			Domain: ".avito.ru",
			Path:   "/",
		})
	}
	s.jar.SetCookies(u, httpCookies)
	log.Printf("[avito] applied %d cookies from provider", len(httpCookies))
	return nil
}

func (s *Scraper) Fetch(ctx context.Context) ([]models.Listing, error) {
	if s.searchURL == "" {
		return nil, fmt.Errorf("avito: AVITO_SEARCH_URL не задан")
	}

	const (
		maxAttempts = 5
		baseDelay   = 3 * time.Second
		maxDelay    = 5 * time.Minute
	)

	log.Printf("[avito] fetch start")

	rng := rand.New(rand.NewSource(time.Now().UnixNano()))

	sleepCtx := func(ctx context.Context, d time.Duration) error {
		jitter := time.Duration(rng.Int63n(int64(d/2 + 1)))
		d = d + jitter - d/4
		if d <= 0 {
			return nil
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		log.Printf("[avito] attempt %d/%d", attempt, maxAttempts)

		// 1. Клиент.
		if err := s.ensureClient(false); err != nil {
			return nil, err
		}

		// 2. Warmup — GET на главную (устанавливает CF cookies, разогревает сессию).
		if attempt == 1 {
			s.doWarmup(ctx)
			if err := sleepCtx(ctx, 2*time.Second); err != nil {
				return nil, err
			}
		}

		// 3. Применяем cookies от провайдера (spfa.ru) ПОСЛЕ warmup,
		//    чтобы они не были перезаписаны CF-ответом.
		if err := s.applyCookies(); err != nil {
			log.Printf("[avito] apply cookies failed: %v", err)
		}

		// 4. Запрос на страницу поиска.
		req, err := http.NewRequest(http.MethodGet, s.searchURL, nil)
		if err != nil {
			return nil, err
		}
		req = req.WithContext(ctx)
		setHeaders(req, warmupURL)

		resp, err := s.client.Do(req)
		if err != nil {
			if s.rotator != nil {
				s.rotator.MarkFailed(s.clientProxy)
			}
			lastErr = fmt.Errorf("avito request: %w", err)
			log.Printf("[avito] request error: %v", err)
			s.rotateSession()
			if attempt < maxAttempts {
				if err := sleepCtx(ctx, backoff(baseDelay, maxDelay, attempt)); err != nil {
					return nil, err
				}
			}
			continue
		}

		// 5. Редиректы.
		resp = s.followRedirects(ctx, resp, req)

		status := resp.StatusCode
		log.Printf("[avito] response status=%d (attempt %d/%d)", status, attempt, maxAttempts)

		// Записываем статус в провайдер.
		if s.cookieProvider != nil {
			s.cookieProvider.RecordStatus(status)
		}

		// 6. Блокировка.
		if status == http.StatusForbidden || status == http.StatusTooManyRequests ||
			(status >= 300 && status < 400) {

			_ = resp.Body.Close()

			if s.rotator != nil {
				s.rotator.MarkFailed(s.clientProxy)
			}

			lastErr = fmt.Errorf("avito: HTTP %d (blocked)", status)

			// Просим провайдер разблокировать / получить новые cookies.
			if s.cookieProvider != nil {
				if err := s.cookieProvider.HandleBlock(); err != nil {
					log.Printf("[avito] cookie provider handle block: %v", err)
				}
			}

			s.rotateSession()

			if attempt < maxAttempts {
				wait := backoff(baseDelay, maxDelay, attempt)
				log.Printf("[avito] blocked, rotating session, wait=%s", wait)
				if err := sleepCtx(ctx, wait); err != nil {
					return nil, err
				}
			}
			continue
		}

		// 7. Серверные ошибки.
		if status >= 500 {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("avito: HTTP %d", status)
			if attempt < maxAttempts {
				wait := backoff(baseDelay, maxDelay, attempt)
				log.Printf("[avito] server error, wait=%s", wait)
				if err := sleepCtx(ctx, wait); err != nil {
					return nil, err
				}
			}
			continue
		}

		if status != http.StatusOK {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("avito: unexpected HTTP %d", status)
		}

		// 8. Успех.
		if s.rotator != nil {
			s.rotator.MarkSuccess(s.clientProxy)
		}

		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("avito: read body: %w", err)
			if attempt < maxAttempts {
				if err := sleepCtx(ctx, backoff(baseDelay, maxDelay, attempt)); err != nil {
					return nil, err
				}
			}
			continue
		}

		data, err := extractPageData(string(body))
		if err != nil {
			lastErr = err
			log.Printf("[avito] parse error: %v", err)
			dumpBody(body, "parse_error")
			s.rotateSession()
			if s.cookieProvider != nil {
				_ = s.cookieProvider.HandleBlock()
			}
			if attempt < maxAttempts {
				if err := sleepCtx(ctx, backoff(baseDelay, maxDelay, attempt)); err != nil {
					return nil, err
				}
			}
			continue
		}

		listings := convertItems(data.State.Data.Catalog.Items)
		log.Printf("[avito] fetch ok, items=%d", len(listings))

		if len(listings) == 0 {
			dumpBody(body, "items_zero")
		}

		return listings, nil
	}

	return nil, fmt.Errorf("avito: all %d attempts failed: %w", maxAttempts, lastErr)
}

// doWarmup делает GET на главную — best effort, не возвращает ошибку.
func (s *Scraper) doWarmup(ctx context.Context) {
	req, err := http.NewRequest(http.MethodGet, warmupURL, nil)
	if err != nil {
		return
	}
	req = req.WithContext(ctx)
	setHeaders(req, "")

	resp, err := s.client.Do(req)
	if err != nil {
		log.Printf("[avito] warmup error: %v", err)
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	log.Printf("[avito] warmup status=%d", resp.StatusCode)
}

func (s *Scraper) followRedirects(ctx context.Context, resp *http.Response, origReq *http.Request) *http.Response {
	for i := 0; i < 3; i++ {
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
			http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			loc := resp.Header.Get("Location")
			_ = resp.Body.Close()
			if strings.TrimSpace(loc) == "" {
				return resp
			}

			next, err := url.Parse(loc)
			if err != nil {
				return resp
			}
			if !next.IsAbs() {
				next = origReq.URL.ResolveReference(next)
			}

			req, err := http.NewRequest(http.MethodGet, next.String(), nil)
			if err != nil {
				return resp
			}
			req = req.WithContext(ctx)
			setHeaders(req, origReq.URL.String())

			newResp, err := s.client.Do(req)
			if err != nil {
				return resp
			}
			resp = newResp
			continue
		}
		break
	}
	return resp
}

// --- Helpers ---

func backoff(base, max time.Duration, attempt int) time.Duration {
	d := base * time.Duration(1<<(attempt-1))
	if d > max {
		d = max
	}
	return d
}

func setHeaders(req *http.Request, referer string) {
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	req.Header.Set("Accept-Language", "ru-RU,ru;q=0.9,en-US;q=0.8,en;q=0.7")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Sec-Ch-Ua", `"Chromium";v="131", "Google Chrome";v="131", "Not_A Brand";v="24"`)
	req.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	req.Header.Set("Sec-Ch-Ua-Platform", `"Windows"`)
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-User", "?1")
	req.Header.Set("Upgrade-Insecure-Requests", "1")

	if referer != "" {
		req.Header.Set("Referer", referer)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	} else {
		req.Header.Set("Sec-Fetch-Site", "none")
	}
}

// --- Page parsing ---

func extractPageData(htmlBody string) (*avitoPageData, error) {
	const (
		openTag  = `<script type="mime/invalid" data-mfe-state="true">`
		closeTag = `</script>`
	)

	// Avito может иметь несколько блоков data-mfe-state.
	// Ищем тот, в котором есть catalog/items.
	searchFrom := 0
	for {
		idx := strings.Index(htmlBody[searchFrom:], openTag)
		if idx == -1 {
			break
		}
		absIdx := searchFrom + idx
		start := absIdx + len(openTag)
		end := strings.Index(htmlBody[start:], closeTag)
		if end == -1 {
			break
		}

		jsonStr := html.UnescapeString(htmlBody[start : start+end])

		var data avitoPageData
		if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
			log.Printf("[avito] skip mfe block (unmarshal: %v), trying next", err)
			searchFrom = start + end
			continue
		}

		if len(data.State.Data.Catalog.Items) > 0 {
			return &data, nil
		}

		// Попробуем альтернативные пути в этом же JSON.
		items := findItemsInRaw(jsonStr)
		if len(items) > 0 {
			data.State.Data.Catalog.Items = items
			return &data, nil
		}

		// Логируем структуру JSON для отладки.
		logJSONKeys(jsonStr)
		log.Printf("[avito] mfe block parsed but 0 items, trying next block")
		searchFrom = start + end
	}

	return nil, fmt.Errorf("avito: тег с данными не найден или items=0 во всех блоках")
}

// findItemsInRaw пытается найти массив items в произвольной JSON-структуре.
// Avito периодически меняет вложенность JSON.
func findItemsInRaw(jsonStr string) []avitoItem {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(jsonStr), &raw); err != nil {
		return nil
	}
	return searchItems(raw, 0)
}

// searchItems рекурсивно ищет ключ "items" с массивом avitoItem в JSON-дереве.
func searchItems(obj map[string]json.RawMessage, depth int) []avitoItem {
	if depth > 10 {
		return nil
	}

	if raw, ok := obj["items"]; ok {
		var items []avitoItem
		if err := json.Unmarshal(raw, &items); err == nil && len(items) > 0 {
			// Проверяем что это реально объявления (есть id и urlPath).
			if items[0].ID > 0 && items[0].URLPath != "" {
				log.Printf("[avito] found items via recursive search at depth=%d, count=%d", depth, len(items))
				return items
			}
		}
	}

	for _, v := range obj {
		// Попробуем как объект.
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(v, &nested); err == nil {
			if found := searchItems(nested, depth+1); found != nil {
				return found
			}
		}
	}
	return nil
}

// logJSONKeys выводит верхнеуровневые ключи JSON-блока и путь до items.
func logJSONKeys(jsonStr string) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(jsonStr), &raw); err != nil {
		return
	}

	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	log.Printf("[avito] JSON top-level keys: %v", keys)

	// Пройдём по state → data и покажем ключи.
	descend := func(obj map[string]json.RawMessage, path string) map[string]json.RawMessage {
		for _, key := range []string{"state", "data", "catalog"} {
			v, ok := obj[key]
			if !ok {
				return nil
			}
			path += "." + key
			var next map[string]json.RawMessage
			if err := json.Unmarshal(v, &next); err != nil {
				return nil
			}
			nk := make([]string, 0, len(next))
			for k := range next {
				nk = append(nk, k)
			}
			log.Printf("[avito]   %s keys: %v", path, nk)
			obj = next
		}
		return obj
	}
	descend(raw, "root")
}

// dumpBody сохраняет HTML-ответ в файл для отладки.
func dumpBody(body []byte, reason string) {
	name := fmt.Sprintf("storage/avito_dump_%s_%d.html", reason, time.Now().Unix())
	if err := os.WriteFile(name, body, 0644); err != nil {
		log.Printf("[avito] dump error: %v", err)
		return
	}
	log.Printf("[avito] response dumped to %s (%d bytes)", name, len(body))
}

// --- Item conversion ---

func convertItems(items []avitoItem) []models.Listing {
	listings := make([]models.Listing, 0, len(items))
	for i, item := range items {
		if i == 0 {
			img := firstImage(item)
			log.Printf("[avito] first item: id=%d, imageURL=%q", item.ID, img)
			// Лог первых 200 байт raw images для диагностики.
			for _, pair := range []struct {
				name string
				raw  json.RawMessage
			}{{"images", item.Images}, {"gallery", item.Gallery}, {"photos", item.Photos}} {
				if len(pair.raw) > 0 && string(pair.raw) != "null" {
					preview := string(pair.raw)
					if len(preview) > 200 {
						preview = preview[:200] + "..."
					}
					log.Printf("[avito] first item %s: %s", pair.name, preview)
				}
			}
		}
		metro, metroDist := avitoMetro(item)
		listings = append(listings, models.Listing{
			ExternalID:    strconv.Itoa(item.ID),
			Source:        models.SourceAvito,
			URL:           baseURL + item.URLPath,
			Title:         item.Title,
			Price:         int64(item.PriceDetailed.Value),
			Address:       buildAddress(item),
			Metro:         metro,
			MetroDistance:  metroDist,
			ImageURL:      firstImage(item),
			PublishedAt:   parseTimestamp(item.SortTimestamp),
		})
	}
	return listings
}

func buildAddress(item avitoItem) string {
	if addr := item.AddressDetailed.FormattedAddress; addr != "" {
		return addr
	}
	return item.Location.Name
}

// avitoMetro ищет станцию метро и расстояние до неё в geoReferences.
func avitoMetro(item avitoItem) (name, distance string) {
	// Собираем все ref'ы из разных мест.
	refs := item.GeoReferences
	refs = append(refs, item.Geo.GeoReferences...)
	refs = append(refs, item.Geo.References...)

	for _, r := range refs {
		if r.Kind == "metro" && r.Content != "" {
			name = r.Content
			if r.After != "" {
				distance = r.After // "7 мин.", "15 мин. на транспорте"
			}
			return name, distance
		}
	}
	return "", ""
}

func firstImage(item avitoItem) string {
	for _, raw := range []json.RawMessage{item.Images, item.Gallery, item.Photos} {
		if u := extractImageURL(raw); u != "" {
			return u
		}
	}
	return ""
}

// extractImageURL извлекает URL картинки из JSON, который может быть:
//   - массивом объектов: [{"640x480":"url", ...}, ...]
//   - массивом строк: ["url1", "url2"]
//   - объектом с размерами: {"640x480":"url", ...}
func extractImageURL(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}

	// Приоритет размеров от большего к меньшему.
	sizeKeys := []string{"1280x960", "864x648", "640x480", "432x324", "236x177", "208x156"}

	// 1) Массив объектов (каждый — map с размерами или url).
	var arr []map[string]interface{}
	if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
		return bestFromMap(arr[0], sizeKeys)
	}

	// 2) Массив строк.
	var strArr []string
	if json.Unmarshal(raw, &strArr) == nil && len(strArr) > 0 {
		return strArr[0]
	}

	// 3) Один объект (map с размерами).
	var obj map[string]interface{}
	if json.Unmarshal(raw, &obj) == nil {
		return bestFromMap(obj, sizeKeys)
	}

	return ""
}

func bestFromMap(m map[string]interface{}, sizeKeys []string) string {
	// Сначала проверяем размеры по приоритету.
	for _, key := range sizeKeys {
		if v, ok := m[key]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	// Потом fallback-ключи.
	for _, key := range []string{"fullUrl", "url", "src"} {
		if v, ok := m[key]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func parseTimestamp(ts int64) time.Time {
	if ts == 0 {
		return time.Now()
	}
	return time.Unix(ts, 0)
}

// --- JSON structures ---

type avitoPageData struct {
	State struct {
		Data struct {
			Catalog struct {
				Items []avitoItem `json:"items"`
			} `json:"catalog"`
		} `json:"data"`
	} `json:"state"`
}

type avitoItem struct {
	ID            int    `json:"id"`
	URLPath       string `json:"urlPath"`
	Title         string `json:"title"`
	SortTimestamp int64  `json:"sortTimeStamp"`
	PriceDetailed struct {
		Value int `json:"value"`
	} `json:"priceDetailed"`
	Location struct {
		Name string `json:"name"`
	} `json:"location"`
	AddressDetailed struct {
		FormattedAddress string `json:"formattedAddress"`
	} `json:"addressDetailed"`
	Geo struct {
		GeoReferences []avitoGeoRef `json:"geoReferences"`
		References    []avitoGeoRef `json:"references"`
	} `json:"geo"`
	GeoReferences []avitoGeoRef `json:"geoReferences"`
	// Картинки могут быть в разных форматах и полях.
	// Используем json.RawMessage, чтобы гибко парсить.
	Images  json.RawMessage `json:"images"`
	Gallery json.RawMessage `json:"gallery"`
	Photos  json.RawMessage `json:"photos"`
}

type avitoGeoRef struct {
	Content string `json:"content"` // "Чернышевская"
	Kind    string `json:"kind"`    // "metro"
	After   string `json:"after"`   // "7 мин."
}
