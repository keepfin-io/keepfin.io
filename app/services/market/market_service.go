package market

import (
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	marketmodel "keepnode/app/models/market"
)

// MarketService routes market data requests to providers. For each symbol it
// tries the preferred provider first, then every other configured provider
// that covers the symbol's exchange, so a failure, a missing symbol or a spent
// request budget at one provider falls back to the next. Swapping providers
// is configuration: callers never depend on a specific one.
type MarketService struct {
	providers []Provider
	// eodhd also serves dividend imports, which only EODHD provides.
	eodhd     *EODHDClient
	mu        sync.RWMutex
	preferred string
	// failedLookups throttles quote-currency lookups while providers fail.
	failedLookups map[string]time.Time
}

// ProviderInfo describes one provider on the market data page.
type ProviderInfo struct {
	ID         string `json:"id"`
	Configured bool   `json:"configured"`
}

// NewMarketService registers every known provider. MARKET_DATA_PROVIDER names
// the preferred one; providers without credentials are skipped.
func NewMarketService() *MarketService {
	eodhd := NewEODHDClient()
	s := NewRouter(os.Getenv("MARKET_DATA_PROVIDER"), NewTiingoClient(), eodhd, alphaProvider{NewAlphaVantageClient()})
	s.eodhd = eodhd
	return s
}

// NewRouter builds a service over providers, tried in the given order after
// the preferred one.
func NewRouter(preferred string, providers ...Provider) *MarketService {
	return &MarketService{providers: providers, preferred: strings.TrimSpace(preferred), failedLookups: map[string]time.Time{}}
}

func (s *MarketService) find(name string) Provider {
	for _, p := range s.providers {
		if p.ID() == name {
			return p
		}
	}
	return nil
}

// Provider returns the preferred provider: the configured choice when it is
// known, otherwise the first provider with credentials.
func (s *MarketService) Provider() string {
	s.mu.RLock()
	preferred := s.preferred
	s.mu.RUnlock()
	if s.find(preferred) != nil {
		return preferred
	}
	for _, p := range s.providers {
		if p.Configured() {
			return p.ID()
		}
	}
	if len(s.providers) > 0 {
		return s.providers[0].ID()
	}
	return ""
}

func (s *MarketService) SetProvider(name string) error {
	if s.find(name) == nil {
		return errors.New("invalid market provider")
	}
	s.mu.Lock()
	s.preferred = name
	s.mu.Unlock()
	return nil
}

func (s *MarketService) Known(name string) bool { return s.find(name) != nil }

func (s *MarketService) Configured(name string) bool {
	p := s.find(name)
	return p != nil && p.Configured()
}

func (s *MarketService) Providers() []ProviderInfo {
	out := make([]ProviderInfo, 0, len(s.providers))
	for _, p := range s.providers {
		out = append(out, ProviderInfo{ID: p.ID(), Configured: p.Configured()})
	}
	return out
}

// ordered returns configured providers, preferred first.
func (s *MarketService) ordered() []Provider {
	preferred := s.Provider()
	out := []Provider{}
	for _, p := range s.providers {
		if p.Configured() && p.ID() == preferred {
			out = append(out, p)
		}
	}
	for _, p := range s.providers {
		if p.Configured() && p.ID() != preferred {
			out = append(out, p)
		}
	}
	return out
}

