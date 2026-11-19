package market

import (
	"errors"
	"strings"
	"time"

	marketmodel "keepnode/app/models/market"
)

// ErrSymbolNotCovered means providers are configured but none of them covers
// the symbol's exchange, for example a BIST listing with only Tiingo set up.
var ErrSymbolNotCovered = errors.New("no configured market data provider covers this symbol")

// Provider is one market data source. Symbols are Keepfin symbols in the
// CODE.EXCHANGE form (AAPL.US, BTC-USD.CC, EURUSD.FOREX); each provider maps
// them to its own tickers, so the rest of Keepfin never sees provider formats.
type Provider interface {
	// ID is the stable name stored in market_configs and on synced prices.
	ID() string
	// Configured reports whether the server has credentials for the provider.
	Configured() bool
	// Supports reports whether the provider covers the symbol's exchange.
	Supports(symbol string) bool
	// History returns daily closes between from and to (YYYY-MM-DD, inclusive)
	// in ascending order. An unknown symbol returns no rows and no error.
	History(symbol, from, to string) ([]marketmodel.EODData, error)
	// Quotes returns the latest price of each symbol it knows, with Code set to
	// the Keepfin symbol. Unknown symbols are omitted.
	Quotes(symbols []string) ([]marketmodel.LivePrice, error)
	// Search finds listings the provider covers. Code and Exchange together
	// form the Keepfin symbol.
	Search(query string, limit int) ([]marketmodel.SearchResult, error)
	// QuoteCurrency returns the currency of the symbol's prices, or "" when the
	// provider does not list the symbol.
	QuoteCurrency(symbol string) (string, error)
}

// batchQuoter marks providers whose Quotes costs one request for many
// symbols. Other providers are asked one symbol at a time.
type batchQuoter interface{ BatchQuotes() bool }

// publishDelayer is implemented by providers that publish daily closes later
// than the default settle delay after an exchange closes.
type publishDelayer interface {
	PublishDelay(symbol string) time.Duration
}

// splitSymbol splits a Keepfin symbol into its code and exchange. Symbols
// without an exchange suffix are US listings, as elsewhere in Keepfin.
func splitSymbol(symbol string) (code, exchange string) {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if i := strings.LastIndex(symbol, "."); i > 0 && i < len(symbol)-1 {
		return symbol[:i], symbol[i+1:]
	}
	return symbol, "US"
}

// currencyBySearch finds the listing currency of symbol through a provider's
// search, for providers that have no cheaper way to tell.
func currencyBySearch(search func(string, int) ([]marketmodel.SearchResult, error), symbol string) (string, error) {
	code, exchange := splitSymbol(symbol)
	results, err := search(code, 50)
	if err != nil {
		return "", err
	}
	for _, r := range results {
		if strings.EqualFold(r.Code, code) && strings.EqualFold(r.Exchange, exchange) {
			return normalizeQuoteCurrency(r.Currency), nil
		}
	}
	return "", nil
}
