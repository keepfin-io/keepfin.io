package market

import "time"

// Quote is the latest delayed intraday price stored by the market sync worker.
// Daily closes in market_prices supersede it once the session's close arrives.
type Quote struct {
	Symbol        string    `gorm:"primaryKey;type:varchar(40)" json:"symbol"`
	Price         float64   `gorm:"type:decimal(24,10);not null" json:"price"`
	PreviousClose float64   `gorm:"type:decimal(24,10);not null;default:0" json:"previous_close"`
	QuotedAt      time.Time `gorm:"not null" json:"quoted_at"`
	FetchedAt     time.Time `gorm:"not null" json:"fetched_at"`
	Source        string    `gorm:"type:varchar(32);not null;default:''" json:"source"`
}

func (Quote) TableName() string {
	return "market_quotes"
}
