package market

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	marketmodel "keepnode/app/models/market"
	"keepnode/pkg/portfolio"
)

const (
	tiingoBaseURL = "https://api.tiingo.com"
	// Tiingo publishes US end-of-day prices at 17:30 New York time, 90 minutes
	// after the close; a quarter of an hour of margin avoids an empty first try.
	tiingoUSPublishDelay = 105 * time.Minute
	// tiingoQuoteLookback covers long weekends when the latest close is read.
	tiingoQuoteLookback = 10
)

// TiingoClient reads Tiingo's end-of-day stock, crypto and FX prices. It covers
// US stocks, ETFs and mutual funds (.US), crypto pairs (.CC) and currency pairs
// (.FOREX). Requests stay within the plan's allowance through its budget.
type TiingoClient struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client
	budget     *budget
}

// NewTiingoClient reads TIINGO_API_TOKEN. The default budget matches Tiingo's
// free plan (50 requests per hour, 1,000 per day); raise or remove it with
// TIINGO_REQUESTS_PER_HOUR and TIINGO_REQUESTS_PER_DAY on a paid plan.
func NewTiingoClient() *TiingoClient {
	return &TiingoClient{
		BaseURL:    tiingoBaseURL,
		Token:      os.Getenv("TIINGO_API_TOKEN"),
		HTTPClient: &http.Client{Timeout: defaultTimeout},
		budget:     budgetFromEnv("TIINGO", 50, 1000),
	}
}

func (c *TiingoClient) ID() string       { return "tiingo" }
func (c *TiingoClient) Configured() bool { return c != nil && c.Token != "" }

func (c *TiingoClient) Supports(symbol string) bool {
	_, _, ok := tiingoTicker(symbol)
	return ok
}

// tiingoTicker maps a Keepfin symbol to Tiingo's endpoint and ticker:
// AAPL.US -> daily/aapl, BTC-USD.CC -> crypto/btcusd, EURUSD.FOREX -> fx/eurusd.
func tiingoTicker(symbol string) (kind, ticker string, ok bool) {
	code, exchange := splitSymbol(symbol)
	if code == "" || strings.HasPrefix(code, "MANUAL-") {
		return "", "", false
	}
	switch exchange {
	case "US":
		return "daily", strings.ToLower(code), true
	case "CC":
		base, quote, found := strings.Cut(code, "-")
		if !found || base == "" || quote == "" {
			return "", "", false
		}
		return "crypto", strings.ToLower(base + quote), true
	case "FOREX":
		if len(code) != 6 {
			return "", "", false
		}
		return "fx", strings.ToLower(code), true
	}
	return "", "", false
}

// PublishDelay tells the sync worker when Tiingo's US closes are available.
func (c *TiingoClient) PublishDelay(symbol string) time.Duration {
	if kind, _, _ := tiingoTicker(symbol); kind == "daily" {
		return tiingoUSPublishDelay
	}
	return settleDelay
}

// errTiingoNotFound marks an unknown ticker; callers report it as no data.
var errTiingoNotFound = errors.New("tiingo ticker not found")

func (c *TiingoClient) get(path string, params url.Values, target any) error {
	if !c.Configured() {
		return ErrProviderNotConfigured
	}
	if err := c.budget.take(); err != nil {
		return err
	}
	endpoint := c.BaseURL + path
	if len(params) > 0 {
		endpoint += "?" + params.Encode()
	}
	request, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return &ProviderError{}
	}
	// The token travels in a header so it never appears in URLs or logs.
	request.Header.Set("Authorization", "Token "+c.Token)
	request.Header.Set("Content-Type", "application/json")
	response, err := c.HTTPClient.Do(request)
	if err != nil {
		return &ProviderError{}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return errTiingoNotFound
	}
	if response.StatusCode != http.StatusOK {
		return &ProviderError{StatusCode: response.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 16*1024*1024))
	if err != nil {
		return &ProviderError{}
	}
	// Some errors arrive as {"detail": "..."} with a 200 status.
	var problem struct {
		Detail *string `json:"detail"`
	}
	if json.Unmarshal(body, &problem) == nil && problem.Detail != nil {
		detail := strings.ToLower(*problem.Detail)
		switch {
		case strings.Contains(detail, "not found"):
			return errTiingoNotFound
		case strings.Contains(detail, "allocation") || strings.Contains(detail, "limit"):
			return &ProviderError{StatusCode: http.StatusTooManyRequests}
		case strings.Contains(detail, "token") || strings.Contains(detail, "permission"):
			return &ProviderError{StatusCode: http.StatusForbidden}
		}
		return &ProviderError{StatusCode: http.StatusBadGateway}
	}
	if json.Unmarshal(body, target) != nil {
		return &ProviderError{StatusCode: http.StatusBadGateway}
	}
	return nil
}

type tiingoBar struct {
	Date   string  `json:"date"`
	Open   float64 `json:"open"`
	High   float64 `json:"high"`
	Low    float64 `json:"low"`
	Close  float64 `json:"close"`
	Volume float64 `json:"volume"`
}

