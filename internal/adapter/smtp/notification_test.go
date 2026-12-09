package smtp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/mail"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	mailadapter "github.com/alkem-io/server-go/internal/adapter/smtp"
	"github.com/alkem-io/server-go/internal/app"
)

func TestSendRequiresSMTPAcknowledgement(t *testing.T) {
	const key = "event-purpose-recipient"
	const message = "Subject: Notification\r\n\r\nNew activity\r\n"
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(key))
	payload, err := json.Marshal([]byte(message))
	require.NoError(t, err)
	for _, tc := range []struct {
		name       string
		response   string
		refusal    string
		reportCode int
	}{
		{name: "accepted", response: "250 queued"},
		{name: "message refused", response: "451 try later", reportCode: 451},
		{name: "server unavailable", refusal: "greeting", response: "421 unavailable", reportCode: 421},
		{name: "STARTTLS refused", refusal: "STARTTLS", response: "454 TLS unavailable", reportCode: 454},
		{name: "credentials refused", refusal: "AUTH", response: "535 authentication rejected", reportCode: 535},
		{name: "sender refused", refusal: "MAIL", response: "550 sender unknown", reportCode: 550},
		{name: "recipient refused", refusal: "RCPT", response: "450 mailbox busy", reportCode: 450},
		{name: "DATA refused", refusal: "DATA", response: "554 transaction refused", reportCode: 554},
		{name: "lost acknowledgement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, listener.Close()) })
			result := make(chan error, 1)
			go func() { result <- receiveMail(listener, id, tc.refusal, tc.response) }()

			sender := mailadapter.Sender{Address: listener.Addr().String(), From: "notifications@example.test"}
			if tc.refusal == "AUTH" {
				sender.Username, sender.Password = "fixture", "fixture-password"
			}
			err = sender.Send(ctx, "recipient@example.test", key, nil, payload)
			select {
			case serverError := <-result:
				require.NoError(t, serverError)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			switch tc.name {
			case "accepted":
				require.NoError(t, err)
			case "lost acknowledgement":
				require.ErrorIs(t, err, app.ErrNotificationSendUnknown)
			default:
				var refusal *textproto.Error
				require.ErrorAs(t, err, &refusal)
				require.Equal(t, tc.reportCode, refusal.Code)
				require.NotErrorIs(t, err, app.ErrNotificationSendUnknown)
			}
		})
	}
}

func TestSendTreatsUnavailableSMTPAsBeforeAcceptance(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	sender := mailadapter.Sender{Address: address, From: "notifications@example.test"}

	err = sender.Send(t.Context(), "recipient@example.test", "unsent", nil, nil)
	require.ErrorContains(t, err, "connect to SMTP")
	require.NotErrorIs(t, err, app.ErrNotificationSendUnknown)
}

func receiveMail(listener net.Listener, messageID uuid.UUID, refusal, response string) error {
	connection, err := listener.Accept()
	if err != nil {
		return err
	}
	wire := textproto.NewConn(connection)
	defer func() { _ = wire.Close() }()
	if refusal == "greeting" {
		return wire.PrintfLine("%s", response)
	}
	if err := wire.PrintfLine("220 smtp.example.test"); err != nil {
		return err
	}
	hello := "250 smtp.example.test"
	if refusal == "STARTTLS" {
		hello = "250-smtp.example.test\r\n250 STARTTLS"
	}
	if refusal == "AUTH" {
		hello = "250-smtp.example.test\r\n250 AUTH PLAIN"
	}
	for _, step := range []struct{ command, reply string }{
		{"EHLO localhost", hello},
		{"MAIL FROM:<notifications@example.test>", "250 accepted sender"},
		{"RCPT TO:<recipient@example.test>", "250 accepted recipient"},
		{"DATA", "354 end with dot"},
	} {
		line, err := wire.ReadLine()
		if err != nil {
			return err
		}
		if refusal != "" && strings.HasPrefix(line, refusal) {
			return wire.PrintfLine("%s", response)
		}
		if line != step.command {
			return fmt.Errorf("SMTP command %q, want %q", line, step.command)
		}
		if err := wire.PrintfLine("%s", step.reply); err != nil {
			return err
		}
	}
	payload, err := wire.ReadDotBytes()
	if err != nil {
		return err
	}
	if err := checkSMTPPayload(payload, messageID); err != nil {
		return err
	}
	if response != "" {
		return wire.PrintfLine("%s", response)
	}
	return nil
}

func checkSMTPPayload(payload []byte, messageID uuid.UUID) error {
	message, err := mail.ReadMessage(bytes.NewReader(payload))
	if err != nil {
		return err
	}
	rendered, err := io.ReadAll(message.Body)
	if err != nil {
		return err
	}
	_, err = message.Header.Date()
	if err != nil || message.Header.Get("Message-ID") != fmt.Sprintf("<%s@notification.invalid>", messageID) ||
		message.Header.Get("From") != "<notifications@example.test>" ||
		message.Header.Get("To") != "<recipient@example.test>" ||
		message.Header.Get("Subject") != "Notification" || string(rendered) != "New activity\n" {
		return fmt.Errorf("SMTP message headers or body differ")
	}
	return nil
}
