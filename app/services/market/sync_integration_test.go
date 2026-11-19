package market

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	accountmodel "keepnode/app/models/account"
	activitymodel "keepnode/app/models/activity"
	marketmodel "keepnode/app/models/market"
	usermodel "keepnode/app/models/user"
	wealthmodel "keepnode/app/models/wealth"
	"keepnode/platform/database"
)

func syncDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("PORTFOLIO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("PORTFOLIO_TEST_DATABASE_URL is required")
	}
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	schema := "market_sync_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err = admin.Exec(fmt.Sprintf("CREATE SCHEMA %q", schema)).Error; err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(dsn)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := gorm.Open(postgres.Open(u.String()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		sqlDB.Close()
		admin.Exec(fmt.Sprintf("DROP SCHEMA %q CASCADE", schema))
		a, _ := admin.DB()
		a.Close()
	})
	if err = database.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	return db
}

// fakeSource serves weekday closes from the requested start up to a
// per-symbol "available through" date, like a provider before the next close.
type fakeSource struct {
	mu        sync.Mutex
	through   map[string]string
	err       error
	history   []string
	quotes    [][]string
	quoteTime time.Time
	// today caps the series like a real provider, which has no future closes.
	today func() string
}

func (f *fakeSource) History(symbol, from, to string) ([]marketmodel.EODData, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history = append(f.history, symbol+" "+from)
	if f.err != nil {
		return nil, "", f.err
	}
	last := to
	if f.today != nil && f.today() < last {
		last = f.today()
	}
	if through, ok := f.through[symbol]; ok && through < last {
		last = through
	}
	out := []marketmodel.EODData{}
	day, _ := time.Parse(dateLayout, from)
	for i := 0; day.Format(dateLayout) <= last; day = day.AddDate(0, 0, 1) {
		if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			continue
		}
		i++
		out = append(out, marketmodel.EODData{Date: day.Format(dateLayout), Close: 100 + float64(i)})
	}
	return out, "fake", nil
}

func (f *fakeSource) GetMultipleLivePrices(symbols []string) ([]marketmodel.LivePrice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.quotes = append(f.quotes, append([]string{}, symbols...))
	out := []marketmodel.LivePrice{}
	for _, symbol := range symbols {
		out = append(out, marketmodel.LivePrice{Code: symbol, Close: 11, PreviousClose: 10, Timestamp: f.quoteTime.Unix(), Source: "fake"})
	}
	return out, nil
}

func (f *fakeSource) LookupQuoteCurrency(symbol string) (string, bool) {
	return map[string]string{"ABC.US": "USD", "XYZ.IS": "TRY"}[symbol], true
}

func (f *fakeSource) takeHistory() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.history
	f.history = nil
	return calls
}

func drain(t *testing.T, s *Syncer) {
	t.Helper()
	for range 100 {
		more, err := s.RunOnce(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			return
		}
	}
	t.Fatal("sync worker did not become idle")
}

func instrument(t *testing.T, db *gorm.DB, symbol string) marketmodel.Instrument {
	t.Helper()
	var inst marketmodel.Instrument
	if err := db.First(&inst, "symbol = ?", symbol).Error; err != nil {
		t.Fatalf("%s: %v", symbol, err)
	}
	return inst
}

