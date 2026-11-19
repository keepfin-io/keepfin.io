package market

import (
	"errors"
	"strings"
	"testing"
	"time"

	marketmodel "keepnode/app/models/market"
)

// stubProvider is a provider whose coverage and answers a test controls.
type stubProvider struct {
	id         string
	configured bool
	exchanges  []string
	history    map[string][]marketmodel.EODData
	prices     map[string]float64
	search     []marketmodel.SearchResult
	currency   string
	err        error
	batch      bool
	calls      []string
}

func (p *stubProvider) ID() string        { return p.id }
func (p *stubProvider) Configured() bool  { return p.configured }
func (p *stubProvider) BatchQuotes() bool { return p.batch }
func (p *stubProvider) Supports(symbol string) bool {
	_, exchange := splitSymbol(symbol)
	return p.exchanges == nil || contains(p.exchanges, exchange)
}
func (p *stubProvider) History(symbol, from, to string) ([]marketmodel.EODData, error) {
	p.calls = append(p.calls, "history "+symbol)
	if p.err != nil {
		return nil, p.err
	}
	return p.history[symbol], nil
}
func (p *stubProvider) Quotes(symbols []string) ([]marketmodel.LivePrice, error) {
	p.calls = append(p.calls, "quotes "+strings.Join(symbols, ","))
	if p.err != nil {
		return nil, p.err
	}
	out := []marketmodel.LivePrice{}
	for _, s := range symbols {
		if price, ok := p.prices[s]; ok {
			out = append(out, marketmodel.LivePrice{Code: s, Close: price})
		}
	}
	return out, nil
}
func (p *stubProvider) Search(query string, limit int) ([]marketmodel.SearchResult, error) {
	p.calls = append(p.calls, "search "+query)
	return p.search, p.err
}
func (p *stubProvider) QuoteCurrency(symbol string) (string, error) {
	p.calls = append(p.calls, "currency "+symbol)
	return p.currency, p.err
}

func TestRouterPrefersTheChosenProviderAndSkipsUnconfiguredOnes(t *testing.T) {
	tiingo := &stubProvider{id: "tiingo", configured: true, exchanges: []string{"US", "CC"}}
	eodhd := &stubProvider{id: "eodhd", configured: true}
	alpha := &stubProvider{id: "alpha-vantage"}
	router := NewRouter("", eodhd, tiingo, alpha)
	if router.Provider() != "eodhd" {
		t.Fatalf("default provider %s, want the first configured one", router.Provider())
	}
	if err := router.SetProvider("tiingo"); err != nil || router.Provider() != "tiingo" {
		t.Fatalf("set provider %v", err)
	}
	if err := router.SetProvider("unknown"); err == nil {
		t.Fatal("unknown provider accepted")
	}
	if got := ids(router.ordered()); got != "tiingo,eodhd" {
		t.Fatalf("order %s", got)
	}
	// BIST is outside Tiingo's coverage, so EODHD serves it directly.
	if got, _ := router.eligible("THYAO.IS"); ids(got) != "eodhd" {
		t.Fatalf("THYAO.IS routed to %s", ids(got))
	}
	if !router.Known("alpha-vantage") || router.Configured("alpha-vantage") || len(router.Providers()) != 3 {
		t.Fatal("provider listing")
	}
}

func TestRouterHistoryFallsBackAndReportsTheSource(t *testing.T) {
	rows := []marketmodel.EODData{{Date: "2026-01-13", Close: 10}}
	tiingo := &stubProvider{id: "tiingo", configured: true, exchanges: []string{"US"}, history: map[string][]marketmodel.EODData{}}
	eodhd := &stubProvider{id: "eodhd", configured: true, history: map[string][]marketmodel.EODData{"NEW.US": rows, "AAPL.US": rows}}
	router := NewRouter("tiingo", tiingo, eodhd)

	// Tiingo does not list the symbol: EODHD has it.
	got, source, err := router.History("new.us", "2026-01-01", "2026-01-14")
	if err != nil || source != "eodhd" || len(got) != 1 {
		t.Fatalf("fallback history %+v %s %v", got, source, err)
	}
	tiingo.history["AAPL.US"] = rows
	if _, source, _ = router.History("AAPL.US", "", ""); source != "tiingo" || len(eodhd.calls) != 1 {
		t.Fatalf("preferred provider not used first: %s %v", source, eodhd.calls)
	}

	// A spent budget at the preferred provider falls back too, and wins as the
	// reported error when every provider fails, so the worker waits for it.
	budgetErr := &ProviderError{StatusCode: 429, Budget: true, RetryAt: time.Now().Add(time.Hour)}
	tiingo.err, eodhd.err = budgetErr, &ProviderError{StatusCode: 500}
	_, _, err = router.History("AAPL.US", "", "")
	var provider *ProviderError
	if !errors.As(err, &provider) || !provider.Budget {
		t.Fatalf("budget error lost: %v", err)
	}

	if _, _, err := router.History("THYAO.IS", "", ""); err == nil {
		t.Fatal("provider error swallowed")
	}
	eodhd.configured = false
	if _, _, err := router.History("THYAO.IS", "", ""); !errors.Is(err, ErrSymbolNotCovered) {
		t.Fatalf("uncovered symbol: %v", err)
	}
	tiingo.configured = false
	if _, _, err := router.History("AAPL.US", "", ""); !errors.Is(err, ErrProviderNotConfigured) {
		t.Fatalf("nothing configured: %v", err)
	}
}

