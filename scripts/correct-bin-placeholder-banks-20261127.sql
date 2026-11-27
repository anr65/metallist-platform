-- Owner-requested 27.11.2026: move cards from the two historical BIN placeholder
-- banks to the verified NSPK bank records. Only cards.bank_id changes; ledger,
-- registries, requests and observations reference cards and stay untouched.
--   BIN220015 -> Альфа-Банк      (binlist.net 220015: JSC Alfa-Bank, Mir)
--   BIN220038 -> Россельхозбанк  (binlist.net 220038: JSC Russian Agricultural Bank, Mir;
--                                 all 13 existing Россельхозбанк cards also start with 220038)
-- Idempotent: a second run reports "already applied" without changes.
BEGIN ISOLATION LEVEL SERIALIZABLE;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
SELECT pg_advisory_xact_lock(704128);
LOCK TABLE cards, banks, audit_events IN SHARE ROW EXCLUSIVE MODE;
CREATE TEMP TABLE bank_moves ON COMMIT DROP AS SELECT * FROM (VALUES
 ('fa6b3905-c1cf-4dbb-99c6-6f45a2e0b571'::uuid, 'BIN220015', 'f1c99717-5a63-44e6-a28b-03d7fd88ad5f'::uuid, 'Альфа-Банк', '220015', 53),
 ('0a6ed927-8d79-4ba5-a094-f34502165a0e'::uuid, 'BIN220038', '62c10d64-03a1-4c47-bfd5-a630133e1ba8'::uuid, 'Россельхозбанк', '220038', 55)
) AS m(from_bank, from_code, to_bank, to_name, bin, expected_cards);
DO $fix$
DECLARE
 correction_key CONSTANT text := 'owner:20261127:bin-placeholder-banks';
 ledger_before text; ledger_after text; moved integer; prior integer; mv record;
BEGIN
 IF current_database() NOT IN ('metallist_demo', 'metallist_platform_test')
 OR (SELECT max(version) FROM schema_migrations) <> 34 THEN
  RAISE EXCEPTION 'Unexpected target database or schema version';
 END IF;
 SELECT count(*) INTO prior FROM audit_events WHERE action = 'card_bank_change' AND detail->>'correction_key' = correction_key;
 IF prior > 0 THEN
  IF prior <> (SELECT sum(expected_cards) FROM bank_moves)
  OR EXISTS (SELECT 1 FROM cards c JOIN bank_moves m ON m.from_bank = c.bank_id) THEN
   RAISE EXCEPTION 'Prior correction conflicts with current state';
  END IF;
  RAISE NOTICE 'Already applied; no changes';
  RETURN;
 END IF;
 FOR mv IN SELECT * FROM bank_moves LOOP
  IF NOT EXISTS (SELECT 1 FROM banks WHERE id = mv.from_bank AND code = mv.from_code AND NOT selectable)
  OR NOT EXISTS (SELECT 1 FROM banks WHERE id = mv.to_bank AND name = mv.to_name AND source = 'nspk_sbp' AND selectable) THEN
   RAISE EXCEPTION 'Bank records changed for %', mv.from_code;
  END IF;
  IF (SELECT count(*) FROM cards WHERE bank_id = mv.from_bank) <> mv.expected_cards
  OR EXISTS (SELECT 1 FROM cards WHERE bank_id = mv.from_bank AND left(regexp_replace(mask, '[^0-9]', '', 'g'), 6) <> mv.bin)
  OR EXISTS (SELECT 1 FROM cards WHERE bank_id = mv.to_bank AND left(regexp_replace(mask, '[^0-9]', '', 'g'), 6) <> mv.bin AND mv.bin = '220038') THEN
   RAISE EXCEPTION 'Unexpected cards for %', mv.from_code;
  END IF;
  IF EXISTS (SELECT 1 FROM cards c JOIN cards d ON d.mask = c.mask AND d.bank_id = mv.to_bank WHERE c.bank_id = mv.from_bank) THEN
   RAISE EXCEPTION 'Mask collision in target bank %', mv.to_name;
  END IF;
 END LOOP;
 SELECT md5(COALESCE(string_agg(to_jsonb(p)::text, '' ORDER BY p.id), '')) INTO ledger_before FROM postings p;
 INSERT INTO audit_events(id, actor_id, actor_role, channel, action, object_type, object_id, outcome, reason, detail)
 SELECT gen_random_uuid(), NULL, NULL, 'operations', 'card_bank_change', 'card', c.id, 'success',
        'BIN-заглушка заменена на банк НСПК по запросу владельца 27.11.2026',
        jsonb_build_object('before', m.from_bank, 'after', m.to_bank, 'correction_key', correction_key)
 FROM cards c JOIN bank_moves m ON m.from_bank = c.bank_id;
 UPDATE cards c SET bank_id = m.to_bank FROM bank_moves m WHERE c.bank_id = m.from_bank;
 GET DIAGNOSTICS moved = ROW_COUNT;
 SELECT md5(COALESCE(string_agg(to_jsonb(p)::text, '' ORDER BY p.id), '')) INTO ledger_after FROM postings p;
 IF moved <> (SELECT sum(expected_cards) FROM bank_moves) OR ledger_before <> ledger_after
 OR EXISTS (SELECT 1 FROM cards c JOIN bank_moves m ON m.from_bank = c.bank_id) THEN
  RAISE EXCEPTION 'Post-check failed: moved %', moved;
 END IF;
 RAISE NOTICE 'Moved % cards', moved;
END $fix$;
SELECT b.name, count(c.id) FROM banks b LEFT JOIN cards c ON c.bank_id = b.id
WHERE b.id IN (SELECT from_bank FROM bank_moves UNION SELECT to_bank FROM bank_moves) GROUP BY b.name ORDER BY b.name;
COMMIT;