// eligible returns the configured providers that cover symbol, preferred first.
func (s *MarketService) eligible(symbol string) ([]Provider, error) {
	configured := s.ordered()
	if len(configured) == 0 {
		return nil, ErrProviderNotConfigured
	}
	out := []Provider{}
	for _, p := range configured {
		if p.Supports(symbol) {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, ErrSymbolNotCovered
	}
	return out, nil
}

// fallbackError picks the error to report after every provider failed. A
// spent budget wins, because waiting for it can still succeed; otherwise the
// preferred provider's error is the most relevant one.
func fallbackError(errs []error) error {
	for _, err := range errs {
		var provider *ProviderError
		if errors.As(err, &provider) && provider.Budget {
			return err
		}
	}
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// History returns daily closes from the first provider that has them, with
// that provider's ID. No rows and no error means no provider lists the symbol.
func (s *MarketService) History(symbol, from, to string) ([]marketmodel.EODData, string, error) {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if symbol == "" {
		return nil, "", errors.New("symbol is required")
	}
	providers, err := s.eligible(symbol)
	if err != nil {
		return nil, "", err
	}
	errs := []error{}
	for _, p := range providers {
		rows, err := p.History(symbol, from, to)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if len(rows) > 0 {
			return rows, p.ID(), nil
		}
	}
	if err := fallbackError(errs); err != nil {
		return nil, "", err
	}
	return []marketmodel.EODData{}, "", nil
}

// GetLivePrice returns the latest price of one symbol from the first provider
// that has it. Source names that provider.
func (s *MarketService) GetLivePrice(req *marketmodel.LivePriceRequest) (*marketmodel.LivePrice, error) {
	if req.Symbol == "" {
		return nil, errors.New("symbol is required")
	}
	symbol := req.Symbol
	if req.Exchange != "" && !strings.Contains(symbol, ".") {
		symbol += "." + req.Exchange
	}
	quotes, err := s.GetMultipleLivePrices([]string{symbol})
	if err != nil {
		return nil, err
	}
	if len(quotes) == 0 {
		return nil, &ProviderError{StatusCode: 404}
	}
	return &quotes[0], nil
}

// GetMultipleLivePrices asks each symbol's preferred provider first and moves
// the symbols a provider could not price to the next one. Symbols no provider
// prices are omitted.
func (s *MarketService) GetMultipleLivePrices(symbols []string) ([]marketmodel.LivePrice, error) {
	if len(symbols) == 0 {
		return nil, errors.New("at least one symbol is required")
	}
	chains := map[string][]Provider{}
	pending := []string{}
	errs := []error{}
	for _, raw := range symbols {
		symbol := strings.ToUpper(strings.TrimSpace(raw))
		if _, seen := chains[symbol]; seen || symbol == "" {
			continue
		}
		providers, err := s.eligible(symbol)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		chains[symbol] = providers
		pending = append(pending, symbol)
	}
	out := []marketmodel.LivePrice{}
	for round := 0; len(pending) > 0; round++ {
		groups := map[string][]string{}
		order := []Provider{}
		for _, symbol := range pending {
			if round >= len(chains[symbol]) {
				continue
			}
			p := chains[symbol][round]
			if _, ok := groups[p.ID()]; !ok {
				order = append(order, p)
			}
			groups[p.ID()] = append(groups[p.ID()], symbol)
		}
		if len(order) == 0 {
			break
		}
		next := []string{}
		for _, p := range order {
			priced := map[string]bool{}
			quotes, err := quoteWith(p, groups[p.ID()])
			if err != nil {
				errs = append(errs, err)
			}
			for _, q := range quotes {
				code := strings.ToUpper(q.Code)
				if !contains(groups[p.ID()], code) || priced[code] {
					continue
				}
				q.Code, q.Source = code, p.ID()
				priced[code] = true
				out = append(out, q)
			}
			for _, symbol := range groups[p.ID()] {
				if !priced[symbol] {
					next = append(next, symbol)
				}
			}
		}
		pending = next
	}
	if len(out) == 0 {
		if err := fallbackError(errs); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// quoteWith asks a provider for quotes, one symbol per request unless the
// provider prices many symbols in one request. Quotes priced before a
// failure are kept.
func quoteWith(p Provider, symbols []string) ([]marketmodel.LivePrice, error) {
	if b, ok := p.(batchQuoter); ok && b.BatchQuotes() {
		return p.Quotes(symbols)
	}
	out := []marketmodel.LivePrice{}
	var firstErr error
	for _, symbol := range symbols {
		quotes, err := p.Quotes([]string{symbol})
		out = append(out, quotes...)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		var provider *ProviderError
		if errors.As(err, &provider) && provider.Budget {
			break
		}
	}
	return out, firstErr
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// SearchAssets returns the first non-empty result of the configured
// providers, preferred first.
func (s *MarketService) SearchAssets(req *marketmodel.SearchRequest) ([]marketmodel.SearchResult, error) {
	if req.Query == "" {
		return nil, errors.New("search query is required")
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 10
	}
	providers := s.ordered()
	if len(providers) == 0 {
		return nil, ErrProviderNotConfigured
	}
	errs := []error{}
	for _, p := range providers {
		results, err := p.Search(req.Query, limit)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if len(results) > 0 {
			return results, nil
		}
	}
	if err := fallbackError(errs); err != nil {
		return nil, err
	}
	return []marketmodel.SearchResult{}, nil
}

// PublishDelay is how long after an exchange closes the first provider that
// covers symbol has published the day's close.
func (s *MarketService) PublishDelay(symbol string) time.Duration {
	providers, err := s.eligible(symbol)
	if err != nil {
		return settleDelay
	}
	if p, ok := providers[0].(publishDelayer); ok {
		return p.PublishDelay(symbol)
	}
	return settleDelay
}
