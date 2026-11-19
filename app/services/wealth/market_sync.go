package wealth

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"

	marketmodel "keepnode/app/models/market"
	usermodel "keepnode/app/models/user"
	model "keepnode/app/models/wealth"
	marketservice "keepnode/app/services/market"
	"keepnode/pkg/worker"
)

func (s *Service) IsAdmin(user uuid.UUID) bool {
	var n int64
	return s.DB.Model(&usermodel.User{}).Where("id = ? AND user_role = 'admin' AND user_status = 1", user).Count(&n).Error == nil && n == 1
}
func (s *Service) MarketConfiguration() (map[string]any, error) {
	if err := s.LoadProvider(); err != nil {
		return nil, err
	}
	return map[string]any{"provider": s.Market.Provider(), "providers": []map[string]any{{"id": "eodhd", "configured": s.Market.Configured("eodhd")}, {"id": "alpha-vantage", "configured": s.Market.Configured("alpha-vantage")}}}, nil
}
func (s *Service) LoadProvider() error {
	return s.loadProvider(context.Background())
}

func (s *Service) loadProvider(ctx context.Context) error {
	s.providerMu.Lock()
	defer s.providerMu.Unlock()
	if time.Since(s.providerLoadedAt) < worker.ReconcileInterval {
		return nil
	}
	var config model.MarketConfig
	result := s.DB.WithContext(ctx).Where("id = 1").Limit(1).Find(&config)
	if result.Error != nil {
		return result.Error
	}
	provider := s.defaultProvider
	if provider == "" {
		provider = "eodhd"
	}
	if result.RowsAffected > 0 {
		provider = config.Provider
	}
	if err := s.Market.SetProvider(provider); err != nil {
		return err
	}
	s.providerLoadedAt = time.Now()
	return nil
}

// InvalidateProvider refreshes settings on this replica after a committed change.
func (s *Service) InvalidateProvider() {
	s.providerMu.Lock()
	s.providerLoadedAt = time.Time{}
	s.providerMu.Unlock()
	s.WakeMarketWorker()
}

func (s *Service) WakeMarketWorker() {
	s.marketWake.Notify()
}
func (s *Service) SetProvider(user uuid.UUID, name string) error {
	if !s.IsAdmin(user) {
		return ErrNotFound
	}
	if !s.Market.Configured(name) {
		return errors.New("configure the provider API key on the server first")
	}
	if name != "eodhd" && name != "alpha-vantage" {
		return errors.New("invalid provider")
	}
	s.providerMu.Lock()
	defer s.providerMu.Unlock()
	if err := s.DB.Save(&model.MarketConfig{ID: 1, Provider: name}).Error; err != nil {
		return err
	}
	if err := s.Market.SetProvider(name); err != nil {
		return err
	}
	s.providerLoadedAt = time.Now()
	return nil
}

// SyncStatus is the market sync state of one symbol on the market data page.
type SyncStatus struct {
	Symbol         string     `json:"symbol"`
	Status         string     `json:"status"`
	Currency       string     `json:"currency"`
	HistoryFrom    string     `json:"history_from"`
	BackfilledFrom string     `json:"backfilled_from"`
	LastPriceDate  string     `json:"last_price_date"`
	SyncedAt       *time.Time `json:"synced_at"`
	NextSyncAt     time.Time  `json:"next_sync_at"`
	QuotedAt       *time.Time `json:"quoted_at"`
	Attempts       int        `json:"attempts"`
	Error          string     `json:"error"`
}

func syncStatus(inst marketmodel.Instrument, now time.Time) SyncStatus {
	return SyncStatus{
		Symbol: inst.Symbol, Status: marketservice.SyncState(inst, now), Currency: inst.Currency,
		HistoryFrom: inst.HistoryFrom, BackfilledFrom: inst.BackfilledFrom, LastPriceDate: inst.LastPriceDate,
		SyncedAt: inst.SyncedAt, NextSyncAt: inst.NextSyncAt, QuotedAt: inst.QuotedAt,
		Attempts: inst.Attempts, Error: inst.LastError,
	}
}

