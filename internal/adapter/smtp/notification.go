package smtp

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

type Sender struct {
	Address  string
	From     string
	Username string
	Password string
}

func (s Sender) Send(ctx context.Context, recipient, deliveryKey string, _, payload json.RawMessage) error {
	host, _, _ := net.SplitHostPort(s.Address)
	security := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.Address)
	if err != nil {
		return fmt.Errorf("connect to SMTP: %w", err)
	}
	defer func() { _ = connection.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()

	client, err := smtp.NewClient(connection, host)
	if err != nil {
		return fmt.Errorf("SMTP greeting: %w", err)
	}
	if supported, _ := client.Extension("STARTTLS"); supported {
		if err := client.StartTLS(security); err != nil {
			return fmt.Errorf("SMTP STARTTLS: %w", err)
		}
	}
	if s.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", s.Username, s.Password, host)); err != nil {
			return fmt.Errorf("SMTP authentication: %w", err)
		}
	}
	if err := client.Mail(s.From); err != nil {
		return fmt.Errorf("SMTP sender: %w", err)
	}
	if err := client.Rcpt(recipient); err != nil {
		return fmt.Errorf("SMTP recipient: %w", err)
	}
	body, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA: %w", err)
	}
	messageID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(deliveryKey))
	header := fmt.Appendf(nil, "Message-ID: <%s@notification.invalid>\r\nDate: %s\r\nFrom: %s\r\nTo: %s\r\n",
		messageID, time.Now().UTC().Format(time.RFC1123Z), (&mail.Address{Address: s.From}).String(),
		(&mail.Address{Address: recipient}).String())
	var message []byte
	_ = json.Unmarshal(payload, &message)
	if _, err := body.Write(append(header, message...)); err != nil {
		return fmt.Errorf("write SMTP message: %w", err)
	}
	if err := body.Close(); err != nil {
		var rejected *textproto.Error
		if errors.As(err, &rejected) {
			return fmt.Errorf("SMTP message rejected: %w", err)
		}
		return fmt.Errorf("SMTP message acknowledgement: %w: %w", app.ErrNotificationSendUnknown, err)
	}
	return nil
}
