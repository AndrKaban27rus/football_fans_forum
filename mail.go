package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"net/url"
	"time"
)

type verificationMail struct{ address, token string }

type mailer struct {
	cfg    settings
	secret secretSource
	log    *slog.Logger
	queue  chan verificationMail
}

func (m mailer) enqueue(address, token string) {
	select {
	case m.queue <- verificationMail{address: address, token: token}:
	default:
		m.log.Warn("verification_mail_queue_full")
	}
}

func (m mailer) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case message := <-m.queue:
			timeout, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := m.send(timeout, message)
			cancel()
			if err != nil {
				m.log.Warn("verification_mail_failed")
			}
		}
	}
}

func (m mailer) send(ctx context.Context, message verificationMail) error {
	var values credentials
	if !m.cfg.development {
		var err error
		values, err = m.secret(ctx)
		if err != nil {
			return err
		}
		if values.SMTPUsername == "" || values.SMTPPassword == "" {
			return errors.New("SMTP credentials are required")
		}
	}
	host, _, err := net.SplitHostPort(m.cfg.mailAddress)
	if err != nil {
		return err
	}
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", m.cfg.mailAddress)
	if err != nil {
		return err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer client.Close()
	if !m.cfg.development {
		if err := client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
		if err := client.Auth(smtp.PlainAuth("", values.SMTPUsername, values.SMTPPassword, host)); err != nil {
			return err
		}
	}
	if err := client.Mail(m.cfg.mailFrom); err != nil {
		return err
	}
	if err := client.Rcpt(message.address); err != nil {
		return err
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	link := m.cfg.origin + "/verify?token=" + url.QueryEscape(message.token)
	_, err = fmt.Fprintf(writer, "From: %s\r\nTo: %s\r\nSubject: Football Fans Forum email confirmation\r\n"+
		"Content-Type: text/plain; charset=UTF-8\r\n\r\n"+
		"Confirm your email address using this link (valid for 24 hours):\r\n%s\r\n", m.cfg.mailFrom, message.address, link)
	if err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return client.Quit()
}
