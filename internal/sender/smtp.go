package sender

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/appraisal-crm/notification-service/internal/domain"
)

type SMTPSender struct {
	host     string
	port     int
	user     string
	password string
	from     string
	enabled  bool
}

func NewSMTPSender(host string, port int, user, password, from string, enabled bool) *SMTPSender {
	return &SMTPSender{
		host:     host,
		port:     port,
		user:     user,
		password: password,
		from:     from,
		enabled:  enabled,
	}
}

func (s *SMTPSender) Send(ctx context.Context, n *domain.Notification) error {
	if !s.enabled {
		slog.InfoContext(ctx, "SMTP is disabled — skipping email delivery",
			"notification_id", n.ID,
			"recipient", n.RecipientAddress,
			"event_type", n.EventType,
		)
		return nil
	}

	if n.RecipientAddress == nil || strings.TrimSpace(*n.RecipientAddress) == "" {
		return errors.New("recipient address is empty")
	}
	to := strings.TrimSpace(*n.RecipientAddress)

	subject := "Уведомление"
	if n.Subject != nil && *n.Subject != "" {
		subject = *n.Subject
	}

	encodedSubject := mime.BEncoding.Encode("UTF-8", subject)

	headers := make(map[string]string)
	headers["From"] = s.from
	headers["To"] = to
	headers["Subject"] = encodedSubject
	headers["MIME-Version"] = "1.0"
	headers["Content-Type"] = "text/html; charset=UTF-8"
	headers["Date"] = time.Now().UTC().Format(time.RFC1123Z)

	var msg strings.Builder
	for k, v := range headers {
		msg.WriteString(fmt.Sprintf("%s: %s\r\n", k, v))
	}
	msg.WriteString("\r\n")
	msg.WriteString(n.Body)

	addr := net.JoinHostPort(s.host, strconv.Itoa(s.port))

	slog.InfoContext(ctx, "sending email via SMTP",
		"to", to,
		"subject", subject,
		"smtp_addr", addr,
	)

	return s.send(ctx, addr, to, []byte(msg.String()))
}

func (s *SMTPSender) send(ctx context.Context, addr, to string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	dialer := &net.Dialer{}
	tlsConfig := &tls.Config{ServerName: s.host, MinVersion: tls.VersionTLS12}

	var conn net.Conn
	var err error
	if s.port == 465 {
		secureDialer := tls.Dialer{NetDialer: dialer, Config: tlsConfig}
		conn, err = secureDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp connection failed: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	client, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return fmt.Errorf("smtp client creation failed: %w", err)
	}
	defer client.Close()
	if s.port != 465 {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsConfig); err != nil {
				return fmt.Errorf("smtp STARTTLS failed: %w", err)
			}
		}
	}

	if s.user != "" && s.password != "" {
		auth := smtp.PlainAuth("", s.user, s.password, s.host)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth failed: %w", err)
		}
	}

	if err := client.Mail(s.from); err != nil {
		return fmt.Errorf("mail from command failed: %w", err)
	}

	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("rcpt to command failed: %w", err)
	}

	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("data command failed: %w", err)
	}

	if _, err := w.Write(body); err != nil {
		return fmt.Errorf("write body failed: %w", err)
	}

	if err := w.Close(); err != nil {
		return fmt.Errorf("close writer failed: %w", err)
	}

	return client.Quit()
}

// Compile-time check that SMTPSender implements Sender
var _ Sender = (*SMTPSender)(nil)
