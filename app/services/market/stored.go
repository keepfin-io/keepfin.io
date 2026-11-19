package market

import (
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	marketmodel "keepnode/app/models/market"
	wealthmodel "keepnode/app/models/wealth"
)

// StoredHistory returns stored daily closes between from and to (YYYY-MM-DD,
// inclusive), with corrections applied and today's delayed quote appended
// while the session's close is not stored yet.
func StoredHistory(db *gorm.DB, symbol, from, to string) ([]marketmodel.EODData, error) {
	start, err := time.Parse(dateLayout, from)
	if err != nil {
		return nil, errors.New("from must be a YYYY-MM-DD date")
	}
	end, err := time.Parse(dateLayout, to)
	if err != nil || end.Before(start) {
		return nil, errors.New("to must be a YYYY-MM-DD date on or after from")
	}
	book := NewPriceBook(db, start, end)
	book.load(symbol)
	if err := book.failures[symbol]; err != nil {
		return nil, err
	}
	out := []marketmodel.EODData{}
	for _, row := range book.series[symbol] {
		if row.Date >= from && row.Date <= to {
			out = append(out, marketmodel.EODData{Date: row.Date, Close: row.Close})
		}
	}
	return out, nil
}

// StoredQuotes returns the latest stored price of each symbol: the delayed
// intraday quote while it is newer than the last close, otherwise the last
// close compared with the one before it. Symbols without data are omitted.
func StoredQuotes(db *gorm.DB, symbols []string) ([]marketmodel.LivePrice, error) {
	out := []marketmodel.LivePrice{}
	if len(symbols) == 0 {
		return out, nil
	}
	closes := []marketmodel.MarketPrice{}
	if err := db.Raw(`SELECT symbol, date, close, source FROM (
  SELECT symbol, date, close, source, row_number() OVER (PARTITION BY symbol ORDER BY date DESC) AS position
  FROM market_prices WHERE symbol IN ?
) latest WHERE position <= 2`, symbols).Scan(&closes).Error; err != nil {
		return nil, err
	}
	overrides := []wealthmodel.PriceOverride{}
	recent := time.Now().UTC().AddDate(0, 0, -30).Format(dateLayout)
	if err := db.Where("symbol IN ? AND date >= ?", symbols, recent).Find(&overrides).Error; err != nil {
		return nil, err
	}
	corrected := map[string]float64{}
	for _, o := range overrides {
		corrected[o.Symbol+"|"+o.Date] = o.Close
	}
	bySymbol := map[string][]marketmodel.MarketPrice{}
	for _, c := range closes {
		if v, ok := corrected[c.Symbol+"|"+c.Date]; ok {
			c.Close, c.Source = v, "correction"
		}
		bySymbol[c.Symbol] = append(bySymbol[c.Symbol], c)
	}
	quotes := []marketmodel.Quote{}
	if err := db.Where("symbol IN ?", symbols).Find(&quotes).Error; err != nil {
		return nil, err
	}
	quoteOf := map[string]marketmodel.Quote{}
	for _, q := range quotes {
		quoteOf[q.Symbol] = q
	}
	for _, symbol := range symbols {
		rows := bySymbol[symbol]
		sort.Slice(rows, func(i, j int) bool { return rows[i].Date > rows[j].Date })
		lp := marketmodel.LivePrice{Code: symbol}
		q, hasQuote := quoteOf[symbol]
		switch {
		case hasQuote && (len(rows) == 0 || sessionDate(symbol, q.QuotedAt) > rows[0].Date):
			lp.Close, lp.PreviousClose, lp.Timestamp, lp.Source = q.Price, q.PreviousClose, q.QuotedAt.Unix(), q.Source
			if lp.PreviousClose <= 0 && len(rows) > 0 {
				lp.PreviousClose = rows[0].Close
			}
		case len(rows) > 0:
			day, _ := time.Parse(dateLayout, rows[0].Date)
			lp.Close, lp.Timestamp, lp.Source = rows[0].Close, day.Unix(), rows[0].Source
			if len(rows) > 1 {
				lp.PreviousClose = rows[1].Close
			}
		default:
			continue
		}
		if lp.PreviousClose > 0 {
			lp.Change = lp.Close - lp.PreviousClose
			lp.ChangeP = lp.Change / lp.PreviousClose * 100
		}
		out = append(out, lp)
	}
	return out, nil
}

// UsedBy reports whether the user's accounts or watchlist reference symbol.
// Users may only ask the sync worker for symbols they use.
func UsedBy(db *gorm.DB, user uuid.UUID, symbol string) (bool, error) {
	var n int64
	err := db.Raw(`SELECT COUNT(*) FROM (
  SELECT 1 FROM holdings h JOIN accounts acc ON acc.id = h.account_id AND acc.deleted_at IS NULL
    WHERE acc.user_id = ? AND h.symbol = ? AND h.deleted_at IS NULL
  UNION ALL
  SELECT 1 FROM activities a JOIN accounts acc ON acc.id = a.account_id AND acc.deleted_at IS NULL
    WHERE acc.user_id = ? AND a.symbol = ? AND a.deleted_at IS NULL
  UNION ALL
  SELECT 1 FROM watch_items WHERE user_id = ? AND symbol = ?
) used`, user, symbol, user, symbol, user, symbol).Scan(&n).Error
	return n > 0, err
}

// UserSymbols lists the market symbols referenced by the user's accounts and watchlist.
func UserSymbols(db *gorm.DB, user uuid.UUID) ([]string, error) {
	symbols := []string{}
	err := db.Raw(`SELECT DISTINCT symbol FROM (
  SELECT h.symbol FROM holdings h JOIN accounts acc ON acc.id = h.account_id AND acc.deleted_at IS NULL
    WHERE acc.user_id = ? AND h.deleted_at IS NULL
  UNION ALL
  SELECT a.symbol FROM activities a JOIN accounts acc ON acc.id = a.account_id AND acc.deleted_at IS NULL
    WHERE acc.user_id = ? AND a.deleted_at IS NULL
  UNION ALL
  SELECT symbol FROM watch_items WHERE user_id = ?
) used WHERE symbol LIKE '%.%' AND symbol NOT LIKE 'MANUAL-%'`, user, user, user).Scan(&symbols).Error
	return symbols, err
}

// SyncState summarizes an instrument for status views.
func SyncState(inst marketmodel.Instrument, now time.Time) string {
	switch {
	case inst.LeaseUntil != nil && inst.LeaseUntil.After(now):
		return "running"
	case inst.Attempts >= failedAttempts:
		return "failed"
	case inst.Attempts > 0 || inst.BackfilledFrom == "" || inst.HistoryFrom != "" && inst.HistoryFrom < inst.BackfilledFrom:
		return "queued"
	}
	return "complete"
}
