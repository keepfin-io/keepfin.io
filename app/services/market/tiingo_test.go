package market

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func tiingoServer(t *testing.T, handler http.HandlerFunc) *TiingoClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Token test-token" || r.URL.Query().Has("token") {
			t.Errorf("token must travel only in the Authorization header: %s", r.URL)
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return &TiingoClient{BaseURL: server.URL, Token: "test-token", HTTPClient: server.Client()}
}

func TestTiingoMapsKeepfinSymbols(t *testing.T) {
	for _, c := range []struct{ symbol, kind, ticker string }{
		{"AAPL.US", "daily", "aapl"},
		{"brk-b.us", "daily", "brk-b"},
		{"VFIAX", "daily", "vfiax"},
		{"BTC-USD.CC", "crypto", "btcusd"},
		{"EURUSD.FOREX", "fx", "eurusd"},
	} {
		kind, ticker, ok := tiingoTicker(c.symbol)
		if !ok || kind != c.kind || ticker != c.ticker {
			t.Fatalf("%s mapped to %s/%s %v", c.symbol, kind, ticker, ok)
		}
	}
	for _, symbol := range []string{"THYAO.IS", "VOD.LSE", "BTC.CC", "EUR.FOREX", "MANUAL-1", ""} {
		if _, _, ok := tiingoTicker(symbol); ok {
			t.Fatalf("%s must not be routed to Tiingo", symbol)
		}
	}
}

