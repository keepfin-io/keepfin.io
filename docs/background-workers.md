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

The market sync worker is the only component that requests prices from the
provider in the background. Pages, reports and calculations read the database:
`market_prices` (daily closes), `market_quotes` (latest delayed intraday quote)
and `price_overrides` (administrator corrections, which always win). Two
interactive endpoints still call the provider directly: asset search and the
single-symbol quote used while adding a holding when nothing is stored yet.

Each `market_instruments` row is one symbol's schedule and its durable work item:

1. **Discovery** (every five minutes) registers every symbol in activities,
   holdings and watchlists, plus the currency pairs that activities and reports
   need, with the earliest date their history is needed from (first activity
   minus seven days; one year for watchlist-only symbols). Read paths that miss
   a price call `Track`, so a new symbol usually starts syncing at once.
2. **Backfill**: the first sync requests the whole needed range in one request.
   When an older activity widens the range, the missing history is requested once.
3. **Daily closes**: afterwards each symbol is synced 30 minutes after its
   exchange closes (`app/services/market/calendar.go`), re-reading the last seven
   days so provider corrections are picked up. A missing close is re-checked
   hourly for six hours, then treated as a holiday, so no holiday calendar is needed.
4. **Intraday quotes**: while an exchange is open, held and watched symbols get a
   delayed quote every `MARKET_QUOTE_INTERVAL` (default 15 minutes, `0` disables).
   Today's quote values positions until the official close replaces it. FX pairs
   use daily closes only.

Claims use `FOR UPDATE SKIP LOCKED` with a five-minute lease, so replicas never
sync the same symbol twice and a crashed replica's claim expires. Failed syncs
back off quadratically (5 minutes up to 6 hours) and keep retrying; after three
consecutive failures the market data page shows the symbol as failed and offers
a retry. Symbols nobody used for 30 days stop syncing until they are needed again.

Each replica waits `MARKET_REQUEST_GAP` (default 1 second) between provider
requests. The budget is per replica: with several replicas, set
`MARKET_SYNC_ENABLED=false` on all but one to keep a single request budget.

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