func sameCalls(t *testing.T, got []string, want ...string) {
	t.Helper()
	seen := map[string]int{}
	for _, call := range got {
		seen[call]++
	}
	for _, call := range want {
		if seen[call] != 1 {
			t.Fatalf("provider calls %v, want each of %v once", got, want)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("provider calls %v, want %v", got, want)
	}
}

func TestSyncerBackfillsOnceThenFollowsExchangeCloses(t *testing.T) {
	db := syncDB(t)
	user := usermodel.User{Email: uuid.NewString() + "@sync.test", BaseCurrency: "USD"}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	usd := accountmodel.Account{UserID: user.ID, AccountName: "USD", Currency: "USD"}
	eur := accountmodel.Account{UserID: user.ID, AccountName: "EUR", Currency: "EUR"}
	if err := db.Create(&usd).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&eur).Error; err != nil {
		t.Fatal(err)
	}
	for _, a := range []activitymodel.Activity{
		{AccountID: usd.ID, Symbol: "ABC.US", Type: "buy", Date: utc("2025-12-01T00:00:00Z"), Quantity: 1, UnitPrice: 100, Currency: "USD"},
		// A USD trade in a EUR account needs USD/EUR; the EUR account needs EUR/USD for reports.
		{AccountID: eur.ID, Symbol: "ABC.US", Type: "buy", Date: utc("2025-12-10T00:00:00Z"), Quantity: 1, UnitPrice: 100, Currency: "USD"},
		// Cash movements use the currency as their symbol and are not market symbols.
		{AccountID: usd.ID, Symbol: "USD", Type: "deposit", Date: utc("2025-11-01T00:00:00Z"), Quantity: 1, UnitPrice: 50, Currency: "USD"},
	} {
		if err := db.Create(&a).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&wealthmodel.WatchItem{UserID: user.ID, Symbol: "XYZ.IS", Currency: "TRY"}).Error; err != nil {
		t.Fatal(err)
	}

	now := utc("2026-01-13T22:00:00Z") // Tuesday, after the US close
	source := &fakeSource{through: map[string]string{}, today: func() string { return now.Format(dateLayout) }}
	s := NewSyncer(db, source, SyncConfig{})
	s.now = func() time.Time { return now }
	drain(t, s)
	sameCalls(t, source.takeHistory(), "ABC.US 2025-11-24", "XYZ.IS 2025-01-13", "USDEUR.FOREX 2025-12-03", "EURUSD.FOREX 2025-12-03")
	var count int64
	db.Model(&marketmodel.Instrument{}).Count(&count)
	if count != 4 {
		t.Fatalf("instruments = %d; cash symbols must not be synced", count)
	}
	abc := instrument(t, db, "ABC.US")
	if abc.BackfilledFrom != "2025-11-24" || abc.LastPriceDate != "2026-01-13" || abc.Currency != "USD" || abc.Attempts != 0 || abc.LeaseUntil != nil {
		t.Fatalf("backfilled instrument %+v", abc)
	}
	if !abc.NextSyncAt.Equal(utc("2026-01-14T21:30:00Z")) || SyncState(abc, now) != "complete" {
		t.Fatalf("next US sync %s (%s)", abc.NextSyncAt.UTC(), SyncState(abc, now))
	}
	if xyz := instrument(t, db, "XYZ.IS"); !xyz.NextSyncAt.Equal(utc("2026-01-14T15:40:00Z")) || xyz.Currency != "TRY" {
		t.Fatalf("next BIST sync %+v", xyz)
	}
	db.Model(&marketmodel.MarketPrice{}).Where("symbol = ?", "ABC.US").Count(&count)
	if count != 37 {
		t.Fatalf("stored ABC.US closes = %d", count)
	}

	// Rediscovery and an idle worker must not request anything again.
	s.discoveredAt = time.Time{}
	drain(t, s)
	if calls := source.takeHistory(); len(calls) != 0 {
		t.Fatalf("idle worker requested %v", calls)
	}

	// Wednesday after both closes: incremental requests with a 7 day overlap.
	now = utc("2026-01-14T22:31:00Z")
	drain(t, s)
	sameCalls(t, source.takeHistory(), "ABC.US 2026-01-06", "XYZ.IS 2026-01-06", "USDEUR.FOREX 2026-01-06", "EURUSD.FOREX 2026-01-06")
	if abc = instrument(t, db, "ABC.US"); abc.LastPriceDate != "2026-01-14" || abc.BackfilledFrom != "2025-11-24" {
		t.Fatalf("incremental sync %+v", abc)
	}

	// Thursday's close is late: re-check hourly instead of waiting a day.
	source.through["ABC.US"] = "2026-01-14"
	now = utc("2026-01-15T21:31:00Z")
	drain(t, s)
	if abc = instrument(t, db, "ABC.US"); abc.LastPriceDate != "2026-01-14" || !abc.NextSyncAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("late close schedule %+v", abc)
	}

	// An older activity widens the history and triggers a one-time backfill.
	if err := db.Create(&activitymodel.Activity{AccountID: usd.ID, Symbol: "ABC.US", Type: "buy", Date: utc("2025-06-02T00:00:00Z"), Quantity: 1, UnitPrice: 90, Currency: "USD"}).Error; err != nil {
		t.Fatal(err)
	}
	source.takeHistory()
	s.discoveredAt = time.Time{}
	drain(t, s)
	calls := source.takeHistory()
	if len(calls) == 0 || calls[0] != "ABC.US 2025-05-26" {
		t.Fatalf("history backfill calls %v", calls)
	}
	if abc = instrument(t, db, "ABC.US"); abc.BackfilledFrom != "2025-05-26" {
		t.Fatalf("widened backfill %+v", abc)
	}
}

