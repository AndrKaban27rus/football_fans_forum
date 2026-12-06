package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	service := "api"
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "frontend":
			service = "frontend"
		case "migrate":
			service = "migration"
		}
	}
	log, output := newForumLogger(service)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, log)
	stop()
	if err != nil {
		log.Error("forum_stopped", "reason", err.Error())
	}
	if closeErr := output.Close(); closeErr != nil {
		fmt.Fprintln(os.Stderr, "forum: could not close the daily log file:", closeErr)
	}
	if err != nil {
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger) error {
	if len(os.Args) == 2 && os.Args[1] == "frontend" {
		return runFrontend(ctx, log)
	}
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	secret, err := loadSecretSource(startup)
	if err != nil {
		return err
	}
	db, err := openDatabase(startup, secret)
	if err != nil {
		return err
	}
	defer db.Close()
	if len(os.Args) == 2 && os.Args[1] == "migrate" {
		return migrate(startup, db)
	}
	if len(os.Args) != 1 {
		return errors.New("usage: forum [frontend|migrate]")
	}
	cfg, err := loadSettings()
	if err != nil {
		return err
	}
	st := store{db}
	if err := st.checkRuntimeRole(startup); err != nil {
		return err
	}
	mail := mailer{cfg: cfg, secret: secret, log: log, queue: make(chan verificationMail, 64)}
	app := newApp(cfg, st, log, mail.enqueue)
	go mail.run(ctx)
	go maintain(ctx, time.Hour, st.purgeExpired, log, "cleanup_failed")
	go maintain(ctx, 15*time.Second, st.purgeExpiredPosts, log, "post_cleanup_failed")

	return serveHTTP(ctx, cfg.address, app.routes(), log)
}

func serveHTTP(ctx context.Context, address string, handler http.Handler, log *slog.Logger) error {
	server := http.Server{
		Addr: address, Handler: handler,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.ListenAndServe() }()
	log.Info("forum_started", "address", address)
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

func maintain(ctx context.Context, every time.Duration, cleanup func(context.Context) error, log *slog.Logger, event string) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		operation, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := cleanup(operation)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Warn(event)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
