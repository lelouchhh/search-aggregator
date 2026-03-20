package cookies

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"rent-aggregator/db"
)

const (
	spfaAPI  = "https://spfa.ru/api"
	provider = "spfa"

	maxStatusHistory = 20
	purchaseCooldown = 10 * time.Minute
	unblockTimeout   = 5 * time.Minute

	pauseAfterPurchase = 3 * time.Second
	pauseFirstUnblock  = 5 * time.Second
	pauseUnblockWait   = 10 * time.Second
	pauseOnError       = 2 * time.Minute
	pauseNoBalance     = 5 * time.Minute

	// Путь к старому файлу — для однократной миграции данных.
	legacyFile = "storage/cookies_spfa.json"
)

// SPFA реализует Provider через сервис spfa.ru.
// Cookies хранятся в PostgreSQL (таблица cookies).
type SPFA struct {
	apiKey string
	repo   *db.Repository

	mu             sync.Mutex
	lastID         string
	lastCookies    map[string]string
	lastPurchaseAt time.Time
	unblockStarted time.Time
	statusHistory  []int
}

func NewSPFA(apiKey string, repo *db.Repository) *SPFA {
	s := &SPFA{
		apiKey: apiKey,
		repo:   repo,
	}
	s.loadFromDB()
	return s
}

func (s *SPFA) Get() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.lastCookies) > 0 {
		return s.lastCookies, nil
	}

	return s.purchase()
}

func (s *SPFA) RecordStatus(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.statusHistory = append(s.statusHistory, code)
	if len(s.statusHistory) > maxStatusHistory {
		s.statusHistory = s.statusHistory[1:]
	}

	s.saveToDB()
}

func (s *SPFA) HandleBlock() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()

	if s.lastID == "" {
		log.Printf("[spfa] no cookies id, purchasing new")
		_, err := s.purchase()
		return err
	}

	recentPurchase := !s.lastPurchaseAt.IsZero() && now.Sub(s.lastPurchaseAt) < purchaseCooldown

	if !recentPurchase && s.allStatusesBad() {
		log.Printf("[spfa] all recent statuses are 403/429, purchasing new cookies")
		_, err := s.purchase()
		return err
	}

	if !s.unblockStarted.IsZero() {
		elapsed := now.Sub(s.unblockStarted)
		if elapsed < unblockTimeout {
			log.Printf("[spfa] waiting for unblock, elapsed=%s, id=%s", elapsed.Truncate(time.Second), s.lastID)
			return nil
		}
		log.Printf("[spfa] unblock timeout exceeded, id=%s", s.lastID)
		s.unblockStarted = time.Time{}
	}

	return s.unblock(now)
}

func (s *SPFA) unblock(now time.Time) error {
	log.Printf("[spfa] requesting unblock, id=%s", s.lastID)

	body, _ := json.Marshal(map[string]string{
		"id":      s.lastID,
		"api_key": s.apiKey,
	})

	resp, err := http.Post(spfaAPI+"/unblock/", "application/json", bytes.NewReader(body))
	if err != nil {
		log.Printf("[spfa] unblock request failed: %v, will purchase new", err)
		_, err = s.purchase()
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case 200, 202:
		s.unblockStarted = now
		log.Printf("[spfa] unblock started, id=%s", s.lastID)
		time.Sleep(pauseFirstUnblock)
		return nil

	case 409:
		if s.unblockStarted.IsZero() {
			s.unblockStarted = now
		}
		log.Printf("[spfa] unblock already in progress, id=%s", s.lastID)
		time.Sleep(pauseUnblockWait)
		return nil

	case 410:
		log.Printf("[spfa] cookies expired on server, id=%s", s.lastID)

	case 403:
		log.Printf("[spfa] access denied (bad api key or no balance)")
		time.Sleep(pauseNoBalance)
		return fmt.Errorf("spfa: access denied (403)")

	case 404:
		log.Printf("[spfa] cookies not found on server, id=%s", s.lastID)
		time.Sleep(pauseOnError)

	case 503:
		log.Printf("[spfa] service unavailable")
		time.Sleep(pauseOnError)
		return fmt.Errorf("spfa: service unavailable (503)")

	default:
		log.Printf("[spfa] unexpected unblock response: %d", resp.StatusCode)
		return fmt.Errorf("spfa: unblock HTTP %d", resp.StatusCode)
	}

	log.Printf("[spfa] purchasing new cookies (replacing id=%s)", s.lastID)
	s.unblockStarted = time.Time{}
	_, err = s.purchase()
	return err
}

