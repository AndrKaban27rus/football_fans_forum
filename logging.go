package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
	_ "time/tzdata"
)

type dailyLog struct {
	root     string
	location *time.Location
	now      func() time.Time
	console  io.Writer
	fallback io.Writer
	mu       sync.Mutex
	date     string
	file     *os.File
	failed   bool
}

func (log *dailyLog) Write(record []byte) (int, error) {
	log.mu.Lock()
	defer log.mu.Unlock()
	_, consoleErr := log.console.Write(record)
	if log.root == "" {
		return len(record), consoleErr
	}

	date := log.now().In(log.location).Format("02.01.2006")
	fileErr := log.append(date, record)
	if fileErr != nil && !log.failed {
		// Avoid repeating the diagnostic on every request when the disk is unavailable.
		fmt.Fprintln(log.fallback, "forum: could not write the daily log file:", fileErr)
	}
	log.failed = fileErr != nil
	if fileErr != nil && consoleErr != nil {
		return 0, fileErr
	}
	return len(record), nil
}

func (log *dailyLog) append(date string, record []byte) error {
	if date != log.date && log.file != nil {
		log.file.Close()
		log.file = nil
	}
	if log.file == nil {
		dir := filepath.Join(log.root, date)
		if err := os.MkdirAll(dir, 0750); err != nil {
			return err
		}
		file, err := os.OpenFile(filepath.Join(dir, "app.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0640)
		if err != nil {
			return err
		}
		log.file, log.date = file, date
	}
	if _, err := log.file.Write(record); err != nil {
		log.file.Close()
		log.file = nil
		return err
	}
	return nil
}

func (log *dailyLog) Close() error {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.file == nil {
		return nil
	}
	err := log.file.Close()
	log.file = nil
	return err
}

func newForumLogger(service string) (*slog.Logger, *dailyLog) {
	location, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		location = time.FixedZone("MSK", 3*60*60)
	}
	dir := os.Getenv("FORUM_LOG_DIR")
	if dir == "" && service != "migration" {
		dir = "logs"
	}
	output := &dailyLog{root: dir, location: location, now: time.Now, console: os.Stdout, fallback: os.Stderr}
	handler := slog.NewJSONHandler(output, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
			if len(groups) == 0 && attr.Key == slog.TimeKey {
				attr.Value = slog.TimeValue(attr.Value.Time().In(location))
			}
			return attr
		},
	})
	return slog.New(handler).With("service", service), output
}
