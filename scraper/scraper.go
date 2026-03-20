package scraper

import (
	"context"

	"rent-aggregator/models"
)

// Scraper fetches listings from a single source.
type Scraper interface {
	Name() string
	Fetch(ctx context.Context) ([]models.Listing, error)
}