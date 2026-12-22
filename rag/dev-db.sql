-- Creates the RAG platform's local development login and its two databases. Run once, as the postgres user:
--   & "C:\Program Files\PostgreSQL\18\bin\psql.exe" -U postgres -f dev-db.sql
-- The password is public on purpose: this login is for your own machine only.
create role rag_dev login password 'rag_dev';
create database rag_dev owner rag_dev;
create database rag_test owner rag_dev;
