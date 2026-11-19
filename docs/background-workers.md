# Background workers

PostgreSQL stores pending holdings-index revisions and the market sync schedule. Workers
scan on startup, then wake through `LISTEN/NOTIFY` when a transaction commits.
Notifications carry only the table's schema name. Job contents and ownership
always come from database queries, not notification payloads.

- Holdings: account/holding triggers update the durable outbox and notify workers.
  Successful batches drain without waiting for another interval. Foreground
  mutations still attempt immediate indexing; reads retain the database fallback.
- Market data: see [Market sync](#market-sync). Symbols that become due outside
  their schedule (new symbol, wider history, explicit refresh) wake the worker.
- Provider configuration: changes invalidate the in-process cache on each replica.
  A one-minute cache expiry covers missed notifications, including missing config
  rows (which use the configured environment default).

One dedicated PostgreSQL connection per API instance listens for all channels.
It reconnects with a 5–60 second backoff and wakes workers after resubscribing.
Workers also check once per minute while idle, so a lost notification or listener
outage cannot lose durable work. Index drift is reconciled after five minutes;
scheduled market retries may run up to one fallback interval after becoming due.
Shutdown cancels the listener and both workers and waits for them to finish.

## Market sync

The market sync worker is the only component that requests prices from
providers in the background. Pages, reports and calculations read the database:
`market_prices` (daily closes), `market_quotes` (latest delayed intraday quote)
and `price_overrides` (administrator corrections, which always win). Two
interactive endpoints still call providers directly: asset search and the
single-symbol quote used while adding a holding when nothing is stored yet.

Each `market_instruments` row is one symbol's schedule and its durable work item:

1. **Discovery** (every five minutes) registers every symbol in activities,
   holdings and watchlists, plus the currency pairs that activities and reports
   need, with the earliest date their history is needed from (first activity
   minus seven days; one year for watchlist-only symbols). Read paths that miss
   a price call `Track`, so a new symbol usually starts syncing at once.
2. **Backfill**: the first sync requests the whole needed range in one request.
   When an older activity widens the range, the missing history is requested once.
3. **Daily closes**: afterwards each symbol is synced once its exchange has
   closed and the provider has published the close (`app/services/market/calendar.go`):
   30 minutes after the close by default, 1 hour 45 minutes for Tiingo's US
   prices, which appear at 17:30 New York time. Each sync re-reads the last seven
   days so provider corrections are picked up. A missing close is re-checked
   hourly for six hours, then treated as a holiday, so no holiday calendar is needed.
4. **Intraday quotes** (off by default): with `MARKET_QUOTE_INTERVAL` set, for
   example to `15m`, held and watched symbols get a delayed quote at that
   interval while their exchange is open. Today's quote values positions until
   the official close replaces it. FX pairs use daily closes only. Leave it at
   `0` on free provider plans: each quote is an extra request.

Claims use `FOR UPDATE SKIP LOCKED` with a five-minute lease, so replicas never
sync the same symbol twice and a crashed replica's claim expires. Failed syncs
back off quadratically (5 minutes up to 6 hours) and keep retrying; after three
consecutive failures the market data page shows the symbol as failed and offers
a retry. Symbols nobody used for 30 days stop syncing until they are needed again.

Each replica waits `MARKET_REQUEST_GAP` (default 1 second) between provider
requests. Request budgets are per replica: with several replicas, set
`MARKET_SYNC_ENABLED=false` on all but one to keep a single request budget.

### Providers

`app/services/market/market_service.go` routes every request through the
`Provider` interface (`provider.go`). Keepfin symbols keep the `CODE.EXCHANGE`
form (`AAPL.US`, `BTC-USD.CC`, `EURUSD.FOREX`); each provider maps them to its
own tickers. For a symbol, the preferred provider (`MARKET_DATA_PROVIDER`, or the
administrator's choice on the market data page) is tried first, then every other
configured provider that covers the exchange. A failure, an unknown symbol or a
spent request budget moves on to the next one. Each stored close and quote
records its `source`, and the market data page shows it per symbol.

| Provider | Covers | Credentials |
|---|---|---|
| `tiingo` | US stocks, ETFs and mutual funds; crypto (`.CC`); FX (`.FOREX`) | `TIINGO_API_TOKEN` |
| `eodhd` | Every exchange, including Borsa Istanbul; dividend import | `EODHD_API_TOKEN` |
| `alpha-vantage` | US instruments and daily FX | `ALPHA_VANTAGE_API_KEY` |

Tiingo's free plan allows 50 requests per hour, 1,000 per day and 500 distinct
symbols per month. Keepfin stays within the first two through a request budget
(`TIINGO_REQUESTS_PER_HOUR`, `TIINGO_REQUESTS_PER_DAY`; `0` removes a limit).
When the budget is spent, the worker defers the symbol until the budget has room
again without counting a failure, and the router falls back to another
configured provider if one covers the symbol. A first backfill of many symbols
on the free plan therefore spreads over a few hours. Tiingo's free and
commercial plans are for internal use only; displaying its prices to other
people, as a hosted service does, needs Tiingo's redistribution license.

To add a provider, implement `Provider` in a new file, register it in
`NewMarketService`, and add its credentials to `.env.example` and the Compose files.

The worker replaces the former `market_jobs` queue. The migration removes that
table's trigger but leaves the table and its history in place; it can be dropped
once no older deployment needs it.

Apply the Go migration before starting the updated API to install notification
triggers. Production Compose's migration service performs this step; development
`make hot` runs it inside the Go container before releasing its HTTP server.
The runtime role needs no new table grants, DDL privileges, or external queue service. With a connection
pooler, the listener requires session pooling or a direct PostgreSQL connection.

Run isolated PostgreSQL/Typesense and restricted-role integration tests with:

```sh
sh scripts/test-db-security.sh --workers
```

The harness creates disposable containers, schemas, and search collections; it
does not target the application's database or search index.
