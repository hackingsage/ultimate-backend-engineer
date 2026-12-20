-- Creates the local development login and its two databases. Run once, as the postgres user:
--   & "C:\Program Files\PostgreSQL\18\bin\psql.exe" -U postgres -f dev-db.sql
-- The password is public on purpose: this login is for your own machine only.
create role api_dev login password 'api_dev';
create database api_dev owner api_dev;
create database api_test owner api_dev;
