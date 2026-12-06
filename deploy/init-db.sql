\set app_password `cat /run/secrets/db_app`
CREATE ROLE forum_app NOLOGIN NOSUPERUSER NOBYPASSRLS;
CREATE ROLE forum_runtime LOGIN NOSUPERUSER NOBYPASSRLS IN ROLE forum_app PASSWORD :'app_password';
