package notifier

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/smtp"
	"strings"
	"time"

	"crontab-reminder/internal/model"
)

type EmailConfig struct {
	Host string
	Port int
	User string
	Pass string
	From string
}

type EmailNotifier struct {
	cfg EmailConfig
}

func NewEmailNotifier(cfg EmailConfig) *EmailNotifier {
	return &EmailNotifier{cfg: cfg}
}

func (n *EmailNotifier) Send(ctx context.Context, payload model.NotificationPayload, target string) error {
	if strings.ContainsAny(payload.Title+n.cfg.From+target, "\r\n") {
		return fmt.Errorf("invalid email header")
	}
	addr := fmt.Sprintf("%s:%d", n.cfg.Host, n.cfg.Port)
	auth := smtp.PlainAuth("", n.cfg.User, n.cfg.Pass, n.cfg.Host)
	resolution := inspectSMTPResolution(ctx, n.cfg.Host)

	msg := strings.Builder{}
	msg.WriteString(fmt.Sprintf("From: %s\r\n", n.cfg.From))
	msg.WriteString(fmt.Sprintf("To: %s\r\n", target))
	msg.WriteString(fmt.Sprintf("Subject: %s\r\n", payload.Title))
	msg.WriteString("MIME-Version: 1.0\r\n")
	msg.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	msg.WriteString("\r\n")
	msg.WriteString(FormatNotification(payload))

	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("smtp connect %s: %w", addr, annotateSMTPError(err, resolution))
	}
	// net/smtp ignores context; bound the whole session with a connection
	// deadline so a stalling server can't hang past the caller's timeout.
	deadline := smtpDeadline(ctx)
	_ = conn.SetDeadline(deadline)
	// Shutdown can cancel a step well before its original SMTP deadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	client, err := smtp.NewClient(conn, n.cfg.Host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp greeting %s: %w", addr, annotateSMTPError(err, resolution))
	}
	defer func() {
		_ = client.Close()
	}()

	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(&tls.Config{ServerName: n.cfg.Host}); err != nil {
			return fmt.Errorf("smtp STARTTLS %s: %w", addr, err)
		}
	}

	if n.cfg.User != "" || n.cfg.Pass != "" {
		if _, secure := client.TLSConnectionState(); !secure {
			return fmt.Errorf("SMTP credentials require TLS")
		}
		if ok, _ := client.Extension("AUTH"); !ok {
			return fmt.Errorf("SMTP AUTH unavailable")
		}
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("SMTP authentication failed")
		}
	}

	if err := client.Mail(n.cfg.From); err != nil {
		return fmt.Errorf("smtp MAIL FROM %q via %s: %w", n.cfg.From, addr, err)
	}
	if err := client.Rcpt(target); err != nil {
		return fmt.Errorf("smtp RCPT TO %q via %s: %w", target, addr, err)
	}

	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA start via %s: %w", addr, err)
	}
	if _, err := io.WriteString(wc, msg.String()); err != nil {
		_ = wc.Close()
		return fmt.Errorf("smtp DATA write via %s: %w", addr, err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("smtp DATA finish via %s: %w", addr, err)
	}

	// Close on the DATA writer already read the final 250. A missing 221
	// cannot undo acceptance and must never cause a duplicate submission.
	if limit := time.Now().Add(time.Second); limit.Before(deadline) {
		deadline = limit
	}
	if conn.SetDeadline(deadline) == nil {
		_ = client.Quit()
	}
	return nil
}
