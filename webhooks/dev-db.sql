-- Creates the webhooks' local development login and its two databases. Run once, as the postgres user:
--   & "C:\Program Files\PostgreSQL\18\bin\psql.exe" -U postgres -f dev-db.sql
-- The password is public on purpose: this login is for your own machine only.
create role webhooks_dev login password 'webhooks_dev';
create database webhooks_dev owner webhooks_dev;
create database webhooks_test owner webhooks_dev;
