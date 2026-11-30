-- Owner request 30.11.2026: monthly per-card withdrawal limit 1 000 000 ₽ for every bank.
-- Changes only banks.withdrawal_limit_cents; one bank_withdrawal_limit_change audit per bank.
-- Idempotent; stops if any bank already has a different, manually set limit.
BEGIN ISOLATION LEVEL SERIALIZABLE;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
LOCK TABLE banks, audit_events IN SHARE ROW EXCLUSIVE MODE;
DO $fix$
DECLARE
 correction_key CONSTANT text := 'owner:20261130:bank-limits-1m';
 target CONSTANT bigint := 100000000;
 changed integer;
BEGIN
 IF current_database() NOT IN ('metallist_demo', 'metallist_platform_test')
 OR (SELECT max(version) FROM schema_migrations) <> 35 THEN
  RAISE EXCEPTION 'Unexpected target database or schema version';
 END IF;
 IF EXISTS (SELECT 1 FROM banks WHERE withdrawal_limit_cents IS NOT NULL AND withdrawal_limit_cents <> target) THEN
  RAISE EXCEPTION 'A bank already has a different limit; review before overwriting';
 END IF;
 INSERT INTO audit_events(id, actor_id, actor_role, channel, action, object_type, object_id, outcome, reason, detail)
 SELECT gen_random_uuid(), NULL, NULL, 'operations', 'bank_withdrawal_limit_change', 'bank', b.id, 'success',
        'Лимит снятий 1 000 000 ₽ в месяц всем банкам по запросу владельца 30.11.2026',
        jsonb_build_object('before_cents', NULL, 'after_cents', target, 'correction_key', correction_key)
 FROM banks b WHERE b.withdrawal_limit_cents IS NULL;
 UPDATE banks SET withdrawal_limit_cents = target WHERE withdrawal_limit_cents IS NULL;
 GET DIAGNOSTICS changed = ROW_COUNT;
 IF EXISTS (SELECT 1 FROM banks WHERE withdrawal_limit_cents IS DISTINCT FROM target) THEN
  RAISE EXCEPTION 'Post-check failed';
 END IF;
 RAISE NOTICE 'Limit set for % banks', changed;
END $fix$;
SELECT count(*) AS banks, count(*) FILTER (WHERE withdrawal_limit_cents = 100000000) AS with_1m FROM banks;
COMMIT;