// SyncStatuses lists the sync state of the user's symbols. Administrators see
// every symbol the worker keeps, including currency pairs.
func (s *Service) SyncStatuses(user uuid.UUID) ([]SyncStatus, error) {
	q := s.DB.Where("needed_at > ?", time.Now().Add(-30*24*time.Hour))
	if !s.IsAdmin(user) {
		symbols, err := marketservice.UserSymbols(s.DB, user)
		if err != nil {
			return nil, err
		}
		q = q.Where("symbol IN ?", append(symbols, ""))
	}
	rows := []marketmodel.Instrument{}
	if err := q.Order("attempts DESC, symbol").Limit(200).Find(&rows).Error; err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]SyncStatus, 0, len(rows))
	for _, row := range rows {
		out = append(out, syncStatus(row, now))
	}
	return out, nil
}

func (s *Service) syncSymbol(user uuid.UUID, symbol string) (string, error) {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if !symbolPattern.MatchString(symbol) || strings.HasPrefix(symbol, "MANUAL-") || !strings.Contains(symbol, ".") {
		return "", errors.New("invalid market data request")
	}
	if s.IsAdmin(user) {
		return symbol, nil
	}
	used, err := marketservice.UsedBy(s.DB, user, symbol)
	if err != nil {
		return "", err
	}
	if !used {
		return "", errors.New("add this asset to your watchlist or accounts first")
	}
	return symbol, nil
}

// RequestHistory makes the sync worker keep symbol's closes from `from`. The
// worker backfills the missing range and keeps the symbol current afterwards.
func (s *Service) RequestHistory(user uuid.UUID, symbol, from string) (*SyncStatus, error) {
	symbol, err := s.syncSymbol(user, symbol)
	if err != nil {
		return nil, err
	}
	if !validDate(from) {
		return nil, errors.New("invalid market data request")
	}
	return s.requestSync(symbol, from)
}

// RetrySync clears a symbol's failures and syncs it again.
func (s *Service) RetrySync(user uuid.UUID, symbol string) (*SyncStatus, error) {
	symbol, err := s.syncSymbol(user, symbol)
	if err != nil {
		return nil, err
	}
	var n int64
	if err := s.DB.Model(&marketmodel.Instrument{}).Where("symbol = ?", symbol).Count(&n).Error; err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrNotFound
	}
	return s.requestSync(symbol, "")
}

func (s *Service) requestSync(symbol, from string) (*SyncStatus, error) {
	if err := marketservice.RequestSync(s.DB, symbol, from); err != nil {
		return nil, err
	}
	s.WakeMarketWorker()
	var inst marketmodel.Instrument
	if err := s.DB.First(&inst, "symbol = ?", symbol).Error; err != nil {
		return nil, err
	}
	status := syncStatus(inst, time.Now())
	return &status, nil
}

// RunMarketWorker copies provider data into the database: one-time backfills,
// daily closes after each exchange closes, and delayed intraday quotes.
func (s *Service) RunMarketWorker(ctx context.Context) {
	process := func(ctx context.Context) (bool, error) {
		if err := s.loadProvider(ctx); err != nil {
			return false, err
		}
		return s.Sync.RunOnce(ctx)
	}
	worker.Run(
		ctx,
		s.marketWake.C(),
		worker.ReconcileInterval,
		process,
		func(err error) { log.Printf("Market sync retry pending: %v", err) },
	)
}
func (s *Service) Overrides(user uuid.UUID) ([]model.PriceOverride, error) {
	if !s.IsAdmin(user) {
		return nil, ErrNotFound
	}
	rows := []model.PriceOverride{}
	e := s.DB.Order("updated_at desc").Limit(200).Find(&rows).Error
	return rows, e
}
func (s *Service) CorrectPrice(user uuid.UUID, v model.PriceOverride) error {
	if !s.IsAdmin(user) {
		return ErrNotFound
	}
	v.Symbol = strings.ToUpper(strings.TrimSpace(v.Symbol))
	v.Reason = strings.TrimSpace(v.Reason)
	if !symbolPattern.MatchString(v.Symbol) || strings.HasPrefix(v.Symbol, "MANUAL-") || !validDate(v.Date) || !validAmount(v.Close) || v.Close <= 0 || v.Reason == "" || len(v.Reason) > 500 {
		return errors.New("a symbol, past date, positive price and reason are required")
	}
	v.EditorID = user
	return s.DB.Clauses(clause.OnConflict{UpdateAll: true}).Create(&v).Error
}
func (s *Service) DeleteCorrection(user uuid.UUID, symbol, date string) error {
	if !s.IsAdmin(user) {
		return ErrNotFound
	}
	r := s.DB.Where("symbol = ? AND date = ?", symbol, date).Delete(&model.PriceOverride{})
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}
