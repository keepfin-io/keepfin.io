package market

import (
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"keepnode/pkg/apiresponse"
	"keepnode/pkg/portfolio"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"

	marketmodel "keepnode/app/models/market"
	marketservice "keepnode/app/services/market"
)

type MarketController struct {
	marketService *marketservice.MarketService
	db            *gorm.DB
}

func NewMarketController(marketService *marketservice.MarketService, databases ...*gorm.DB) *MarketController {
	c := &MarketController{marketService: marketService}
	if len(databases) > 0 {
		c.db = databases[0]
	}
	return c
}

// GetEODData returns stored daily closes. Prices are copied from the provider
// by the market sync worker; a missing series is requested for symbols the
// user holds or watches and appears after the worker's next run.
func (ctrl *MarketController) GetEODData(c fiber.Ctx, userID uuid.UUID) error {
	if raw := c.Params("symbol"); strings.HasPrefix(raw, "MANUAL-") {
		return ctrl.manual(c, userID, raw)
	}
	symbol := strings.ToUpper(strings.TrimSpace(c.Params("symbol")))
	if symbol == "" {
		return fiber.NewError(fiber.StatusBadRequest, "Symbol is required")
	}
	if ctrl.db == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "Market data is unavailable")
	}
	to := c.Query("to", time.Now().UTC().Format("2006-01-02"))
	from := c.Query("from")
	if from == "" {
		if end, err := time.Parse("2006-01-02", to); err == nil {
			from = end.AddDate(0, -1, 0).Format("2006-01-02")
		}
	}
	data, err := marketservice.StoredHistory(ctrl.db, symbol, from, to)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	if len(data) == 0 {
		if used, err := marketservice.UsedBy(ctrl.db, userID, symbol); err == nil && used {
			if err := marketservice.Track(ctrl.db, symbol, from); err != nil {
				return err
			}
		}
	}
	if c.Query("order") == "d" {
		slices.Reverse(data)
	}
	return apiresponse.RespondOK(c, data)
}

// GetLivePrice returns the latest stored price. Symbols the worker does not
// sync yet (for example while adding a new holding) fall back to one delayed
// provider quote, which is stored for later reads.
func (ctrl *MarketController) GetLivePrice(c fiber.Ctx, userID uuid.UUID) error {
	if raw := c.Params("symbol"); strings.HasPrefix(raw, "MANUAL-") {
		return ctrl.manual(c, userID, raw)
	}
	symbol := strings.ToUpper(strings.TrimSpace(c.Params("symbol")))
	if symbol == "" {
		return fiber.NewError(fiber.StatusBadRequest, "Symbol is required")
	}
	if ctrl.db != nil {
		stored, err := marketservice.StoredQuotes(ctrl.db, []string{symbol})
		if err != nil {
			return err
		}
		if len(stored) == 1 {
			return apiresponse.RespondOK(c, stored[0])
		}
	}
	code, exchange := parseSymbol(symbol)
	data, err := ctrl.marketService.GetLivePrice(&marketmodel.LivePriceRequest{Symbol: code, Exchange: exchange})
	if err != nil {
		return marketErrorResponse(c, err)
	}
	if ctrl.db != nil && portfolio.ValidNumber(data.Close) && data.Close > 0 {
		// The stored quote is a cache; failing to write it must not fail the read.
		_ = marketservice.StoreQuote(ctrl.db, symbol, *data, time.Now().UTC())
	}
	return apiresponse.RespondOK(c, data)
}

// GetMultipleLivePrices returns the latest stored prices; symbols without
// stored data are omitted.
func (ctrl *MarketController) GetMultipleLivePrices(c fiber.Ctx, _ uuid.UUID) error {
	symbolsParam := c.Query("symbols")
	if symbolsParam == "" {
		return fiber.NewError(fiber.StatusBadRequest, "Symbols parameter is required")
	}

	symbols := strings.Split(symbolsParam, ",")
	if len(symbols) > 50 {
		return fiber.NewError(400, "Request at most 50 quotes")
	}
	for i := range symbols {
		symbols[i] = strings.ToUpper(strings.TrimSpace(symbols[i]))
		if strings.HasPrefix(symbols[i], "MANUAL-") {
			return fiber.NewError(400, "Request manual valuations individually")
		}
	}
	if ctrl.db == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "Market data is unavailable")
	}
	data, err := marketservice.StoredQuotes(ctrl.db, symbols)
	if err != nil {
		return err
	}
	return apiresponse.RespondOK(c, data)
}

// SearchAssets searches for assets by query
func (ctrl *MarketController) SearchAssets(c fiber.Ctx, _ uuid.UUID) error {
	query := c.Query("q")
	if query == "" {
		return fiber.NewError(fiber.StatusBadRequest, "Search query 'q' is required")
	}

	limit := fiber.Query[int](c, "limit", 10)

	req := &marketmodel.SearchRequest{
		Query: query,
		Limit: limit,
	}

	results, err := ctrl.marketService.SearchAssets(req)
	if err != nil {
		return marketErrorResponse(c, err)
	}

	return apiresponse.RespondOK(c, results)
}

func parseSymbol(symbolParam string) (symbol, exchange string) {
	parts := strings.SplitN(symbolParam, ".", 2)
	symbol = parts[0]
	if len(parts) > 1 {
		exchange = parts[1]
	}
	return
}