func TestRouterQuotesGroupSymbolsAndFallBackPerSymbol(t *testing.T) {
	tiingo := &stubProvider{id: "tiingo", configured: true, exchanges: []string{"US"}, prices: map[string]float64{"AAPL.US": 1, "MSFT.US": 2}}
	eodhd := &stubProvider{id: "eodhd", configured: true, batch: true, prices: map[string]float64{"THYAO.IS": 3, "NEW.US": 4}}
	router := NewRouter("tiingo", tiingo, eodhd)
	quotes, err := router.GetMultipleLivePrices([]string{"AAPL.US", "msft.us", "THYAO.IS", "NEW.US", "AAPL.US"})
	if err != nil || len(quotes) != 4 {
		t.Fatalf("quotes %+v %v", quotes, err)
	}
	sources := map[string]string{}
	for _, q := range quotes {
		sources[q.Code] = q.Source
	}
	if sources["AAPL.US"] != "tiingo" || sources["MSFT.US"] != "tiingo" || sources["THYAO.IS"] != "eodhd" || sources["NEW.US"] != "eodhd" {
		t.Fatalf("sources %v", sources)
	}
	// Tiingo is asked one symbol per request; EODHD batches.
	if strings.Join(tiingo.calls, "|") != "quotes AAPL.US|quotes MSFT.US|quotes NEW.US" {
		t.Fatalf("tiingo calls %v", tiingo.calls)
	}
	if strings.Join(eodhd.calls, "|") != "quotes THYAO.IS|quotes NEW.US" {
		t.Fatalf("eodhd calls %v", eodhd.calls)
	}
	one, err := router.GetLivePrice(&marketmodel.LivePriceRequest{Symbol: "AAPL", Exchange: "US"})
	if err != nil || one.Code != "AAPL.US" || one.Source != "tiingo" {
		t.Fatalf("single quote %+v %v", one, err)
	}
	if _, err := router.GetLivePrice(&marketmodel.LivePriceRequest{Symbol: "NONE.US"}); err == nil {
		t.Fatal("missing quote reported as found")
	}
}

func TestRouterSearchAndCurrencyLookups(t *testing.T) {
	tiingo := &stubProvider{id: "tiingo", configured: true, exchanges: []string{"US"}, currency: "USD"}
	eodhd := &stubProvider{id: "eodhd", configured: true, search: []marketmodel.SearchResult{{Code: "THYAO", Exchange: "IS"}}, currency: "GBp"}
	router := NewRouter("tiingo", tiingo, eodhd)
	found, err := router.SearchAssets(&marketmodel.SearchRequest{Query: "thy"})
	if err != nil || len(found) != 1 || found[0].Exchange != "IS" {
		t.Fatalf("empty preferred search must fall back: %+v %v", found, err)
	}
	if currency, ok := router.LookupQuoteCurrency("AAPL.US"); !ok || currency != "USD" {
		t.Fatalf("currency %q %v", currency, ok)
	}
	if currency, ok := router.LookupQuoteCurrency("VOD.LSE"); !ok || currency != "GBX" {
		t.Fatalf("minor unit currency %q %v", currency, ok)
	}
	eodhd.err = &ProviderError{StatusCode: 500}
	eodhd.calls = nil
	if _, ok := router.LookupQuoteCurrency("BP.LSE"); ok {
		t.Fatal("failed lookup reported as answered")
	}
	if _, ok := router.LookupQuoteCurrency("BP.LSE"); ok || len(eodhd.calls) != 1 {
		t.Fatalf("failed lookups are not throttled: %v", eodhd.calls)
	}
}

func TestRouterPublishDelayFollowsTheServingProvider(t *testing.T) {
	tiingo := &TiingoClient{Token: "set"}
	eodhd := &stubProvider{id: "eodhd", configured: true}
	router := NewRouter("tiingo", tiingo, eodhd)
	if router.PublishDelay("AAPL.US") != tiingoUSPublishDelay || router.PublishDelay("THYAO.IS") != settleDelay {
		t.Fatal("publish delay")
	}
}

func TestBudgetCountsSlidingWindows(t *testing.T) {
	now := utc("2026-01-13T10:00:00Z")
	b := newBudget(budgetWindow{time.Hour, 2}, budgetWindow{24 * time.Hour, 3})
	b.now = func() time.Time { return now }
	for range 2 {
		if err := b.take(); err != nil {
			t.Fatal(err)
		}
	}
	var provider *ProviderError
	if err := b.take(); !errors.As(err, &provider) || !provider.RetryAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("hourly limit %v", err)
	}
	now = now.Add(time.Hour)
	if err := b.take(); err != nil {
		t.Fatalf("hour passed: %v", err)
	}
	// The daily window is full until the first call is a day old.
	now = now.Add(time.Hour)
	if err := b.take(); !errors.As(err, &provider) || !provider.RetryAt.Equal(utc("2026-01-14T10:00:00Z")) {
		t.Fatalf("daily limit %v", err)
	}
	if newBudget(budgetWindow{time.Hour, 0}) != nil || (*budget)(nil).take() != nil {
		t.Fatal("disabled budget must not limit")
	}
}

func ids(providers []Provider) string {
	out := []string{}
	for _, p := range providers {
		out = append(out, p.ID())
	}
	return strings.Join(out, ",")
}
