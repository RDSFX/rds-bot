DO $init$
BEGIN
  EXECUTE format('CREATE ROLE rds_bot LOGIN PASSWORD %L', btrim(pg_read_file('/run/secrets/bot'), E' \r\n'));
  EXECUTE format('CREATE ROLE rds_reader LOGIN PASSWORD %L', btrim(pg_read_file('/run/secrets/reader'), E' \r\n'));
END
$init$;
REVOKE ALL ON DATABASE rds_bot FROM PUBLIC;
GRANT CONNECT ON DATABASE rds_bot TO rds_bot, rds_reader;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT CREATE, USAGE ON SCHEMA public TO rds_bot;
GRANT USAGE ON SCHEMA public TO rds_reader;
ALTER DEFAULT PRIVILEGES FOR ROLE rds_bot IN SCHEMA public GRANT SELECT ON TABLES TO rds_reader;
ALTER ROLE rds_reader SET default_transaction_read_only = on;
CREATE DATABASE rds_bot_test OWNER rds_bot;
REVOKE ALL ON DATABASE rds_bot_test FROM PUBLIC;
