-- Owner request 30.11.2026: monthly per-card withdrawal limit
--   Банк ПСБ  -> 600 000 ₽,  Сбербанк -> 1 500 000 ₽.
-- Changes only banks.withdrawal_limit_cents with one audit per bank; idempotent;
-- stops if a limit was changed to anything other than the previous 1 000 000 ₽ or the target.
BEGIN ISOLATION LEVEL SERIALIZABLE;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
LOCK TABLE banks, audit_events IN SHARE ROW EXCLUSIVE MODE;
CREATE TEMP TABLE limit_plan ON COMMIT DROP AS SELECT * FROM (VALUES
 ('8bfa84b7-3cab-4bd9-92b6-30e2b91c43ea'::uuid, 'Банк ПСБ', 60000000::bigint),
 ('3da7a5fb-d10c-41af-85ae-302e96d45fd6'::uuid, 'Сбербанк', 150000000::bigint)
) AS p(bank_id, name, target);
DO $fix$
DECLARE changed integer;
BEGIN
 IF current_database() NOT IN ('metallist_demo', 'metallist_platform_test')
 OR (SELECT max(version) FROM schema_migrations) <> 35 THEN
  RAISE EXCEPTION 'Unexpected target database or schema version';
 END IF;
 IF (SELECT count(*) FROM banks b JOIN limit_plan p ON p.bank_id = b.id AND p.name = b.name) <> 2
 OR EXISTS (SELECT 1 FROM banks b JOIN limit_plan p ON p.bank_id = b.id
            WHERE b.withdrawal_limit_cents IS DISTINCT FROM 100000000 AND b.withdrawal_limit_cents <> p.target) THEN
  RAISE EXCEPTION 'Bank records or current limits changed; review before applying';
 END IF;
 INSERT INTO audit_events(id, actor_id, actor_role, channel, action, object_type, object_id, outcome, reason, detail)
 SELECT gen_random_uuid(), NULL, NULL, 'operations', 'bank_withdrawal_limit_change', 'bank', b.id, 'success',
        'Лимит снятий ПСБ 600 000 ₽, Сбербанк 1 500 000 ₽ по запросу владельца 30.11.2026',
        jsonb_build_object('before_cents', b.withdrawal_limit_cents, 'after_cents', p.target, 'correction_key', 'owner:20261130:psb-sber-limits')
 FROM banks b JOIN limit_plan p ON p.bank_id = b.id WHERE b.withdrawal_limit_cents IS DISTINCT FROM p.target;
 UPDATE banks b SET withdrawal_limit_cents = p.target FROM limit_plan p
 WHERE p.bank_id = b.id AND b.withdrawal_limit_cents IS DISTINCT FROM p.target;
 GET DIAGNOSTICS changed = ROW_COUNT;
 RAISE NOTICE 'Changed % banks', changed;
END $fix$;
SELECT b.name, b.withdrawal_limit_cents / 100 AS limit_rub FROM banks b JOIN limit_plan p ON p.bank_id = b.id ORDER BY b.name;
COMMIT;
