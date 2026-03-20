package cian

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"strconv"
	"strings"
	"time"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"

	"rent-aggregator/config"
	"rent-aggregator/models"
	"rent-aggregator/proxy"
)

const (
	searchURL = "https://api.cian.ru/search-offers/v2/search-offers-desktop/"
	timeout   = 30 * time.Second
)

var (
	cianUserAgents = []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
	}
	cianProfiles = []profiles.ClientProfile{
		profiles.Chrome_131,
		profiles.Chrome_124,
		profiles.Chrome_120,
	}
)

type Scraper struct {
	rotator    *proxy.Rotator
	filters    config.Filters
	profileIdx int
}

// flexibleFloat64 принимает JSON-поля, которые иногда приходят как число,
// а иногда как строка (например "37.5").
type flexibleFloat64 float64

func (f *flexibleFloat64) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		*f = 0
		return nil
	}

	// Сначала пробуем как число.
	var num float64
	if err := json.Unmarshal(data, &num); err == nil {
		*f = flexibleFloat64(num)
		return nil
	}

	// Потом как строку.
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}

	s = strings.TrimSpace(s)
	if s == "" {
		*f = 0
		return nil
	}
	// Часто встречается десятичная запятая.
	s = strings.ReplaceAll(s, ",", ".")

	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	*f = flexibleFloat64(v)
	return nil
}

func New(filters config.Filters, rotator *proxy.Rotator) *Scraper {
	return &Scraper{rotator: rotator, filters: filters}
}

func (s *Scraper) httpClient() (tls_client.HttpClient, string, error) {
	profile := cianProfiles[s.profileIdx%len(cianProfiles)]

	options := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(int(timeout / time.Second)),
		tls_client.WithClientProfile(profile),
		tls_client.WithRandomTLSExtensionOrder(),
	}

	proxyURL := ""
	if s.rotator != nil {
		_, proxyURL = s.rotator.Client(timeout)
		options = append(options, tls_client.WithProxyUrl(proxyURL))
	}

	client, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), options...)
	if err != nil {
		return nil, "", fmt.Errorf("cian: create tls client: %w", err)
	}
	return client, proxyURL, nil
}

func (s *Scraper) userAgent() string {
	return cianUserAgents[s.profileIdx%len(cianUserAgents)]
}

func (s *Scraper) Name() string { return "cian" }

func (s *Scraper) Fetch(ctx context.Context) ([]models.Listing, error) {
	const (
		maxAttempts = 5
		baseDelay   = 5 * time.Second
		maxDelay    = 2 * time.Minute
	)

	body, err := json.Marshal(s.buildRequest())
	if err != nil {
		return nil, err
	}

	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if attempt > 1 {
			wait := baseDelay * time.Duration(1<<(attempt-2))
			if wait > maxDelay {
				wait = maxDelay
			}
			// Добавляем случайный jitter ±30% чтобы не быть предсказуемым.
			jitter := time.Duration(rand.Int63n(int64(wait)*3/10)) - wait*15/100
			wait += jitter
			log.Printf("[cian] retry %d/%d, wait=%s (profile=%d)", attempt, maxAttempts, wait, s.profileIdx%len(cianProfiles))
			t := time.NewTimer(wait)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return nil, ctx.Err()
			}
		}

		req, err := http.NewRequest(http.MethodPost, searchURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req = req.WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", s.userAgent())
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Origin", "https://www.cian.ru")
		req.Header.Set("Referer", "https://www.cian.ru/")

		client, proxyURL, err := s.httpClient()
		if err != nil {
			return nil, err
		}

		resp, err := client.Do(req)
		if err != nil {
			if s.rotator != nil {
				s.rotator.MarkFailed(proxyURL)
			}
			lastErr = fmt.Errorf("cian request: %w", err)
			log.Printf("[cian] request error (attempt %d/%d): %v", attempt, maxAttempts, err)
			s.profileIdx++
			continue
		}

		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			_ = resp.Body.Close()
			if s.rotator != nil {
				s.rotator.MarkFailed(proxyURL)
			}
			lastErr = fmt.Errorf("cian API status %d (rate limit)", resp.StatusCode)
			log.Printf("[cian] blocked status=%d (attempt %d/%d)", resp.StatusCode, attempt, maxAttempts)
			s.profileIdx++
			continue
		}

		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("cian API status %d", resp.StatusCode)
			log.Printf("[cian] unexpected status=%d (attempt %d/%d)", resp.StatusCode, attempt, maxAttempts)
			continue
		}

		if s.rotator != nil {
			s.rotator.MarkSuccess(proxyURL)
		}

		respBody, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("cian: read body: %w", err)
			log.Printf("[cian] read body error (attempt %d/%d): %v", attempt, maxAttempts, err)
			continue
		}

		// Проверяем что ответ — JSON, а не HTML (капча/блокировка).
		trimmed := bytes.TrimSpace(respBody)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			preview := string(trimmed)
			if len(preview) > 200 {
				preview = preview[:200]
			}
			lastErr = fmt.Errorf("cian: non-JSON response (attempt %d/%d)", attempt, maxAttempts)
			log.Printf("[cian] non-JSON response (attempt %d/%d): %s", attempt, maxAttempts, preview)
			if s.rotator != nil {
				s.rotator.MarkFailed(proxyURL)
			}
			s.profileIdx++
			continue
		}

		var result cianResponse
		if err := json.Unmarshal(respBody, &result); err != nil {
			lastErr = fmt.Errorf("cian: decode JSON: %w", err)
			log.Printf("[cian] decode error (attempt %d/%d): %v", attempt, maxAttempts, err)
			continue
		}

		listings := s.convertOffers(result.Data.OffersSerialized)
		log.Printf("[cian] fetch ok, items=%d", len(listings))
		return listings, nil
	}

	return nil, fmt.Errorf("cian: all %d attempts failed: %w", maxAttempts, lastErr)
}

