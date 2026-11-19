package market

import (
	"testing"
	"time"

	marketmodel "keepnode/app/models/market"
)

func utc(value string) time.Time {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return t
}

func TestNextDailySyncFollowsEachExchangeClose(t *testing.T) {
	for _, c := range []struct {
		name, symbol, now, want string
	}{
		// 16:00 New York is 21:00 UTC in winter and 20:00 UTC in summer.
		{"US winter, before close", "AAPL.US", "2026-01-13T15:00:00Z", "2026-01-13T21:30:00Z"},
		{"US summer", "AAPL.US", "2026-07-14T15:00:00Z", "2026-07-14T20:30:00Z"},
		{"US inside settle delay", "AAPL.US", "2026-01-13T21:10:00Z", "2026-01-13T21:30:00Z"},
		{"US after settle delay", "AAPL.US", "2026-01-13T21:30:00Z", "2026-01-14T21:30:00Z"},
		{"US Friday evening skips the weekend", "AAPL.US", "2026-01-16T22:00:00Z", "2026-01-19T21:30:00Z"},
		// The spring-forward day still closes at 16:00 local time.
		{"US daylight saving change", "AAPL.US", "2026-03-08T12:00:00Z", "2026-03-09T20:30:00Z"},
		// Istanbul keeps UTC+3 all year: 18:10 + 30 minutes = 15:40 UTC.
		{"BIST", "THYAO.IS", "2026-01-13T10:00:00Z", "2026-01-13T15:40:00Z"},
		{"LSE", "VOD.LSE", "2026-01-13T10:00:00Z", "2026-01-13T17:05:00Z"},
		{"FX closes at 17:00 New York", "EURUSD.FOREX", "2026-01-13T10:00:00Z", "2026-01-13T22:30:00Z"},
		// Crypto bars close at midnight UTC every day, weekends included.
		{"crypto on Saturday", "BTC-USD.CC", "2026-01-17T10:00:00Z", "2026-01-18T00:30:00Z"},
		{"unknown exchange", "ABC.XYZ", "2026-01-13T10:00:00Z", "2026-01-13T22:30:00Z"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := nextDailySync(c.symbol, utc(c.now), settleDelay); !got.Equal(utc(c.want)) {
				t.Fatalf("nextDailySync(%s, %s) = %s, want %s", c.symbol, c.now, got.UTC().Format(time.RFC3339), c.want)
			}
		})
	}
}

func TestExpectedCloseUsesSessionDates(t *testing.T) {
	for _, c := range []struct{ symbol, now, want string }{
		{"AAPL.US", "2026-01-13T21:29:00Z", "2026-01-12"},
		{"AAPL.US", "2026-01-13T21:30:00Z", "2026-01-13"},
		{"AAPL.US", "2026-01-18T12:00:00Z", "2026-01-16"}, // Sunday: Friday's close
		{"BTC-USD.CC", "2026-01-18T00:45:00Z", "2026-01-17"},
	} {
		if got, _ := expectedClose(c.symbol, utc(c.now), settleDelay); got != c.want {
			t.Fatalf("expectedClose(%s, %s) = %s, want %s", c.symbol, c.now, got, c.want)
		}
	}
}

func TestDailyAfterRechecksLateClosesThenWaitsForNextSession(t *testing.T) {
	// Tuesday's close was due at 21:30 UTC but the provider has only Monday.
	now := utc("2026-01-13T22:00:00Z")
	if got := dailyAfter("AAPL.US", "2026-01-12", now, settleDelay); !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("late close re-check = %s", got)
	}
	// Six hours later it is treated as a holiday.
	later := utc("2026-01-14T03:31:00Z")
	if got := dailyAfter("AAPL.US", "2026-01-12", later, settleDelay); !got.Equal(utc("2026-01-14T21:30:00Z")) {
		t.Fatalf("holiday schedule = %s", got)
	}
	if got := dailyAfter("AAPL.US", "2026-01-13", now, settleDelay); !got.Equal(utc("2026-01-14T21:30:00Z")) {
		t.Fatalf("current close schedule = %s", got)
	}
}

