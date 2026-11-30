package mail_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/imlargo/medusa/mail"
)

// smtpServer is a server that speaks enough SMTP to receive a message, and
// answers RCPT with a reply the test chooses.
type smtpServer struct {
	addr      string
	rcptReply string

	mu       sync.Mutex
	from     string
	rcpts    []string
	data     string
	sessions int
}

func newSMTPServer(t *testing.T, rcptReply string) *smtpServer {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &smtpServer{addr: listener.Addr().String(), rcptReply: rcptReply}

	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { server.serve(conn) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})

	return server
}

func (s *smtpServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	s.mu.Lock()
	s.sessions++
	s.mu.Unlock()

	reader := bufio.NewReader(conn)
	reply := func(line string) { _, _ = fmt.Fprintf(conn, "%s\r\n", line) }

	reply("220 test ESMTP")
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command := strings.ToUpper(strings.TrimSpace(line))

		switch {
		case strings.HasPrefix(command, "EHLO"), strings.HasPrefix(command, "HELO"):
			reply("250 test")
		case strings.HasPrefix(command, "MAIL FROM:"):
			s.mu.Lock()
			s.from = strings.TrimSpace(line[len("MAIL FROM:"):])
			s.mu.Unlock()
			reply("250 ok")
		case strings.HasPrefix(command, "RCPT TO:"):
			s.mu.Lock()
			s.rcpts = append(s.rcpts, strings.TrimSpace(line[len("RCPT TO:"):]))
			s.mu.Unlock()
			reply(s.rcptReply)
		case command == "DATA":
			reply("354 go ahead")
			var data strings.Builder
			for {
				dataLine, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				if dataLine == ".\r\n" {
					break
				}
				data.WriteString(dataLine)
			}
			s.mu.Lock()
			s.data = data.String()
			s.mu.Unlock()
			reply("250 queued")
		case command == "QUIT":
			reply("221 bye")
			return
		default:
			// RSET, NOOP.
			reply("250 ok")
		}
	}
}

func (s *smtpServer) received() (from string, rcpts []string, data string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.from, s.rcpts, s.data
}

func newSender(t *testing.T, server *smtpServer, opts ...mail.Option) *mail.SMTP {
	t.Helper()

	sender, err := mail.NewSMTP("smtp://"+server.addr, append([]mail.Option{mail.WithoutTLS()}, opts...)...)
	if err != nil {
		t.Fatalf("NewSMTP: %v", err)
	}
	return sender
}

