package market

import "time"

// Instrument is both the quote-currency cache and the market sync schedule of
// one symbol. Each row is a durable work item for the market sync worker:
// NextSyncAt says when the next daily close is due, NextQuoteAt when the next
// delayed intraday quote is due, and LeaseUntil marks a claim by one replica.
type Instrument struct {
	Symbol string `gorm:"primaryKey;type:varchar(40)" json:"symbol"`
	// Currency is "" while unknown. CurrencyCheckedAt throttles provider lookups
	// for symbols the provider could not resolve.
	Currency          string     `gorm:"type:varchar(8);not null;default:''" json:"currency"`
	CurrencyCheckedAt *time.Time `json:"-"`
	// NeededAt is refreshed while accounts, watchlists or reports use the symbol.
	// Symbols nobody needed for a while stop syncing until they are needed again.
	NeededAt time.Time `gorm:"not null;default:CURRENT_TIMESTAMP;index" json:"needed_at"`
	// HistoryFrom is the earliest close Keepfin needs. BackfilledFrom is the
	// earliest date already requested from the provider ("" before the first sync).
	HistoryFrom    string `gorm:"type:varchar(10);not null;default:''" json:"history_from"`
	BackfilledFrom string `gorm:"type:varchar(10);not null;default:''" json:"backfilled_from"`
	LastPriceDate  string `gorm:"type:varchar(10);not null;default:''" json:"last_price_date"`
	// Source is the provider that served the latest daily sync.
	Source      string     `gorm:"type:varchar(32);not null;default:''" json:"source"`
	SyncedAt    *time.Time `json:"synced_at"`
	NextSyncAt  time.Time  `gorm:"not null;default:CURRENT_TIMESTAMP;index" json:"next_sync_at"`
	QuotedAt    *time.Time `json:"quoted_at"`
	NextQuoteAt time.Time  `gorm:"not null;default:CURRENT_TIMESTAMP;index" json:"next_quote_at"`
	LeaseUntil  *time.Time `json:"-"`
	// Attempts counts consecutive failed daily syncs; it resets on success.
	Attempts  int       `gorm:"not null;default:0" json:"attempts"`
	LastError string    `gorm:"type:varchar(255);not null;default:''" json:"error"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (Instrument) TableName() string {
	return "market_instruments"
}