func TestNextQuoteWaitsForTheExchangeToOpen(t *testing.T) {
	interval := 15 * time.Minute
	open := utc("2026-01-13T15:00:00Z") // 10:00 New York
	if got := nextQuote("AAPL.US", open, interval); !got.Equal(open.Add(interval)) {
		t.Fatalf("open session = %s", got)
	}
	// BIST closed at 15:10 UTC; it opens again at 07:00 UTC.
	closed := utc("2026-01-13T16:00:00Z")
	if got := nextQuote("THYAO.IS", closed, interval); !got.Equal(utc("2026-01-14T07:01:00Z")) {
		t.Fatalf("closed session = %s", got)
	}
	saturday := utc("2026-01-17T15:00:00Z")
	if sessionOf("AAPL.US").isOpen(saturday) || !sessionOf("BTC-USD.CC").isOpen(saturday) {
		t.Fatal("weekend sessions")
	}
	if got := nextQuote("AAPL.US", saturday, interval); !got.Equal(utc("2026-01-19T14:31:00Z")) {
		t.Fatalf("weekend = %s", got)
	}
}

func TestSessionDateUsesTheExchangeZone(t *testing.T) {
	late := utc("2026-01-14T02:00:00Z") // still 13 January in New York
	if got := sessionDate("AAPL.US", late); got != "2026-01-13" {
		t.Fatalf("US session date = %s", got)
	}
	if got := sessionDate("THYAO.IS", late); got != "2026-01-14" {
		t.Fatalf("BIST session date = %s", got)
	}
}

func TestFetchRange(t *testing.T) {
	now := utc("2026-01-13T22:00:00Z")
	for _, c := range []struct {
		name     string
		inst     marketmodel.Instrument
		from     string
		backfill bool
	}{
		{"first sync uses the default lookback", marketmodel.Instrument{}, "2025-01-13", true},
		{"first sync uses the needed history", marketmodel.Instrument{HistoryFrom: "2024-05-01"}, "2024-05-01", true},
		{"older history needed", marketmodel.Instrument{HistoryFrom: "2023-01-01", BackfilledFrom: "2024-01-01", LastPriceDate: "2026-01-12"}, "2023-01-01", true},
		{"incremental with overlap", marketmodel.Instrument{HistoryFrom: "2024-01-01", BackfilledFrom: "2024-01-01", LastPriceDate: "2026-01-12"}, "2026-01-05", false},
		{"backfilled without prices retries the range", marketmodel.Instrument{HistoryFrom: "2024-01-01", BackfilledFrom: "2024-01-01"}, "2024-01-01", true},
	} {
		from, backfill := fetchRange(c.inst, now)
		if from != c.from || backfill != c.backfill {
			t.Fatalf("%s: got %s/%t want %s/%t", c.name, from, backfill, c.from, c.backfill)
		}
	}
}

func TestSyncConfigFromEnv(t *testing.T) {
	t.Setenv("MARKET_QUOTE_INTERVAL", "")
	t.Setenv("MARKET_REQUEST_GAP", "")
	// Intraday quotes are off by default: one request per symbol and day.
	config, err := SyncConfigFromEnv()
	if err != nil || config.QuoteInterval != 0 || config.RequestGap != time.Second {
		t.Fatalf("defaults %+v %v", config, err)
	}
	t.Setenv("MARKET_QUOTE_INTERVAL", "15m")
	t.Setenv("MARKET_REQUEST_GAP", "250ms")
	if config, err = SyncConfigFromEnv(); err != nil || config.QuoteInterval != 15*time.Minute || config.RequestGap != 250*time.Millisecond {
		t.Fatalf("overrides %+v %v", config, err)
	}
	for _, value := range []string{"10s", "-1m", "soon"} {
		t.Setenv("MARKET_QUOTE_INTERVAL", value)
		if _, err = SyncConfigFromEnv(); err == nil {
			t.Fatalf("accepted MARKET_QUOTE_INTERVAL=%s", value)
		}
	}
}