func TestTiingoHistoryForStocksCryptoAndFX(t *testing.T) {
	client := tiingoServer(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("startDate") != "2026-01-12" || q.Get("endDate") != "2026-01-14" {
			t.Errorf("date range %s", r.URL.RawQuery)
		}
		switch r.URL.Path {
		case "/tiingo/daily/aapl/prices":
			// Out-of-order rows, an invalid close and a row outside the range.
			w.Write([]byte(`[{"date":"2026-01-13T00:00:00.000Z","close":12.5,"adjClose":12.4},{"date":"2026-01-12T00:00:00.000Z","close":10},{"date":"2026-01-11T00:00:00.000Z","close":9},{"date":"2026-01-14T00:00:00.000Z","close":0}]`))
		case "/tiingo/crypto/prices":
			if q.Get("tickers") != "btcusd" || q.Get("resampleFreq") != "1day" {
				t.Errorf("crypto query %s", r.URL.RawQuery)
			}
			w.Write([]byte(`[{"ticker":"btcusd","priceData":[{"date":"2026-01-12T00:00:00+00:00","close":95000}]}]`))
		case "/tiingo/fx/eurusd/prices":
			w.Write([]byte(`[{"date":"2026-01-12T00:00:00.000Z","ticker":"eurusd","close":1.1}]`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	rows, err := client.History("AAPL.US", "2026-01-12", "2026-01-14")
	if err != nil || len(rows) != 2 || rows[0].Date != "2026-01-12" || rows[1].Close != 12.5 {
		t.Fatalf("stock history %+v %v", rows, err)
	}
	rows, err = client.History("BTC-USD.CC", "2026-01-12", "2026-01-14")
	if err != nil || len(rows) != 1 || rows[0].Close != 95000 {
		t.Fatalf("crypto history %+v %v", rows, err)
	}
	rows, err = client.History("EURUSD.FOREX", "2026-01-12", "2026-01-14")
	if err != nil || len(rows) != 1 || rows[0].Close != 1.1 {
		t.Fatalf("fx history %+v %v", rows, err)
	}
}

func TestTiingoUnknownTickersAndSafeErrors(t *testing.T) {
	status := http.StatusNotFound
	body := `{"detail":"Error: Ticker 'NOPE' not found"}`
	client := tiingoServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	})
	rows, err := client.History("NOPE.US", "2026-01-01", "2026-01-02")
	if err != nil || len(rows) != 0 {
		t.Fatalf("unknown ticker %+v %v", rows, err)
	}
	for _, c := range []struct {
		status int
		body   string
		want   int
	}{
		{http.StatusUnauthorized, `test-token is invalid`, http.StatusUnauthorized},
		{http.StatusTooManyRequests, ``, http.StatusTooManyRequests},
		{http.StatusOK, `{"detail":"Error: You have run over your hourly request allocation"}`, http.StatusTooManyRequests},
		{http.StatusOK, `{"detail":"Please supply a token"}`, http.StatusForbidden},
	} {
		status, body = c.status, c.body
		_, err := client.History("AAPL.US", "2026-01-01", "2026-01-02")
		var provider *ProviderError
		if !errors.As(err, &provider) || provider.StatusCode != c.want || provider.Budget {
			t.Fatalf("status %d body %q gave %v", c.status, c.body, err)
		}
		if strings.Contains(err.Error(), "test-token") {
			t.Fatal("upstream content leaked")
		}
	}
	if _, err := (&TiingoClient{}).History("AAPL.US", "", ""); !errors.Is(err, ErrProviderNotConfigured) {
		t.Fatalf("missing token: %v", err)
	}
}

func TestTiingoSearchQuotesAndCurrency(t *testing.T) {
	// Quotes read the last few days, so the served closes must be recent.
	today := time.Now().UTC()
	yesterday, latest := today.AddDate(0, 0, -2).Format(dateLayout), today.AddDate(0, 0, -1).Format(dateLayout)
	client := tiingoServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tiingo/utilities/search":
			w.Write([]byte(`[
{"ticker":"aapl","name":"Apple Inc","assetType":"Stock","countryCode":"US","isActive":true},
{"ticker":"apc","name":"Apple (Frankfurt)","assetType":"Stock","countryCode":"DE","isActive":true},
{"ticker":"aaplx","name":"Delisted","assetType":"Stock","countryCode":"US","isActive":false},
{"ticker":"spy","name":"SPDR S&P 500","assetType":"ETF","countryCode":"US"}]`))
		case "/tiingo/daily/aapl/prices":
			w.Write([]byte(`[{"date":"` + yesterday + `T00:00:00.000Z","close":10},{"date":"` + latest + `T00:00:00.000Z","close":11}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	found, err := client.Search("apple", 10)
	if err != nil || len(found) != 2 || found[0].Code != "AAPL" || found[0].Exchange != "US" || found[0].Currency != "USD" || found[1].Code != "SPY" {
		t.Fatalf("search %+v %v", found, err)
	}
	quotes, err := client.Quotes([]string{"AAPL.US", "GONE.US"})
	if err != nil || len(quotes) != 1 || quotes[0].Code != "AAPL.US" || quotes[0].Close != 11 || quotes[0].PreviousClose != 10 {
		t.Fatalf("quotes %+v %v", quotes, err)
	}
	for symbol, want := range map[string]string{"AAPL.US": "USD", "ETH-EUR.CC": "EUR", "EURUSD.FOREX": "", "THYAO.IS": ""} {
		if got, err := client.QuoteCurrency(symbol); err != nil || got != want {
			t.Fatalf("currency of %s = %q %v", symbol, got, err)
		}
	}
	if client.PublishDelay("AAPL.US") != tiingoUSPublishDelay || client.PublishDelay("BTC-USD.CC") != settleDelay {
		t.Fatal("publish delay")
	}
}

func TestTiingoBudgetHoldsRequestsBack(t *testing.T) {
	calls := 0
	client := tiingoServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Write([]byte(`[]`))
	})
	now := utc("2026-01-13T10:00:00Z")
	client.budget = newBudget(budgetWindow{time.Hour, 2})
	client.budget.now = func() time.Time { return now }
	for range 2 {
		if _, err := client.History("AAPL.US", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	_, err := client.History("AAPL.US", "", "")
	var provider *ProviderError
	if !errors.As(err, &provider) || !provider.Budget || !provider.RetryAt.Equal(now.Add(time.Hour)) || calls != 2 {
		t.Fatalf("over budget: %v calls=%d", err, calls)
	}
}
