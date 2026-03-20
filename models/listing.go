package models

import "time"

type Source string

const (
	SourceCian  Source = "cian"
	SourceAvito Source = "avito"
)

type Listing struct {
	ExternalID    string
	Source        Source
	URL           string
	Title         string
	Price         int64   // руб/мес
	Rooms         int     // 0=студия
	Area          float64 // м²
	Floor         int
	TotalFloors   int
	Address       string
	Metro         string // название станции
	MetroDistance  string // "5 мин. пешком", "10 мин. на транспорте"
	ImageURL      string
	PublishedAt   time.Time
}