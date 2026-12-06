package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type settings struct {
	development bool
	apiMode     bool
	origin      string
	address     string
	mailAddress string
	mailFrom    string
	proxy       string
}

func loadSettings() (settings, error) {
	cfg := settings{
		development: os.Getenv("FORUM_ENV") == "development",
		apiMode:     true,
		origin:      os.Getenv("FORUM_ORIGIN"),
		address:     os.Getenv("FORUM_LISTEN"),
		mailAddress: os.Getenv("FORUM_SMTP_ADDRESS"),
		mailFrom:    os.Getenv("FORUM_SMTP_FROM"),
		proxy:       os.Getenv("FORUM_TRUSTED_PROXY"),
	}
	if _, err := publicOrigin(cfg.origin, cfg.development); err != nil {
		return cfg, err
	}
	if cfg.address == "" {
		cfg.address = ":8080"
	}
	if _, _, err := net.SplitHostPort(cfg.mailAddress); err != nil || !validEmail(cfg.mailFrom) {
		return cfg, errors.New("configure FORUM_SMTP_ADDRESS and FORUM_SMTP_FROM")
	}
	if cfg.proxy != "" && net.ParseIP(cfg.proxy) == nil {
		return cfg, errors.New("FORUM_TRUSTED_PROXY must be a single IP")
	}
	return cfg, nil
}

func parseOrigin(value string) (*url.URL, error) {
	origin, err := url.Parse(value)
	if err != nil || origin.Hostname() == "" || origin.User != nil || origin.Path != "" ||
		origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" ||
		(origin.Scheme != "https" && origin.Scheme != "http") {
		return nil, errors.New("expected an HTTP origin without a trailing slash")
	}
	return origin, nil
}

func publicOrigin(value string, development bool) (*url.URL, error) {
	origin, err := parseOrigin(value)
	if err != nil {
		return nil, err
	}
	local := origin.Hostname() == "localhost" || origin.Hostname() == "127.0.0.1" || origin.Hostname() == "::1"
	if origin.Scheme != "https" && !(development && local) {
		return nil, errors.New("public origins require HTTPS outside loopback development")
	}
	return origin, nil
}

type credentials struct {
	Username     string `json:"username"`
	Password     string `json:"password"`
	SMTPUsername string `json:"smtp_username"`
	SMTPPassword string `json:"smtp_password"`
}

type secretSource func(context.Context) (credentials, error)

func loadSecretSource(ctx context.Context) (secretSource, error) {
	if id := os.Getenv("FORUM_AWS_SECRET_ID"); id != "" {
		cfg, err := config.LoadDefaultConfig(ctx)
		if err != nil {
			return nil, errors.New("cannot load AWS SDK configuration")
		}
		client := secretsmanager.NewFromConfig(cfg)
		return func(ctx context.Context) (credentials, error) {
			result, err := client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{
				SecretId: aws.String(id), VersionStage: aws.String("AWSCURRENT"),
			})
			var values credentials
			if err != nil || result.SecretString == nil {
				return values, errors.New("cannot read AWS Secrets Manager secret")
			}
			if json.Unmarshal([]byte(*result.SecretString), &values) != nil ||
				values.Username == "" || values.Password == "" {
				return credentials{}, errors.New("invalid database credentials in AWS Secrets Manager")
			}
			return values, nil
		}, nil
	}
	if path := os.Getenv("FORUM_DB_PASSWORD_FILE"); os.Getenv("FORUM_ENV") == "development" && path != "" {
		return func(context.Context) (credentials, error) {
			value, err := os.ReadFile(path)
			password := strings.TrimRight(string(value), "\r\n")
			if err != nil || password == "" {
				return credentials{}, errors.New("cannot read development database password file")
			}
			return credentials{Password: password}, nil
		}, nil
	}
	return nil, errors.New("configure FORUM_AWS_SECRET_ID or a development password file")
}

func openDatabase(ctx context.Context, source secretSource) (*pgxpool.Pool, error) {
	dsn, err := url.Parse(os.Getenv("FORUM_DB_URL"))
	if err != nil || dsn.Scheme != "postgresql" || dsn.Hostname() == "" || dsn.Fragment != "" {
		return nil, errors.New("FORUM_DB_URL must be a PostgreSQL connection URL")
	}
	if dsn.User != nil {
		if _, ok := dsn.User.Password(); ok {
			return nil, errors.New("FORUM_DB_URL must not contain a password")
		}
	}
	query := dsn.Query()
	for key, values := range query {
		if len(values) != 1 {
			return nil, errors.New("duplicate FORUM_DB_URL parameter")
		}
		switch key {
		case "sslmode", "sslrootcert":
		default:
			return nil, errors.New("unsupported FORUM_DB_URL parameter")
		}
	}
	if os.Getenv("FORUM_ENV") != "development" && query.Get("sslmode") != "verify-full" {
		return nil, errors.New("production PostgreSQL requires sslmode=verify-full")
	}
	cfg, err := pgxpool.ParseConfig(dsn.String())
	if err != nil {
		return nil, errors.New("invalid FORUM_DB_URL")
	}
	cfg.MaxConns = 10
	cfg.MaxConnLifetime = 15 * time.Minute
	cfg.MaxConnLifetimeJitter = time.Minute
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	cfg.BeforeConnect = func(ctx context.Context, conn *pgx.ConnConfig) error {
		if conn.TLSConfig != nil {
			conn.TLSConfig = conn.TLSConfig.Clone()
			conn.TLSConfig.MinVersion = tls.VersionTLS12
		}
		values, err := source(ctx)
		if err != nil {
			return err
		}
		if values.Username != "" {
			conn.User = values.Username
		}
		conn.Password = values.Password
		return nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, errors.New("cannot create database pool")
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, errors.New("cannot connect to PostgreSQL; check credentials, network and TLS configuration")
	}
	return pool, nil
}
