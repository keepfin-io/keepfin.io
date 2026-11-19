package market

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	marketmodel "keepnode/app/models/market"
	"keepnode/pkg/portfolio"
)

const (
	// syncLease bounds how long a crashed replica can hold an instrument.
	syncLease = 5 * time.Minute
	// neededFor stops syncing symbols that no account, watchlist or report used.
	neededFor = 30 * 24 * time.Hour
	// discoverEvery bounds how long a new symbol can wait without a read-path hint.
	discoverEvery = 5 * time.Minute
	// defaultLookback applies when no activity says how much history is needed.
	defaultLookback = 365
	// overlapDays re-reads recent closes so provider corrections are picked up.
	overlapDays = 7
	quoteBatch  = 20
	maxBackoff  = 6 * time.Hour
	// failedAttempts marks an instrument as failed in status views; the worker
	// keeps retrying with backoff so it recovers without manual action.
	failedAttempts = 3
)

// SyncSource is the provider surface the market sync worker uses. History
// returns the ID of the provider that served the closes. A source may also
// implement PublishDelay(symbol) to say when an exchange's closes appear.
type SyncSource interface {
	History(symbol, from, to string) ([]marketmodel.EODData, string, error)
	GetMultipleLivePrices([]string) ([]marketmodel.LivePrice, error)
	LookupQuoteCurrency(symbol string) (string, bool)
}

type SyncConfig struct {
	// QuoteInterval is the delay between intraday quotes while an exchange is
	// open. Zero (the default) disables intraday quotes, so each symbol costs one
	// provider request per trading day; daily closes are always synced.
	QuoteInterval time.Duration
	// RequestGap is the minimum pause between provider requests on one replica.
	RequestGap time.Duration
}

// DefaultSyncConfig syncs daily closes only, one request per second at most.
var DefaultSyncConfig = SyncConfig{RequestGap: time.Second}

// SyncConfigFromEnv reads MARKET_QUOTE_INTERVAL and MARKET_REQUEST_GAP.
func SyncConfigFromEnv() (SyncConfig, error) {
	config := DefaultSyncConfig
	for name, target := range map[string]*time.Duration{"MARKET_QUOTE_INTERVAL": &config.QuoteInterval, "MARKET_REQUEST_GAP": &config.RequestGap} {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			continue
		}
		value, err := time.ParseDuration(raw)
		if err != nil || value < 0 {
			return config, fmt.Errorf("%s must be a non-negative duration such as 15m", name)
		}
		*target = value
	}
	if config.QuoteInterval > 0 && config.QuoteInterval < time.Minute {
		return config, errors.New("MARKET_QUOTE_INTERVAL must be at least 1m or 0 to disable intraday quotes")
	}
	return config, nil
}

// Syncer copies provider data into the database. It is the only component that
// requests prices from the provider in the background; read paths use the
// stored data and call Track when something is missing.
type Syncer struct {
	db           *gorm.DB
	source       SyncSource
	config       SyncConfig
	now          func() time.Time
	lastRequest  time.Time
	discoveredAt time.Time
}

func NewSyncer(db *gorm.DB, source SyncSource, config SyncConfig) *Syncer {
	return &Syncer{db: db, source: source, config: config, now: func() time.Time { return time.Now().UTC() }}
}

// RunOnce does at most one unit of provider work. more is true when work was
// done, so the caller continues immediately instead of waiting for a wakeup.
func (s *Syncer) RunOnce(ctx context.Context) (bool, error) {
	if s.now().Sub(s.discoveredAt) >= discoverEvery {
		if err := s.Discover(ctx); err != nil {
			return false, err
		}
		s.discoveredAt = s.now()
	}
	if done, err := s.syncNextDaily(ctx); done || err != nil {
		return done, err
	}
	if s.config.QuoteInterval > 0 {
		return s.syncNextQuotes(ctx)
	}
	return false, nil
}