func TestSMTPSendsTheMessage(t *testing.T) {
	server := newSMTPServer(t, "250 ok")
	sender := newSender(t, server, mail.WithFrom("Medusa <no-reply@example.com>"))

	err := sender.Send(context.Background(), mail.Message{
		To:      []string{"ada@example.com"},
		Bcc:     []string{"audit@example.com"},
		ReplyTo: "support@example.com",
		Subject: "Welcome",
		Text:    "plain body",
		HTML:    "<p>html body</p>",
		Headers: map[string]string{"X-Campaign": "welcome"},
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	from, rcpts, data := server.received()
	if !strings.Contains(from, "<no-reply@example.com>") {
		t.Errorf("envelope sender = %q, want the default From", from)
	}
	if len(rcpts) != 2 || !strings.Contains(rcpts[0], "ada@example.com") || !strings.Contains(rcpts[1], "audit@example.com") {
		t.Errorf("envelope recipients = %v, want To and Bcc", rcpts)
	}
	for _, want := range []string{
		"Subject: Welcome",
		"To: <ada@example.com>",
		"Reply-To: <support@example.com>",
		"X-Campaign: welcome",
		"multipart/alternative",
		"plain body",
		"<p>html body</p>",
	} {
		if !strings.Contains(data, want) {
			t.Errorf("the message does not contain %q:\n%s", want, data)
		}
	}
	if strings.Contains(data, "audit@example.com") {
		t.Errorf("the Bcc recipient is in the message:\n%s", data)
	}
}

func TestSMTPErrorsSayWhetherARetryHelps(t *testing.T) {
	msg := mail.Message{To: []string{"ada@example.com"}, Subject: "Hi", Text: "body"}

	tests := []struct {
		name      string
		rcptReply string
		permanent bool
	}{
		{"the mailbox does not exist", "550 5.1.1 no such user", true},
		{"the server is busy", "451 4.3.0 try again later", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := newSender(t, newSMTPServer(t, tt.rcptReply), mail.WithFrom("no-reply@example.com"))

			err := sender.Send(context.Background(), msg)
			if err == nil {
				t.Fatal("Send returned no error")
			}
			if got := mail.IsPermanent(err); got != tt.permanent {
				t.Errorf("IsPermanent(%v) = %v, want %v", err, got, tt.permanent)
			}
		})
	}

	t.Run("the server is down", func(t *testing.T) {
		server := newSMTPServer(t, "250 ok")
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		server.addr = listener.Addr().String()
		_ = listener.Close()

		err = newSender(t, server, mail.WithFrom("no-reply@example.com")).Send(context.Background(), msg)
		if err == nil {
			t.Fatal("Send returned no error")
		}
		if mail.IsPermanent(err) {
			t.Errorf("IsPermanent(%v) = true, want a retry", err)
		}
	})
}

func TestAnInvalidMessageIsRefusedBeforeConnecting(t *testing.T) {
	valid := mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Subject: "Hi", Text: "body"}

	tests := []struct {
		name   string
		change func(*mail.Message)
	}{
		{"no recipients", func(m *mail.Message) { m.To = nil }},
		{"no subject", func(m *mail.Message) { m.Subject = " " }},
		{"no body", func(m *mail.Message) { m.Text = "" }},
		{"no sender", func(m *mail.Message) { m.From = "" }},
		{"a sender that is not an address", func(m *mail.Message) { m.From = "nobody" }},
		{"a recipient that is not an address", func(m *mail.Message) { m.To = []string{"nobody"} }},
		{"a reply-to that is not an address", func(m *mail.Message) { m.ReplyTo = "nobody" }},
		{"a header that starts another", func(m *mail.Message) { m.Headers = map[string]string{"X-A": "1\r\nBcc: c@example.com"} }},
		{"a header name with a line break", func(m *mail.Message) { m.Headers = map[string]string{"X-A\r\nBcc": "c@example.com"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newSMTPServer(t, "250 ok")
			msg := valid
			tt.change(&msg)

			err := newSender(t, server).Send(context.Background(), msg)
			if !errors.Is(err, mail.ErrInvalidMessage) {
				t.Fatalf("Send = %v, want ErrInvalidMessage", err)
			}
			if !mail.IsPermanent(err) {
				t.Error("IsPermanent = false, want true")
			}

			server.mu.Lock()
			sessions := server.sessions
			server.mu.Unlock()
			if sessions != 0 {
				t.Errorf("the server was contacted %d times, want 0", sessions)
			}
		})
	}
}

func TestNewSMTPRefusesAURLItCannotUse(t *testing.T) {
	const password = "s3cret-pass"

	tests := []struct {
		name string
		url  string
		opts []mail.Option
	}{
		{"not a URL", "smtp://user:" + password + "@host:587/%zz", nil},
		{"another scheme", "https://user:" + password + "@host", nil},
		{"no host", "smtp://user:" + password + "@", nil},
		{"a port that is not a number", "smtp://user:" + password + "@host:port", nil},
		{"credentials in the clear", "smtp://user:" + password + "@host", []mail.Option{mail.WithoutTLS()}},
		{"smtps in the clear", "smtps://host", []mail.Option{mail.WithoutTLS()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := mail.NewSMTP(tt.url, tt.opts...)
			if err == nil {
				t.Fatal("NewSMTP returned no error")
			}
			if strings.Contains(err.Error(), password) {
				t.Errorf("the error quotes the password: %v", err)
			}
		})
	}

	for _, valid := range []string{"smtp://user:" + password + "@smtp.example.com", "smtps://user:" + password + "@smtp.example.com:465", "smtp://localhost:1025"} {
		if _, err := mail.NewSMTP(valid); err != nil {
			t.Errorf("NewSMTP(%q) = %v, want no error", strings.ReplaceAll(valid, password, "..."), err)
		}
	}
}

func TestSMTPWithoutWithoutTLSRequiresSTARTTLS(t *testing.T) {
	server := newSMTPServer(t, "250 ok")
	sender, err := mail.NewSMTP("smtp://" + server.addr)
	if err != nil {
		t.Fatalf("NewSMTP: %v", err)
	}

	err = sender.Send(context.Background(), mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Subject: "Hi", Text: "body"})
	if err == nil {
		t.Fatal("Send to a server without STARTTLS returned no error")
	}
	if _, _, data := server.received(); data != "" {
		t.Errorf("the message was sent in the clear:\n%s", data)
	}
}

func TestLogWritesTheMessageAndSendsNothing(t *testing.T) {
	var out bytes.Buffer
	sender := mail.NewLog(slog.New(slog.NewJSONHandler(&out, nil)), mail.WithFrom("no-reply@example.com"))

	err := sender.Send(context.Background(), mail.Message{To: []string{"ada@example.com"}, Subject: "Welcome", Text: "follow https://example.com/verify"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	var line struct {
		From    string   `json:"from"`
		To      []string `json:"to"`
		Subject string   `json:"subject"`
		Body    string   `json:"body"`
	}
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatalf("the log line is not JSON: %v\n%s", err, out.String())
	}
	if line.From != "no-reply@example.com" || len(line.To) != 1 || line.To[0] != "ada@example.com" || line.Subject != "Welcome" || !strings.Contains(line.Body, "/verify") {
		t.Errorf("log line = %+v", line)
	}

	if err := sender.Send(context.Background(), mail.Message{Subject: "Welcome", Text: "body"}); !errors.Is(err, mail.ErrInvalidMessage) {
		t.Errorf("Send without recipients = %v, want ErrInvalidMessage", err)
	}
}

func TestMessageIsAJobPayload(t *testing.T) {
	msg := mail.Message{
		From: "a@example.com", To: []string{"b@example.com"}, Cc: []string{"c@example.com"},
		ReplyTo: "d@example.com", Subject: "Hi", Text: "text", HTML: "<p>html</p>",
		Headers: map[string]string{"List-Unsubscribe": "<https://example.com/u>"},
	}

	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var back mail.Message
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if fmt.Sprintf("%+v", back) != fmt.Sprintf("%+v", msg) {
		t.Errorf("after a round trip:\n got %+v\nwant %+v", back, msg)
	}
}
