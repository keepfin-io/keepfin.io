package wealth

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	marketmodel "keepnode/app/models/market"
	model "keepnode/app/models/wealth"
	marketservice "keepnode/app/services/market"
	"keepnode/pkg/worker"
)

func TestMarketProviderCacheAndInvalidation(t *testing.T) {
	db := wealthDB(t)
	s := New(db, marketservice.NewMarketService(), nil, nil)
	var queries atomic.Int64
	if err := db.Callback().Query().Before("gorm:query").Register("count_config_queries", func(tx *gorm.DB) {
		if tx.Statement.Table == "market_configs" {
			queries.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := s.LoadProvider(); err != nil {
			t.Fatal(err)
		}
	}
	if queries.Load() != 1 {
		t.Fatal("missing configuration must be cached too")
	}
	if err := db.Create(&model.MarketConfig{ID: 1, Provider: "alpha-vantage"}).Error; err != nil {
		t.Fatal(err)
	}
	s.InvalidateProvider()
	if err := s.LoadProvider(); err != nil || s.Market.Provider() != "alpha-vantage" || queries.Load() != 2 {
		t.Fatalf("configuration notification did not refresh provider: %v", err)
	}
	if err := db.Model(&model.MarketConfig{}).Where("id = 1").Update("provider", "eodhd").Error; err != nil {
		t.Fatal(err)
	}
	s.providerLoadedAt = time.Now().Add(-2 * worker.ReconcileInterval)
	if err := s.LoadProvider(); err != nil || s.Market.Provider() != "eodhd" || queries.Load() != 3 {
		t.Fatalf("cache expiry did not recover a missed notification: %v", err)
	}
}

func TestMarketWorkerWakesAndPreservesRetryDelay(t *testing.T) {
	// With no provider credentials every request fails locally, so the test
	// never reaches a real provider.
	t.Setenv("EODHD_API_TOKEN", "")
	t.Setenv("TIINGO_API_TOKEN", "")
	t.Setenv("ALPHA_VANTAGE_API_KEY", "")
	t.Setenv("MARKET_DATA_PROVIDER", "eodhd")
	db := wealthDB(t)
	s := New(db, marketservice.NewMarketService(), nil, nil)
	s.Sync = marketservice.NewSyncer(db, s.Market, marketservice.SyncConfig{})
	user := fixtureUser(t, db)
	if err := db.Model(&user).Update("user_role", "admin").Error; err != nil {
		t.Fatal(err)
	}
	var queries atomic.Int64
	count := func(*gorm.DB) { queries.Add(1) }
	if err := db.Callback().Query().After("gorm:query").Register("count_worker_queries", count); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Raw().After("gorm:raw").Register("count_worker_raw", count); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Row().After("gorm:row").Register("count_worker_rows", count); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.RunMarketWorker(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitMarket(t, func() bool { return queries.Load() >= 3 })
	time.Sleep(50 * time.Millisecond)
	before := queries.Load()
	time.Sleep(100 * time.Millisecond)
	if queries.Load() != before {
		t.Fatal("idle worker queried again without an event")
	}
	from := time.Now().UTC().AddDate(0, 0, -10).Format("2006-01-02")
	status, err := s.RequestHistory(user.ID, "ABC.US", from)
	if err != nil || status.Symbol != "ABC.US" || status.HistoryFrom != from {
		t.Fatalf("history request %+v %v", status, err)
	}
	// A missing provider key fails locally, so no external request is needed to
	// verify retry scheduling.
	waitMarket(t, func() bool {
		var current marketmodel.Instrument
		return db.First(&current, "symbol = ?", "ABC.US").Error == nil && current.Attempts == 1 && current.NextSyncAt.After(time.Now()) && current.LastError != ""
	})
	s.WakeMarketWorker()
	time.Sleep(100 * time.Millisecond)
	var current marketmodel.Instrument
	if err := db.First(&current, "symbol = ?", "ABC.US").Error; err != nil || current.Attempts != 1 {
		t.Fatalf("notification bypassed retry delay: attempts=%d err=%v", current.Attempts, err)
	}
	statuses, err := s.SyncStatuses(user.ID)
	if err != nil || len(statuses) != 1 || statuses[0].Status != "queued" || statuses[0].Error == "" {
		t.Fatalf("admin sync status %+v %v", statuses, err)
	}
	retried, err := s.RetrySync(user.ID, "ABC.US")
	if err != nil || retried.Attempts != 0 {
		t.Fatalf("retry %+v %v", retried, err)
	}
	if _, err := s.RetrySync(user.ID, "UNKNOWN.US"); err != ErrNotFound {
		t.Fatalf("retry of an unknown symbol: %v", err)
	}
}

func waitMarket(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("worker did not react before the fallback interval")
}
