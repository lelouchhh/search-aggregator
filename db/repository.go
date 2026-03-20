package db

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rent-aggregator/models"
)

// CookieRow представляет строку из таблицы cookies.
type CookieRow struct {
	ExternalID    string
	Cookies       map[string]string
	StatusHistory []int
	PurchasedAt   time.Time
}

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// SaveIfNew inserts the listing and returns true if it was new.
// Returns false (no error) if it already exists.
func (r *Repository) SaveIfNew(ctx context.Context, l models.Listing) (bool, error) {
	var id int64
	err := r.pool.QueryRow(ctx, `
		INSERT INTO listings
			(source, external_id, url, title, price, rooms, area, floor, total_floors, address, metro, image_url, published_at)
		VALUES
			($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (source, external_id) DO NOTHING
		RETURNING id
	`,
		l.Source, l.ExternalID, l.URL, l.Title,
		l.Price, l.Rooms, l.Area, l.Floor, l.TotalFloors,
		l.Address, l.Metro, l.ImageURL, l.PublishedAt,
	).Scan(&id)

	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // duplicate
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// SaveCookies сохраняет (upsert) cookies для указанного провайдера.
func (r *Repository) SaveCookies(ctx context.Context, provider, externalID string, cookies map[string]string, statusHistory []int, purchasedAt time.Time) error {
	cookiesJSON, err := json.Marshal(cookies)
	if err != nil {
		return err
	}

	_, err = r.pool.Exec(ctx, `
		INSERT INTO cookies (provider, external_id, cookies, status_history, purchased_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (provider) DO UPDATE SET
			external_id    = EXCLUDED.external_id,
			cookies        = EXCLUDED.cookies,
			status_history = EXCLUDED.status_history,
			purchased_at   = EXCLUDED.purchased_at,
			updated_at     = NOW()
	`, provider, externalID, cookiesJSON, statusHistory, purchasedAt)
	return err
}

// LatestPublishedAt возвращает время публикации самого свежего объявления для источника.
// Если объявлений нет — возвращает zero time.
func (r *Repository) LatestPublishedAt(ctx context.Context, source string) (time.Time, error) {
	var t *time.Time
	err := r.pool.QueryRow(ctx, `
		SELECT MAX(published_at) FROM listings WHERE source = $1
	`, source).Scan(&t)
	if err != nil || t == nil {
		return time.Time{}, err
	}
	return *t, nil
}

// CountBySource возвращает количество записей для источника.
func (r *Repository) CountBySource(ctx context.Context, source string) (int64, error) {
	var count int64
	err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM listings WHERE source = $1
	`, source).Scan(&count)
	return count, err
}

// LoadCookies загружает cookies для указанного провайдера. Возвращает nil, nil если не найдено.
func (r *Repository) LoadCookies(ctx context.Context, provider string) (*CookieRow, error) {
	var row CookieRow
	var cookiesJSON []byte
	var purchasedAt *time.Time

	err := r.pool.QueryRow(ctx, `
		SELECT external_id, cookies, status_history, purchased_at
		FROM cookies
		WHERE provider = $1
	`, provider).Scan(&row.ExternalID, &cookiesJSON, &row.StatusHistory, &purchasedAt)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	if err := json.Unmarshal(cookiesJSON, &row.Cookies); err != nil {
		return nil, err
	}
	if purchasedAt != nil {
		row.PurchasedAt = *purchasedAt
	}

	return &row, nil
}