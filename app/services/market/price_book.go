package market

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	accountmodel "keepnode/app/models/account"
	activitymodel "keepnode/app/models/activity"
	marketmodel "keepnode/app/models/market"
	wealthmodel "keepnode/app/models/wealth"
	"keepnode/pkg/portfolio"
)

type priceBook struct {
	db       *gorm.DB
	from, to time.Time
	series   map[string][]marketmodel.MarketPrice
	failures map[string]error
	quotes   map[string]string
}

// NewPriceBook shares persisted daily prices and FX rates within one
// calculation. It reads only the database: missing prices are reported as
// unavailable and handed to the market sync worker through Track.
func NewPriceBook(db *gorm.DB, from, to time.Time) *priceBook {
	return &priceBook{
		db:   db,
		from: portfolio.Day(from).AddDate(0, 0, -7), to: portfolio.Day(to),
		series: map[string][]marketmodel.MarketPrice{}, failures: map[string]error{},
		quotes: map[string]string{},
	}
}

func (b *priceBook) load(symbol string) {
	if _, ok := b.series[symbol]; ok {
		return
	}
	rows := []marketmodel.MarketPrice{}
	if b.db == nil {
		b.series[symbol] = rows
		return
	}
	if strings.HasPrefix(symbol, "MANUAL-") {
		var asset wealthmodel.ManualAsset
		if err := b.db.First(&asset, "symbol = ?", symbol).Error; err != nil {
			b.failures[symbol] = err
			b.series[symbol] = rows
			return
		}
		vals := []wealthmodel.ManualValuation{}
		if err := b.db.Where("asset_id = ? AND date <= ?", asset.ID, b.to.Format(dateLayout)).Order("date").Find(&vals).Error; err != nil {
			b.failures[symbol] = err
		}
		for _, v := range vals {
			rows = append(rows, marketmodel.MarketPrice{Symbol: symbol, Date: v.Date, Close: v.Price})
		}
		b.series[symbol] = rows
		return
	}
	if err := b.db.Where("symbol = ? AND date >= ? AND date <= ?", symbol, b.from.Format(dateLayout), b.to.Format(dateLayout)).Order("date").Find(&rows).Error; err != nil {
		b.failures[symbol] = err
		b.series[symbol] = rows
		return
	}
	// A delayed intraday quote values the current session until its close arrives.
	quotes := []marketmodel.Quote{}
	if !isFX(symbol) && b.db.Where("symbol = ?", symbol).Limit(1).Find(&quotes).Error == nil && len(quotes) == 1 {
		day := sessionDate(symbol, quotes[0].QuotedAt)
		if day >= b.from.Format(dateLayout) && day <= b.to.Format(dateLayout) && (len(rows) == 0 || day > rows[len(rows)-1].Date) {
			rows = append(rows, marketmodel.MarketPrice{Symbol: symbol, Date: day, Close: quotes[0].Price})
		}
	}
	// Explicit corrections take precedence over every provider and cached close.
	overrides := []wealthmodel.PriceOverride{}
	if err := b.db.Where("symbol = ? AND date >= ? AND date <= ?", symbol, b.from.Format(dateLayout), b.to.Format(dateLayout)).Find(&overrides).Error; err != nil {
		b.failures[symbol] = err
	} else {
		byDate := map[string]marketmodel.MarketPrice{}
		for _, row := range rows {
			byDate[row.Date] = row
		}
		for _, row := range overrides {
			byDate[row.Date] = marketmodel.MarketPrice{Symbol: symbol, Date: row.Date, Close: row.Close}
		}
		rows = rows[:0]
		for _, row := range byDate {
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Date < rows[j].Date })
	b.series[symbol] = rows
}

// track hands a missing symbol to the sync worker. Inside a transaction the
// hint is skipped because a rollback would discard it; the worker's discovery
// covers every symbol and currency pair stored in the ledger.
func (b *priceBook) track(symbol string) {
	if b.db == nil || strings.HasPrefix(symbol, "MANUAL-") {
		return
	}
	if b.db.Statement != nil {
		if _, inTx := b.db.Statement.ConnPool.(gorm.TxCommitter); inTx {
			return
		}
	}
	if err := Track(b.db, symbol, b.from.Format(dateLayout)); err != nil {
		log.Printf("Price book could not request market data for %s: %v", symbol, err)
	}
}