func TestSyncerBacksOffFailuresAndRecoversOnRequest(t *testing.T) {
	db := syncDB(t)
	source := &fakeSource{err: &ProviderError{StatusCode: 429}}
	s := NewSyncer(db, source, SyncConfig{})
	now := utc("2026-01-13T22:00:00Z")
	s.now = func() time.Time { return now }
	if err := track(db, "ABC.US", "2026-01-01", now); err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	abc := instrument(t, db, "ABC.US")
	if abc.Attempts != 1 || !abc.NextSyncAt.Equal(now.Add(5*time.Minute)) || !strings.Contains(abc.LastError, "too many requests") || abc.LeaseUntil != nil {
		t.Fatalf("first failure %+v", abc)
	}
	// Read paths keep asking for the symbol; that must not bypass the backoff.
	if err := track(db, "ABC.US", "2025-01-01", now); err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	if calls := source.takeHistory(); len(calls) != 1 {
		t.Fatalf("backoff bypassed: %v", calls)
	}
	for _, wait := range []time.Duration{5 * time.Minute, 20 * time.Minute} {
		now = now.Add(wait)
		drain(t, s)
	}
	if abc = instrument(t, db, "ABC.US"); abc.Attempts != 3 || SyncState(abc, now) != "failed" || abc.HistoryFrom != "2025-01-01" {
		t.Fatalf("third failure %+v", abc)
	}
	source.err = nil
	if err := requestSync(db, "ABC.US", "", now); err != nil {
		t.Fatal(err)
	}
	if abc = instrument(t, db, "ABC.US"); abc.Attempts != 0 || SyncState(abc, now) != "queued" {
		t.Fatalf("explicit refresh %+v", abc)
	}
	source.takeHistory()
	drain(t, s)
	sameCalls(t, source.takeHistory(), "ABC.US 2025-01-01")
	if abc = instrument(t, db, "ABC.US"); abc.LastError != "" || abc.BackfilledFrom != "2025-01-01" {
		t.Fatalf("recovered %+v", abc)
	}
	// A second explicit refresh within the hour does nothing.
	if err := requestSync(db, "ABC.US", "", now); err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	if calls := source.takeHistory(); len(calls) != 0 {
		t.Fatalf("refresh flood: %v", calls)
	}
}

func TestSyncerQuotesOpenExchangesAndValuesTheSession(t *testing.T) {
	db := syncDB(t)
	now := utc("2026-01-13T16:00:00Z") // New York open, Istanbul closed
	source := &fakeSource{quoteTime: now}
	s := NewSyncer(db, source, SyncConfig{QuoteInterval: 15 * time.Minute})
	s.now = func() time.Time { return now }
	s.discoveredAt = now
	for _, symbol := range []string{"ABC.US", "XYZ.IS", "EURUSD.FOREX"} {
		inst := marketmodel.Instrument{Symbol: symbol, NeededAt: now, HistoryFrom: "2026-01-01", BackfilledFrom: "2026-01-01", LastPriceDate: "2026-01-12", NextSyncAt: now.Add(time.Hour), NextQuoteAt: now.Add(-time.Minute)}
		if err := db.Create(&inst).Error; err != nil {
			t.Fatal(err)
		}
	}
	for date, close := range map[string]float64{"2026-01-09": 9, "2026-01-12": 10} {
		if err := db.Create(&marketmodel.MarketPrice{Symbol: "ABC.US", Date: date, Close: close}).Error; err != nil {
			t.Fatal(err)
		}
	}
	drain(t, s)
	if len(source.quotes) != 1 || len(source.quotes[0]) != 1 || source.quotes[0][0] != "ABC.US" {
		t.Fatalf("quote requests %v; only open exchanges and no FX", source.quotes)
	}
	if abc := instrument(t, db, "ABC.US"); !abc.NextQuoteAt.Equal(now.Add(15*time.Minute)) || abc.QuotedAt == nil {
		t.Fatalf("quoted instrument %+v", abc)
	}
	if xyz := instrument(t, db, "XYZ.IS"); !xyz.NextQuoteAt.Equal(utc("2026-01-14T07:01:00Z")) {
		t.Fatalf("closed exchange rescheduled to %s", xyz.NextQuoteAt.UTC())
	}

	day := utc("2026-01-13T00:00:00Z")
	price, date, err := NewPriceBook(db, day, day).Price("ABC.US", now)
	if err != nil || price != 11 || date != "2026-01-13" {
		t.Fatalf("session value %v %s %v", price, date, err)
	}
	quotes, err := StoredQuotes(db, []string{"ABC.US", "XYZ.IS"})
	if err != nil || len(quotes) != 1 || quotes[0].Close != 11 || math.Abs(quotes[0].ChangeP-10) > 1e-9 {
		t.Fatalf("stored quotes %+v %v", quotes, err)
	}
	// The official close supersedes the intraday quote.
	if err := db.Create(&marketmodel.MarketPrice{Symbol: "ABC.US", Date: "2026-01-13", Close: 10.5}).Error; err != nil {
		t.Fatal(err)
	}
	if price, _, err = NewPriceBook(db, day, day).Price("ABC.US", now); err != nil || price != 10.5 {
		t.Fatalf("close after quote %v %v", price, err)
	}
	if quotes, err = StoredQuotes(db, []string{"ABC.US"}); err != nil || quotes[0].Close != 10.5 || quotes[0].PreviousClose != 10 {
		t.Fatalf("stored close %+v %v", quotes, err)
	}
}

