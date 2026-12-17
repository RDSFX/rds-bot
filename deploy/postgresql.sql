\set ON_ERROR_STOP on
\encoding UTF8
-- Run once with psql as the cluster administrator, connected to postgres.
-- Abort before changing existing roles or databases with these names.
DO $init$
BEGIN
  IF EXISTS (SELECT FROM pg_roles WHERE rolname IN ('rds_bot','rds_reader'))
     OR EXISTS (SELECT FROM pg_database WHERE datname='rds_bot') THEN
    RAISE EXCEPTION 'rds_bot database or role already exists. Review existing installation.';
  END IF;
  CREATE ROLE rds_bot LOGIN;
  CREATE ROLE rds_reader LOGIN;
END
$init$;
CREATE DATABASE rds_bot ENCODING 'UTF8' TEMPLATE template0;
\connect rds_bot
BEGIN;
REVOKE ALL ON DATABASE rds_bot FROM PUBLIC;
GRANT CONNECT ON DATABASE rds_bot TO rds_bot, rds_reader;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT CREATE, USAGE ON SCHEMA public TO rds_bot;
GRANT USAGE ON SCHEMA public TO rds_reader;
ALTER DEFAULT PRIVILEGES FOR ROLE rds_bot IN SCHEMA public GRANT SELECT ON TABLES TO rds_reader;
ALTER ROLE rds_reader IN DATABASE rds_bot SET default_transaction_read_only = on;
COMMIT;
\echo 'Set passwords for rds_bot and rds_reader in an interactive administrator psql session.'