func (s *Scraper) buildRequest() cianRequest {
	q := jsonQuery{
		Type:          "flatrent",
		EngineVersion: cianTerm{Type: "term", Value: 2},
		Region:        cianTerms{Type: "terms", Value: s.filters.CianRegions},
		Sort:          cianTerm{Type: "term", Value: "creation_date_desc"},
		ForDay:        &cianTerm{Type: "term", Value: "!1"}, // только длительная аренда (не посуточная)
	}

	if len(s.filters.Rooms) > 0 {
		q.Room = &cianTerms{Type: "terms", Value: s.filters.Rooms}
	}

	if s.filters.PriceMin > 0 || s.filters.PriceMax > 0 {
		rv := rangeVal{}
		if s.filters.PriceMin > 0 {
			v := float64(s.filters.PriceMin)
			rv.Gte = &v
		}
		if s.filters.PriceMax > 0 {
			v := float64(s.filters.PriceMax)
			rv.Lte = &v
		}
		q.Price = &cianRange{Type: "range", Value: rv}
	}

	if s.filters.AreaMin > 0 || s.filters.AreaMax > 0 {
		rv := rangeVal{}
		if s.filters.AreaMin > 0 {
			rv.Gte = &s.filters.AreaMin
		}
		if s.filters.AreaMax > 0 {
			rv.Lte = &s.filters.AreaMax
		}
		q.TotalArea = &cianRange{Type: "range", Value: rv}
	}

	if s.filters.FloorMin > 0 || s.filters.FloorMax > 0 {
		rv := rangeVal{}
		if s.filters.FloorMin > 0 {
			v := float64(s.filters.FloorMin)
			rv.Gte = &v
		}
		if s.filters.FloorMax > 0 {
			v := float64(s.filters.FloorMax)
			rv.Lte = &v
		}
		q.Floor = &cianRange{Type: "range", Value: rv}
	}

	if s.filters.FloorNotFirst {
		q.NotFirstFloor = &cianTerm{Type: "term", Value: true}
	}
	if s.filters.FloorNotLast {
		q.NotLastFloor = &cianTerm{Type: "term", Value: true}
	}

	return cianRequest{JSONQuery: q}
}

func (s *Scraper) convertOffers(offers []cianOffer) []models.Listing {
	listings := make([]models.Listing, 0, len(offers))
	for i, o := range offers {
		price := offerPrice(o)
		if i == 0 {
			log.Printf("[cian] first offer bargainTerms: priceForMonth=%d, price=%d, priceRur=%d → used=%d",
				o.BargainTerms.PriceForMonth, o.BargainTerms.Price, o.BargainTerms.PriceRur, price)
		}
		metro, metroDist := buildMetro(o)
		listings = append(listings, models.Listing{
			ExternalID:    strconv.FormatInt(o.ID, 10),
			Source:        models.SourceCian,
			URL:           o.FullURL,
			Title:         buildTitle(o),
			Price:         price,
			Rooms:         o.RoomsCount,
			Area:          float64(o.TotalArea),
			Floor:         o.FloorNumber,
			TotalFloors:   o.Building.FloorsCount,
			Address:       buildAddress(o),
			Metro:         metro,
			MetroDistance: metroDist,
			ImageURL:      firstPhoto(o),
			PublishedAt:   time.Unix(o.AddedTimestamp, 0),
		})
	}
	return listings
}

