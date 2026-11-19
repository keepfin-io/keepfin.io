package database

import "gorm.io/gorm"

func initializeWorkerNotifications(db *gorm.DB) error {
	// NOTIFY is delivered only after commit. Keep financial/identity data out of
	// its payload, which is visible to every listener in the same database.
	return db.Exec(`
CREATE OR REPLACE FUNCTION keepfin_notify_worker() RETURNS trigger AS $$
BEGIN
  PERFORM pg_notify(TG_ARGV[0], TG_TABLE_SCHEMA);
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS keepfin_holdings_changed ON holding_search_states;
CREATE TRIGGER keepfin_holdings_changed AFTER INSERT OR UPDATE OF revision, indexed_revision ON holding_search_states
FOR EACH ROW WHEN (NEW.revision > NEW.indexed_revision)
EXECUTE FUNCTION keepfin_notify_worker('keepfin_holdings_changed');

-- market_jobs was replaced by the market_instruments sync schedule. The legacy
-- table is left in place for operators to drop; only its trigger is removed.
DO $$
BEGIN
  IF to_regclass('market_jobs') IS NOT NULL THEN
    DROP TRIGGER IF EXISTS keepfin_market_jobs_changed ON market_jobs;
  END IF;
END
$$;

-- Wake the sync worker when a symbol becomes due outside its own schedule
-- (new symbol, wider history, explicit refresh). The API writes next_sync_at
-- with its own clock, so a minute of tolerance absorbs clock skew between the
-- API and PostgreSQL. Leases and the worker's own reschedules (at least five
-- minutes ahead) do not match the condition.
DROP TRIGGER IF EXISTS keepfin_market_sync_changed ON market_instruments;
CREATE TRIGGER keepfin_market_sync_changed AFTER INSERT OR UPDATE OF next_sync_at, history_from, needed_at ON market_instruments
FOR EACH ROW WHEN (NEW.next_sync_at <= now() + interval '1 minute' AND (NEW.lease_until IS NULL OR NEW.lease_until < now()))
EXECUTE FUNCTION keepfin_notify_worker('keepfin_market_sync_changed');

DROP TRIGGER IF EXISTS keepfin_market_config_changed ON market_configs;
CREATE TRIGGER keepfin_market_config_changed AFTER INSERT OR UPDATE OR DELETE ON market_configs
FOR EACH STATEMENT EXECUTE FUNCTION keepfin_notify_worker('keepfin_market_config_changed');
`).Error
}