func (c *TiingoClient) History(symbol, from, to string) ([]marketmodel.EODData, error) {
	kind, ticker, ok := tiingoTicker(symbol)
	if !ok {
		return nil, ErrSymbolNotCovered
	}
	params := url.Values{"format": {"json"}}
	if from != "" {
		params.Set("startDate", from)
	}
	if to != "" {
		params.Set("endDate", to)
	}
	bars := []tiingoBar{}
	var err error
	switch kind {
	case "daily":
		params.Set("resampleFreq", "daily")
		err = c.get("/tiingo/daily/"+url.PathEscape(ticker)+"/prices", params, &bars)
	case "fx":
		params.Set("resampleFreq", "1day")
		err = c.get("/tiingo/fx/"+url.PathEscape(ticker)+"/prices", params, &bars)
	case "crypto":
		params.Set("tickers", ticker)
		params.Set("resampleFreq", "1day")
		series := []struct {
			Ticker    string      `json:"ticker"`
			PriceData []tiingoBar `json:"priceData"`
		}{}
		err = c.get("/tiingo/crypto/prices", params, &series)
		for _, s := range series {
			if strings.EqualFold(s.Ticker, ticker) {
				bars = s.PriceData
			}
		}
	}
	if errors.Is(err, errTiingoNotFound) {
		return []marketmodel.EODData{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]marketmodel.EODData, 0, len(bars))
	for _, b := range bars {
		// Dates are midnight UTC timestamps such as 2026-01-13T00:00:00.000Z.
		if len(b.Date) < len(dateLayout) {
			continue
		}
		day := b.Date[:len(dateLayout)]
		if _, e := time.Parse(dateLayout, day); e != nil || !portfolio.ValidNumber(b.Close) || b.Close <= 0 {
			continue
		}
		if from != "" && day < from || to != "" && day > to {
			continue
		}
		out = append(out, marketmodel.EODData{Date: day, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: int64(b.Volume)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out, nil
}

// Quotes returns each symbol's latest close compared with the one before it.
// Tiingo is used for end-of-day data here, so a quote costs one history
// request per symbol; the router therefore asks for one symbol at a time.
func (c *TiingoClient) Quotes(symbols []string) ([]marketmodel.LivePrice, error) {
	out := []marketmodel.LivePrice{}
	now := time.Now().UTC()
	from := now.AddDate(0, 0, -tiingoQuoteLookback).Format(dateLayout)
	to := now.AddDate(0, 0, 1).Format(dateLayout)
	for _, symbol := range symbols {
		rows, err := c.History(symbol, from, to)
		if err != nil {
			return out, err
		}
		if len(rows) == 0 {
			continue
		}
		last := rows[len(rows)-1]
		day, _ := time.Parse(dateLayout, last.Date)
		lp := marketmodel.LivePrice{
			Code: strings.ToUpper(symbol), Timestamp: day.Unix(),
			Open: last.Open, High: last.High, Low: last.Low, Close: last.Close, Volume: last.Volume,
		}
		if len(rows) > 1 {
			lp.PreviousClose = rows[len(rows)-2].Close
			lp.Change = lp.Close - lp.PreviousClose
			lp.ChangeP = lp.Change / lp.PreviousClose * 100
		}
		out = append(out, lp)
	}
	return out, nil
}

// Search lists active US stocks, ETFs and mutual funds that match query.
func (c *TiingoClient) Search(query string, limit int) ([]marketmodel.SearchResult, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	matches := []struct {
		Ticker      string `json:"ticker"`
		Name        string `json:"name"`
		AssetType   string `json:"assetType"`
		CountryCode string `json:"countryCode"`
		IsActive    *bool  `json:"isActive"`
	}{}
	err := c.get("/tiingo/utilities/search", url.Values{"query": {query}, "limit": {"50"}}, &matches)
	if errors.Is(err, errTiingoNotFound) {
		return []marketmodel.SearchResult{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []marketmodel.SearchResult{}
	for _, m := range matches {
		country := strings.ToUpper(m.CountryCode)
		if m.Ticker == "" || m.IsActive != nil && !*m.IsActive || country != "" && country != "US" {
			continue
		}
		switch strings.ToLower(m.AssetType) {
		case "stock", "etf", "mutual fund":
		default:
			continue
		}
		out = append(out, marketmodel.SearchResult{
			Code: strings.ToUpper(m.Ticker), Exchange: "US", Name: m.Name,
			Type: m.AssetType, Country: "USA", Currency: "USD",
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// QuoteCurrency needs no request: US listings trade in dollars and a crypto
// pair is quoted in its second currency. Currency pairs have no quote currency.
func (c *TiingoClient) QuoteCurrency(symbol string) (string, error) {
	kind, _, ok := tiingoTicker(symbol)
	if !ok || kind == "fx" {
		return "", nil
	}
	if kind == "crypto" {
		code, _ := splitSymbol(symbol)
		_, quote, _ := strings.Cut(code, "-")
		return quote, nil
	}
	return "USD", nil
}