func (s *SPFA) purchase() (map[string]string, error) {
	log.Printf("[spfa] purchasing cookies")

	body, _ := json.Marshal(map[string]string{
		"api_key": s.apiKey,
	})

	resp, err := http.Post(spfaAPI+"/cookies/", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("spfa: purchase request: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case 401:
		time.Sleep(pauseOnError)
		return nil, fmt.Errorf("spfa: api key not provided (401)")
	case 403:
		time.Sleep(pauseNoBalance)
		return nil, fmt.Errorf("spfa: access denied or no balance (403)")
	case 503:
		time.Sleep(pauseOnError)
		return nil, fmt.Errorf("spfa: service unavailable (503)")
	}

	if resp.StatusCode != 200 {
		time.Sleep(pauseOnError)
		return nil, fmt.Errorf("spfa: purchase HTTP %d", resp.StatusCode)
	}

	var result struct {
		Results struct {
			ID      json.Number       `json:"id"`
			Cookies map[string]string `json:"cookies"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("spfa: decode purchase response: %w", err)
	}

	id := result.Results.ID.String()
	if id == "" || len(result.Results.Cookies) == 0 {
		return nil, fmt.Errorf("spfa: server returned empty cookies")
	}

	s.lastID = id
	s.lastCookies = result.Results.Cookies
	s.lastPurchaseAt = time.Now()
	s.unblockStarted = time.Time{}
	s.statusHistory = nil

	log.Printf("[spfa] cookies purchased, id=%s, count=%d", s.lastID, len(s.lastCookies))

	s.saveToDB()
	time.Sleep(pauseAfterPurchase)
	return s.lastCookies, nil
}

func (s *SPFA) allStatusesBad() bool {
	if len(s.statusHistory) < maxStatusHistory {
		return false
	}
	for _, c := range s.statusHistory {
		if c != 403 && c != 429 {
			return false
		}
	}
	return true
}

// --- DB persistence ---

func (s *SPFA) saveToDB() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := s.repo.SaveCookies(ctx, provider, s.lastID, s.lastCookies, s.statusHistory, s.lastPurchaseAt); err != nil {
		log.Printf("[spfa] save to DB: %v", err)
		return
	}
	log.Printf("[spfa] state saved to DB")
}

func (s *SPFA) loadFromDB() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	row, err := s.repo.LoadCookies(ctx, provider)
	if err != nil {
		log.Printf("[spfa] load from DB: %v", err)
		return
	}

	if row != nil && row.ExternalID != "" && len(row.Cookies) > 0 {
		s.lastID = row.ExternalID
		s.lastCookies = row.Cookies
		s.statusHistory = row.StatusHistory
		s.lastPurchaseAt = row.PurchasedAt
		log.Printf("[spfa] loaded cookies from DB, id=%s, count=%d", s.lastID, len(s.lastCookies))
		return
	}

	// Fallback: попробовать загрузить из старого файла (однократная миграция).
	s.migrateFromFile()
}

// migrateFromFile загружает cookies из legacy JSON-файла и сохраняет в БД.
func (s *SPFA) migrateFromFile() {
	data, err := os.ReadFile(legacyFile)
	if err != nil {
		return // нет файла — ок
	}

	var d struct {
		ID             string            `json:"id"`
		Cookies        map[string]string `json:"cookies"`
		StatusHistory  []int             `json:"status_history"`
		LastPurchaseAt float64           `json:"last_purchase_at"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		log.Printf("[spfa] migrate from file: unmarshal: %v", err)
		return
	}

	if d.ID == "" || len(d.Cookies) == 0 {
		return
	}

	s.lastID = d.ID
	s.lastCookies = d.Cookies
	s.statusHistory = d.StatusHistory
	if d.LastPurchaseAt > 0 {
		s.lastPurchaseAt = time.Unix(int64(d.LastPurchaseAt), 0)
	}

	log.Printf("[spfa] migrated cookies from file, id=%s, count=%d", s.lastID, len(s.lastCookies))

	// Сохраняем в БД.
	s.saveToDB()

	// Удаляем старый файл, чтобы не мигрировать повторно.
	if err := os.Remove(legacyFile); err != nil {
		log.Printf("[spfa] remove legacy file: %v", err)
	} else {
		log.Printf("[spfa] legacy file removed")
	}
}