// Price returns the latest available close within the supported date window.
func (b *priceBook) Price(symbol string, date time.Time) (float64, string, error) {
	price, day, err := b.lookup(symbol, date)
	if err != nil {
		b.track(symbol)
	}
	return price, day, err
}

func (b *priceBook) lookup(symbol string, date time.Time) (float64, string, error) {
	b.load(symbol)
	day := date.UTC().Format(dateLayout)
	rows := b.series[symbol]
	i := sort.Search(len(rows), func(i int) bool { return rows[i].Date > day }) - 1
	if i >= 0 {
		d, err := time.Parse(dateLayout, rows[i].Date)
		if err == nil && (strings.HasPrefix(symbol, "MANUAL-") || portfolio.Day(date).Sub(d) <= 7*24*time.Hour) {
			return rows[i].Close, rows[i].Date, nil
		}
	}
	return 0, "", fmt.Errorf("price unavailable: %s (%s)", symbol, day)
}

// QuoteCurrency returns the currency of symbol's prices, or fallback when unknown.
func (b *priceBook) QuoteCurrency(symbol, fallback string) string {
	c, ok := b.quotes[symbol]
	if !ok {
		c = QuoteCurrency(b.db, nil, symbol)
		b.quotes[symbol] = c
	}
	if c == "" {
		return fallback
	}
	return c
}

// PriceIn returns symbol's close converted from its quote currency into
// currency. When the quote currency is unknown, both are assumed to match.
func (b *priceBook) PriceIn(symbol, currency string, date time.Time) (float64, string, error) {
	price, day, err := b.Price(symbol, date)
	if err != nil {
		return 0, "", err
	}
	quote := b.QuoteCurrency(symbol, currency)
	if quote == currency {
		return price, day, nil
	}
	rate, err := b.Rate(quote, currency, date)
	if err != nil {
		return 0, "", err
	}
	return portfolio.Mul(price, rate), day, nil
}

// Rate resolves a direct or inverse historical exchange rate.
func (b *priceBook) Rate(from, to string, date time.Time) (float64, error) {
	if from == to {
		return 1, nil
	}
	if m, ok := minorUnits[from]; ok {
		rate, err := b.Rate(m.major, to, date)
		if err != nil {
			return 0, err
		}
		return portfolio.Mul(rate, m.factor), nil
	}
	if m, ok := minorUnits[to]; ok {
		rate, err := b.Rate(from, m.major, date)
		if err != nil {
			return 0, err
		}
		return portfolio.Div(rate, m.factor), nil
	}
	v, _, err := b.lookup(from+to+".FOREX", date)
	if err == nil {
		return v, nil
	}
	inverse, _, e := b.lookup(to+from+".FOREX", date)
	if e == nil {
		return portfolio.Div(1, inverse), nil
	}
	// Either direction converts; request only one pair.
	b.track(from + to + ".FOREX")
	return 0, fmt.Errorf("exchange rate unavailable: %s/%s on %s; enter the actual transaction rate", from, to, date.Format("2006-01-02"))
}

// ResolveOpeningRates fills missing FX rates on migrated opening positions.
func ResolveOpeningRates(
	db *gorm.DB,
	account accountmodel.Account,
	events []activitymodel.Activity,
) error {
	for i := range events {
		a := &events[i]
		if !a.Ledger || a.ExchangeRate > 0 {
			continue
		}
		if a.Type != "opening" {
			return errors.New("activity exchange rate is missing")
		}
		rate, err := NewPriceBook(db, a.Date, a.Date).Rate(a.Currency, account.Currency, a.Date)
		if err != nil {
			return err
		}
		a.ExchangeRate = rate
		if err := db.Model(&activitymodel.Activity{}).Where("id = ? AND exchange_rate = 0", a.ID).Update("exchange_rate", rate).Error; err != nil {
			return err
		}
	}
	return nil
}