func offerPrice(o cianOffer) int64 {
	if o.BargainTerms.PriceForMonth > 0 {
		return o.BargainTerms.PriceForMonth
	}
	if o.BargainTerms.PriceRur > 0 {
		return o.BargainTerms.PriceRur
	}
	return o.BargainTerms.Price
}

func buildTitle(o cianOffer) string {
	rooms := "Студия"
	if o.RoomsCount > 0 {
		rooms = fmt.Sprintf("%d-комн. кв.", o.RoomsCount)
	}
	return fmt.Sprintf("%s, %.1f м², %d/%d эт.", rooms, float64(o.TotalArea), o.FloorNumber, o.Building.FloorsCount)
}

func buildAddress(o cianOffer) string {
	var parts []string
	for _, a := range o.Geo.Address {
		switch a.Type {
		case "district", "street", "house":
			parts = append(parts, a.FullName)
		}
	}
	return strings.Join(parts, ", ")
}

func buildMetro(o cianOffer) (name, distance string) {
	if len(o.Geo.Undergrounds) == 0 {
		return "", ""
	}
	u := o.Geo.Undergrounds[0]
	name = u.Name
	if u.Time > 0 {
		transport := "пешком"
		if u.TransportType == "transport" {
			transport = "на транспорте"
		}
		distance = fmt.Sprintf("%d мин. %s", u.Time, transport)
	}
	return name, distance
}

func firstPhoto(o cianOffer) string {
	if len(o.Photos) > 0 {
		return o.Photos[0].MiniURL
	}
	return ""
}

// --- Request types ---

type cianRequest struct {
	JSONQuery jsonQuery `json:"jsonQuery"`
}

type jsonQuery struct {
	Type          string     `json:"_type"`
	EngineVersion cianTerm   `json:"engine_version"`
	Region        cianTerms  `json:"region"`
	Room          *cianTerms `json:"room,omitempty"`
	Price         *cianRange `json:"price,omitempty"`
	TotalArea     *cianRange `json:"total_area,omitempty"`
	Floor         *cianRange `json:"floor,omitempty"`
	NotFirstFloor *cianTerm  `json:"not_first_floor,omitempty"`
	NotLastFloor  *cianTerm  `json:"not_last_floor,omitempty"`
	ForDay        *cianTerm  `json:"for_day,omitempty"`
	Sort          cianTerm   `json:"sort"`
}

type cianTerm struct {
	Type  string `json:"type"`
	Value any    `json:"value"`
}

type cianTerms struct {
	Type  string `json:"type"`
	Value []int  `json:"value"`
}

type cianRange struct {
	Type  string   `json:"type"`
	Value rangeVal `json:"value"`
}

type rangeVal struct {
	Gte *float64 `json:"gte,omitempty"`
	Lte *float64 `json:"lte,omitempty"`
}

// --- Response types ---

type cianResponse struct {
	Data struct {
		OffersSerialized []cianOffer `json:"offersSerialized"`
		OffersCount      int         `json:"offersCount"`
	} `json:"data"`
}

type cianOffer struct {
	ID          int64           `json:"id"`
	FullURL     string          `json:"fullUrl"`
	RoomsCount  int             `json:"roomsCount"`
	TotalArea   flexibleFloat64 `json:"totalArea"`
	FloorNumber int             `json:"floorNumber"`
	Building    struct {
		FloorsCount int `json:"floorsCount"`
	} `json:"building"`
	BargainTerms struct {
		PriceForMonth int64 `json:"priceForMonth"`
		Price         int64 `json:"price"`
		PriceRur      int64 `json:"priceRur"`
	} `json:"bargainTerms"`
	Geo struct {
		Address []struct {
			FullName string `json:"fullName"`
			Type     string `json:"type"`
		} `json:"address"`
		Undergrounds []struct {
			Name          string `json:"name"`
			TransportType string `json:"transportType"` // "walk" или "transport"
			Time          int    `json:"time"`          // минуты
		} `json:"undergrounds"`
	} `json:"geo"`
	AddedTimestamp int64 `json:"addedTimestamp"`
	Photos         []struct {
		MiniURL string `json:"miniUrl"`
	} `json:"photos"`
}