func TestPriceBookRequestsMissingPricesOutsideTransactions(t *testing.T) {
	db := syncDB(t)
	day := time.Now().UTC().AddDate(0, 0, -3)
	if _, _, err := NewPriceBook(db, day, day).Price("NEW.US", day); err == nil {
		t.Fatal("missing price reported as available")
	}
	if inst := instrument(t, db, "NEW.US"); inst.HistoryFrom != day.AddDate(0, 0, -7).Format(dateLayout) {
		t.Fatalf("tracked history from %s", inst.HistoryFrom)
	}
	if _, err := NewPriceBook(db, day, day).Rate("CHF", "JPY", day); err == nil {
		t.Fatal("missing rate reported as available")
	}
	var count int64
	db.Model(&marketmodel.Instrument{}).Where("symbol IN ?", []string{"CHFJPY.FOREX", "JPYCHF.FOREX"}).Count(&count)
	if count != 1 {
		t.Fatalf("currency pairs requested = %d, want one direction", count)
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		_, _, err := NewPriceBook(tx, day, day).Price("TX.US", day)
		return err
	})
	if err == nil {
		t.Fatal("missing price inside transaction")
	}
	db.Model(&marketmodel.Instrument{}).Where("symbol = ?", "TX.US").Count(&count)
	if count != 0 {
		t.Fatal("transactional read wrote a sync hint")
	}
}

func TestSyncerLeasesOneInstrumentPerClaim(t *testing.T) {
	db := syncDB(t)
	now := utc("2026-01-13T22:00:00Z")
	s := NewSyncer(db, &fakeSource{}, SyncConfig{})
	s.now = func() time.Time { return now }
	for _, symbol := range []string{"ABC.US", "XYZ.US"} {
		if err := track(db, symbol, "", now); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.claimDaily(context.Background())
	if err != nil || first == nil {
		t.Fatal(err)
	}
	second, err := s.claimDaily(context.Background())
	if err != nil || second == nil || second.Symbol == first.Symbol {
		t.Fatalf("second claim %+v %v", second, err)
	}
	if third, err := s.claimDaily(context.Background()); err != nil || third != nil {
		t.Fatalf("leased instruments claimed again: %+v %v", third, err)
	}
	// An expired lease (crashed replica) is claimed again.
	now = now.Add(syncLease + time.Second)
	if again, err := s.claimDaily(context.Background()); err != nil || again == nil {
		t.Fatalf("expired lease %+v %v", again, err)
	}
}

func TestSyncerWaitsForASpentBudgetWithoutCountingFailures(t *testing.T) {
	db := syncDB(t)
	now := utc("2026-01-13T22:00:00Z")
	retryAt := now.Add(40 * time.Minute)
	source := &fakeSource{err: &ProviderError{StatusCode: 429, Budget: true, RetryAt: retryAt}}
	s := NewSyncer(db, source, SyncConfig{})
	s.now = func() time.Time { return now }
	s.discoveredAt = now
	for _, symbol := range []string{"ABC.US", "XYZ.US"} {
		if err := track(db, symbol, "2026-01-01", now); err != nil {
			t.Fatal(err)
		}
	}
	drain(t, s)
	for _, symbol := range []string{"ABC.US", "XYZ.US"} {
		inst := instrument(t, db, symbol)
		if inst.Attempts != 0 || inst.LastError != "" || !inst.NextSyncAt.Equal(retryAt) || inst.LeaseUntil != nil || SyncState(inst, now) == "failed" {
			t.Fatalf("budget wait counted as a failure: %+v", inst)
		}
	}
	// Once the budget has room again the backfill runs and records its source.
	source.err = nil
	source.takeHistory()
	now = retryAt
	drain(t, s)
	sameCalls(t, source.takeHistory(), "ABC.US 2026-01-01", "XYZ.US 2026-01-01")
	abc := instrument(t, db, "ABC.US")
	if abc.Source != "fake" || abc.LastPriceDate == "" {
		t.Fatalf("synced instrument %+v", abc)
	}
	var price marketmodel.MarketPrice
	if err := db.First(&price, "symbol = ?", "ABC.US").Error; err != nil || price.Source != "fake" {
		t.Fatalf("stored close %+v %v", price, err)
	}
	quotes, err := StoredQuotes(db, []string{"ABC.US"})
	if err != nil || len(quotes) != 1 || quotes[0].Source != "fake" {
		t.Fatalf("stored quote source %+v %v", quotes, err)
	}
}