// Discover registers every symbol and exchange-rate pair that accounts and
// watchlists reference, with the earliest date their history is needed from.
func (s *Syncer) Discover(ctx context.Context) error {
	now := s.now()
	return s.db.WithContext(ctx).Exec(`
INSERT INTO market_instruments (symbol, history_from, needed_at, next_sync_at, next_quote_at, updated_at)
SELECT symbol, MIN(first_day), @now, @now, @now, @now FROM (
  SELECT a.symbol, to_char(a.date - interval '7 days', 'YYYY-MM-DD') AS first_day
    FROM activities a JOIN accounts acc ON acc.id = a.account_id AND acc.deleted_at IS NULL
    WHERE a.deleted_at IS NULL
  UNION ALL
  SELECT h.symbol, @lookback FROM holdings h JOIN accounts acc ON acc.id = h.account_id AND acc.deleted_at IS NULL
    WHERE h.deleted_at IS NULL
  UNION ALL
  SELECT w.symbol, @lookback FROM watch_items w
  UNION ALL
  -- Activities in another currency are converted into the account currency.
  SELECT a.currency || acc.currency || '.FOREX', to_char(a.date - interval '7 days', 'YYYY-MM-DD')
    FROM activities a JOIN accounts acc ON acc.id = a.account_id AND acc.deleted_at IS NULL
    WHERE a.deleted_at IS NULL AND a.currency <> acc.currency
  UNION ALL
  -- Reports convert account currencies into the owner's base currency.
  SELECT acc.currency || u.base_currency || '.FOREX', COALESCE(
      (SELECT to_char(MIN(a.date) - interval '7 days', 'YYYY-MM-DD') FROM activities a WHERE a.account_id = acc.id AND a.deleted_at IS NULL), @lookback)
    FROM accounts acc JOIN users u ON u.id = acc.user_id AND u.deleted_at IS NULL
    WHERE acc.deleted_at IS NULL AND acc.currency <> u.base_currency
) wanted
WHERE symbol ~ '^[A-Z0-9.^=-]{1,30}\.[A-Z0-9]{1,10}$' AND symbol NOT LIKE 'MANUAL-%'
GROUP BY symbol
ON CONFLICT (symbol) DO UPDATE SET `+trackAssignments, map[string]any{
		"now": now, "lookback": now.AddDate(0, 0, -defaultLookback).Format(dateLayout),
	}).Error
}

// trackAssignments widen history and refresh NeededAt without moving a retry
// backoff earlier. A sync is brought forward only when older history is needed.
const trackAssignments = `
  needed_at = @now,
  history_from = CASE WHEN market_instruments.history_from = '' OR excluded.history_from < market_instruments.history_from
    THEN excluded.history_from ELSE market_instruments.history_from END,
  next_sync_at = CASE WHEN market_instruments.attempts = 0 AND (market_instruments.backfilled_from = '' OR excluded.history_from < market_instruments.backfilled_from)
    THEN LEAST(market_instruments.next_sync_at, @now) ELSE market_instruments.next_sync_at END,
  updated_at = @now`

// Track asks the sync worker to keep symbol's daily closes from `from` (a
// YYYY-MM-DD date, or "" for the default lookback). It is cheap and idempotent,
// so read paths call it whenever a stored price is missing.
func Track(db *gorm.DB, symbol, from string) error {
	return track(db, symbol, from, time.Now().UTC())
}

func track(db *gorm.DB, symbol, from string, now time.Time) error {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if db == nil || !trackable(symbol) {
		return nil
	}
	if _, err := time.Parse(dateLayout, from); err != nil {
		from = now.AddDate(0, 0, -defaultLookback).Format(dateLayout)
	}
	return db.Exec(`
INSERT INTO market_instruments (symbol, history_from, needed_at, next_sync_at, next_quote_at, updated_at)
VALUES (@symbol, @from, @now, @now, @now, @now)
ON CONFLICT (symbol) DO UPDATE SET `+trackAssignments, map[string]any{"symbol": symbol, "from": from, "now": now}).Error
}

// RequestSync is an explicit refresh. A non-empty from widens the history like
// Track. It also clears failures and makes the symbol due now unless it synced
// within the last hour, so repeated requests cannot flood the provider.
func RequestSync(db *gorm.DB, symbol, from string) error {
	return requestSync(db, symbol, from, time.Now().UTC())
}

func requestSync(db *gorm.DB, symbol, from string, now time.Time) error {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if !trackable(symbol) {
		return errors.New("invalid market symbol")
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if from != "" {
			if err := track(tx, symbol, from, now); err != nil {
				return err
			}
		}
		due := `(attempts > 0 OR backfilled_from = '' OR history_from < backfilled_from OR synced_at IS NULL OR synced_at < @recent)`
		return tx.Exec(`UPDATE market_instruments SET needed_at = @now, updated_at = @now,
  attempts = CASE WHEN `+due+` THEN 0 ELSE attempts END,
  last_error = CASE WHEN `+due+` THEN '' ELSE last_error END,
  next_sync_at = CASE WHEN `+due+` THEN @now ELSE next_sync_at END
WHERE symbol = @symbol`, map[string]any{"symbol": symbol, "now": now, "recent": now.Add(-time.Hour)}).Error
	})
}

func trackable(symbol string) bool {
	return symbol != "" && len(symbol) <= 40 && !strings.HasPrefix(symbol, "MANUAL-") && strings.Contains(symbol, ".")
}

