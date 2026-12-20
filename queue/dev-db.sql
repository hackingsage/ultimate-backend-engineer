-- Creates the queue's local development login and its two databases. Run once, as the postgres user:
--   & "C:\Program Files\PostgreSQL\18\bin\psql.exe" -U postgres -f dev-db.sql
-- The password is public on purpose: this login is for your own machine only.
create role queue_dev login password 'queue_dev';
create database queue_dev owner queue_dev;
create database queue_test owner queue_dev;
