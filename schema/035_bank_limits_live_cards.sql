-- Additive migration; apply after 034 in one transaction.
-- banks.withdrawal_limit_cents: bank's monthly withdrawal limit per card (NULL = not set).
-- cards.live: «Живая» card, normally used for a single payment.
DO $$ BEGIN
 IF (SELECT max(version) FROM schema_migrations) <> 34 THEN
  RAISE EXCEPTION 'schema 035 requires version 34';
 END IF;
END $$;
ALTER TABLE banks ADD COLUMN withdrawal_limit_cents bigint CHECK (withdrawal_limit_cents > 0);
ALTER TABLE cards ADD COLUMN live boolean NOT NULL DEFAULT false;
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='metallist_demo_app') THEN
  GRANT UPDATE(withdrawal_limit_cents) ON banks TO metallist_demo_app;
  GRANT UPDATE(live) ON cards TO metallist_demo_app;
 END IF;
END $$;
INSERT INTO schema_migrations(version) VALUES (35);