// claimDaily leases the instrument whose daily sync is most overdue.
func (s *Syncer) claimDaily(ctx context.Context) (*marketmodel.Instrument, error) {
	now := s.now()
	rows := []marketmodel.Instrument{}
	err := s.db.WithContext(ctx).Raw(`
UPDATE market_instruments SET lease_until = ? WHERE symbol = (
  SELECT symbol FROM market_instruments
  WHERE needed_at > ? AND next_sync_at <= ? AND (lease_until IS NULL OR lease_until < ?)
  ORDER BY next_sync_at, symbol LIMIT 1 FOR UPDATE SKIP LOCKED
) RETURNING *`, now.Add(syncLease), now.Add(-neededFor), now, now).Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// fetchRange returns the first date to request and whether it is a backfill.
func fetchRange(inst marketmodel.Instrument, now time.Time) (string, bool) {
	historyFrom := inst.HistoryFrom
	if historyFrom == "" {
		historyFrom = now.AddDate(0, 0, -defaultLookback).Format(dateLayout)
	}
	if inst.BackfilledFrom == "" || historyFrom < inst.BackfilledFrom || inst.LastPriceDate == "" {
		return historyFrom, true
	}
	last, err := time.Parse(dateLayout, inst.LastPriceDate)
	if err != nil {
		return historyFrom, true
	}
	return last.AddDate(0, 0, -overlapDays).Format(dateLayout), false
}

func (s *Syncer) syncNextDaily(ctx context.Context) (bool, error) {
	inst, err := s.claimDaily(ctx)
	if err != nil || inst == nil {
		return false, err
	}
	if err := s.pace(ctx); err != nil {
		return false, s.release(inst.Symbol)
	}
	now := s.now()
	from, backfill := fetchRange(*inst, now)
	// Providers interpret dates in the exchange's zone; tomorrow covers every zone.
	to := now.AddDate(0, 0, 1).Format(dateLayout)
	data, source, fetchErr := s.source.History(inst.Symbol, from, to)
	db := s.db.WithContext(context.WithoutCancel(ctx))
	var provider *ProviderError
	if errors.As(fetchErr, &provider) && provider.Budget {
		// Keepfin held the request back to stay within the plan's allowance.
		// That is not a provider failure: wait for the budget without a penalty.
		retryAt := provider.RetryAt
		if !retryAt.After(now) {
			retryAt = now.Add(time.Minute)
		}
		return true, db.Model(&marketmodel.Instrument{}).Where("symbol = ?", inst.Symbol).Updates(map[string]any{
			"lease_until": nil, "next_sync_at": retryAt,
		}).Error
	}
	rows := []marketmodel.MarketPrice{}
	last := inst.LastPriceDate
	for _, d := range data {
		if _, e := time.Parse(dateLayout, d.Date); e != nil || d.Date < from || !portfolio.ValidNumber(d.Close) || d.Close <= 0 {
			continue
		}
		rows = append(rows, marketmodel.MarketPrice{Symbol: inst.Symbol, Date: d.Date, Close: d.Close, Source: source})
		if d.Date > last {
			last = d.Date
		}
	}
	if fetchErr == nil && len(rows) == 0 && last == "" {
		fetchErr = errors.New("the provider returned no prices for this symbol")
	}
	if fetchErr == nil {
		fetchErr = db.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(rows, 500).Error
	}
	if fetchErr != nil {
		attempts := inst.Attempts + 1
		backoff := min(time.Duration(attempts*attempts)*5*time.Minute, maxBackoff)
		return true, db.Model(&marketmodel.Instrument{}).Where("symbol = ?", inst.Symbol).Updates(map[string]any{
			"lease_until": nil, "attempts": attempts, "last_error": safeSyncError(fetchErr), "next_sync_at": now.Add(backoff),
		}).Error
	}
	updates := map[string]any{
		"lease_until": nil, "attempts": 0, "last_error": "", "synced_at": now,
		"last_price_date": last, "next_sync_at": dailyAfter(inst.Symbol, last, now, s.publishDelay(inst.Symbol)),
	}
	if source != "" {
		updates["source"] = source
	}
	if backfill {
		updates["backfilled_from"] = from
	}
	if err := db.Model(&marketmodel.Instrument{}).Where("symbol = ?", inst.Symbol).Updates(updates).Error; err != nil {
		return true, err
	}
	s.resolveCurrency(ctx, *inst)
	return true, nil
}

// publishDelay is how long after a close the source publishes it.
func (s *Syncer) publishDelay(symbol string) time.Duration {
	if d, ok := s.source.(publishDelayer); ok {
		return d.PublishDelay(symbol)
	}
	return settleDelay
}

// resolveCurrency records the listing currency once per symbol. Unresolved
// symbols are asked again after a cool-down.
func (s *Syncer) resolveCurrency(ctx context.Context, inst marketmodel.Instrument) {
	if inst.Currency != "" || isFX(inst.Symbol) || inst.CurrencyCheckedAt != nil && s.now().Sub(*inst.CurrencyCheckedAt) < unresolvedRetry {
		return
	}
	if s.pace(ctx) != nil {
		return
	}
	if currency, ok := s.source.LookupQuoteCurrency(inst.Symbol); ok {
		if err := saveQuoteCurrency(s.db.WithContext(context.WithoutCancel(ctx)), inst.Symbol, currency); err != nil {
			log.Printf("Market sync could not store the quote currency of %s: %v", inst.Symbol, err)
		}
	}
}

// syncNextQuotes refreshes delayed intraday quotes for open exchanges. Closed
// exchanges are rescheduled to their next open without a provider request.
func (s *Syncer) syncNextQuotes(ctx context.Context) (bool, error) {
	now := s.now()
	claimed := []marketmodel.Instrument{}
	// Claiming moves NextQuoteAt forward, which doubles as the lease.
	err := s.db.WithContext(ctx).Raw(`
UPDATE market_instruments SET next_quote_at = ? WHERE symbol IN (
  SELECT symbol FROM market_instruments
  WHERE needed_at > ? AND next_quote_at <= ? AND last_price_date <> '' AND symbol NOT LIKE '%.FOREX'
  ORDER BY next_quote_at, symbol LIMIT ? FOR UPDATE SKIP LOCKED
) RETURNING symbol`, now.Add(s.config.QuoteInterval), now.Add(-neededFor), now, quoteBatch).Scan(&claimed).Error
	if err != nil || len(claimed) == 0 {
		return false, err
	}
	db := s.db.WithContext(context.WithoutCancel(ctx))
	open := []string{}
	for _, inst := range claimed {
		if sessionOf(inst.Symbol).isOpen(now) {
			open = append(open, inst.Symbol)
			continue
		}
		next := nextQuote(inst.Symbol, now, s.config.QuoteInterval)
		if err := db.Model(&marketmodel.Instrument{}).Where("symbol = ?", inst.Symbol).Update("next_quote_at", next).Error; err != nil {
			return true, err
		}
	}
	if len(open) == 0 {
		return true, nil
	}
	if err := s.pace(ctx); err != nil {
		return false, nil
	}
	quotes, err := s.source.GetMultipleLivePrices(open)
	if err != nil {
		// Quotes are best effort; the next interval retries them.
		log.Printf("Market sync could not refresh %d quotes: %s", len(open), safeSyncError(err))
		return true, nil
	}
	wanted := map[string]bool{}
	for _, symbol := range open {
		wanted[symbol] = true
	}
	stored := []string{}
	for _, q := range quotes {
		symbol := strings.ToUpper(q.Code)
		if !wanted[symbol] || !portfolio.ValidNumber(q.Close) || q.Close <= 0 {
			continue
		}
		if err := StoreQuote(db, symbol, q, now); err != nil {
			return true, err
		}
		stored = append(stored, symbol)
	}
	if len(stored) > 0 {
		return true, db.Model(&marketmodel.Instrument{}).Where("symbol IN ?", stored).Update("quoted_at", now).Error
	}
	return true, nil
}

// StoreQuote saves a provider quote. Missing provider timestamps use now.
func StoreQuote(db *gorm.DB, symbol string, q marketmodel.LivePrice, now time.Time) error {
	quotedAt := now
	if q.Timestamp > 0 {
		quotedAt = time.Unix(q.Timestamp, 0).UTC()
	}
	previous := q.PreviousClose
	if !portfolio.ValidNumber(previous) || previous < 0 {
		previous = 0
	}
	return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&marketmodel.Quote{
		Symbol: symbol, Price: q.Close, PreviousClose: previous, QuotedAt: quotedAt, FetchedAt: now, Source: q.Source,
	}).Error
}

// pace keeps RequestGap between provider requests made by this replica.
func (s *Syncer) pace(ctx context.Context) error {
	if wait := s.config.RequestGap - time.Since(s.lastRequest); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	s.lastRequest = time.Now()
	return nil
}

func (s *Syncer) release(symbol string) error {
	return s.db.Model(&marketmodel.Instrument{}).Where("symbol = ?", symbol).Update("lease_until", nil).Error
}

// safeSyncError keeps provider details that are safe to show administrators.
func safeSyncError(err error) string {
	var provider *ProviderError
	message := err.Error()
	if errors.As(err, &provider) {
		message = provider.Error()
	}
	if len(message) > 255 {
		message = message[:255]
	}
	return message
}
