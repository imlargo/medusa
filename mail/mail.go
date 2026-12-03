// Package mail sends email: a Message, a Sender to send it through, an SMTP
// sender for production and one that logs for development.
//
// Send from a job, never from a request: an SMTP server takes seconds to
// answer and fails for reasons a retry fixes. A Message is plain data, so it
// is the job's payload as it is:
//
//	var KindSendMail = queue.Kind[mail.Message]{Name: "mail.send"}
//
//	// where the cause is written, in its transaction
//	KindSendMail.EnqueueTx(ctx, jobs, tx, mail.Message{To: []string{u.Email}, Subject: "Welcome", Text: body})
//
//	// in the worker
//	KindSendMail.Register(worker, func(ctx context.Context, msg mail.Message) error {
//	    err := sender.Send(ctx, msg)
//	    if mail.IsPermanent(err) {
//	        return queue.Permanent(err)
//	    }
//	    return err
//	})
//
// A job can run twice, so a message can be sent twice: when the server accepts
// it and the worker dies before the job is recorded as done.
//
// What a message says can be a template: see [Template] and [LoadTemplates].
//
// In tests, package mailtest is a Sender that keeps the messages.
package mail

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	gomail "github.com/wneessen/go-mail"
)

// ErrInvalidMessage: the message cannot be sent as it is, by any sender. The
// wrapped text says what is missing or malformed.
var ErrInvalidMessage = errors.New("mail: invalid message")

// Message is one email. It is plain data and marshals to JSON, so it can be
// the payload of a job.
type Message struct {
	// From is the sender, as "ada@example.com" or "Ada <ada@example.com>".
	// Empty means the Sender's default (WithFrom).
	From string `json:"from,omitempty"`

	// To, Cc and Bcc are the recipients. At least one, in any of the three.
	To  []string `json:"to,omitempty"`
	Cc  []string `json:"cc,omitempty"`
	Bcc []string `json:"bcc,omitempty"`

	// ReplyTo is where a reply goes, when it is not From.
	ReplyTo string `json:"reply_to,omitempty"`

	Subject string `json:"subject"`

	// Text and HTML are the body. At least one; with both, the message
	// carries the two and the reader's client picks.
	Text string `json:"text,omitempty"`
	HTML string `json:"html,omitempty"`

	// Headers are extra headers, such as List-Unsubscribe.
	Headers map[string]string `json:"headers,omitempty"`
}

// Validate reports what keeps the message from being sent, as an
// ErrInvalidMessage. It does not check that From is set: a Sender may have a
// default.
func (m Message) Validate() error {
	if len(m.To)+len(m.Cc)+len(m.Bcc) == 0 {
		return fmt.Errorf("%w: no recipients", ErrInvalidMessage)
	}
	if strings.TrimSpace(m.Subject) == "" {
		return fmt.Errorf("%w: no subject", ErrInvalidMessage)
	}
	if m.Text == "" && m.HTML == "" {
		return fmt.Errorf("%w: no body", ErrInvalidMessage)
	}
	for name, value := range m.Headers {
		// A line break in a header starts another header, or the body.
		if name == "" || strings.ContainsAny(name, "\r\n: ") || strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("%w: header %q is malformed", ErrInvalidMessage, name)
		}
	}
	return nil
}

// Sender sends a message. Implementations are safe for concurrent use.
type Sender interface {
	Send(ctx context.Context, msg Message) error
}

// IsPermanent reports whether sending the same message again would fail the
// same way: the message is invalid, or the server refused it for good (an SMTP
// 5xx reply, such as a mailbox that does not exist). Everything else, from a
// timeout to a 4xx reply, is worth a retry.
func IsPermanent(err error) bool {
	if errors.Is(err, ErrInvalidMessage) {
		return true
	}
	var sendErr *gomail.SendError
	return errors.As(err, &sendErr) && sendErr.ErrorCode() >= 500
}

// SMTP defaults.
const (
	// DefaultTimeout bounds connecting to the server and each step of the
	// conversation with it.
	DefaultTimeout = 15 * time.Second

	schemeSMTP  = "smtp"
	schemeSMTPS = "smtps"

	portSubmission = 587
	portSMTPS      = 465
)

type smtpConfig struct {
	from       string
	timeout    time.Duration
	withoutTLS bool
}

// Option configures NewSMTP.
type Option func(*smtpConfig)

// WithFrom sets the sender of every message that names none.
func WithFrom(address string) Option {
	return func(c *smtpConfig) { c.from = address }
}

// WithTimeout replaces DefaultTimeout.
func WithTimeout(d time.Duration) Option {
	return func(c *smtpConfig) { c.timeout = d }
}

// WithoutTLS sends in the clear, for a mail catcher on the developer's own
// machine (Mailpit, MailHog). NewSMTP refuses it together with credentials.
func WithoutTLS() Option {
	return func(c *smtpConfig) { c.withoutTLS = true }
}

// SMTP sends through an SMTP server. Each Send opens a connection and closes
// it.
type SMTP struct {
	client *gomail.Client
	from   string
}

// NewSMTP builds a sender from the URL of a server:
//
//	smtp://user:password@smtp.example.com:587    STARTTLS, required
//	smtps://user:password@smtp.example.com:465   TLS from the first byte
//
// The port defaults to 587 and 465. Without a user it does not authenticate.
// The connection is always encrypted and the certificate verified, unless
// WithoutTLS says otherwise. It does not connect: a server that is down fails
// the first Send, not the start of the process.
func NewSMTP(rawURL string, opts ...Option) (*SMTP, error) {
	cfg := smtpConfig{timeout: DefaultTimeout}
	for _, opt := range opts {
		opt(&cfg)
	}

	// The URL carries the password: no error here may quote it.
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("mail: the SMTP URL is not a valid URL")
	}
	if parsed.Scheme != schemeSMTP && parsed.Scheme != schemeSMTPS {
		return nil, errors.New("mail: the SMTP URL must start with smtp:// or smtps://")
	}
	host := parsed.Hostname()
	if host == "" {
		return nil, errors.New("mail: the SMTP URL has no host")
	}

	port := portSubmission
	if parsed.Scheme == schemeSMTPS {
		port = portSMTPS
	}
	if raw := parsed.Port(); raw != "" {
		if port, err = strconv.Atoi(raw); err != nil {
			return nil, errors.New("mail: the port of the SMTP URL is not a number")
		}
	}

	username := parsed.User.Username()
	password, _ := parsed.User.Password()
	if cfg.withoutTLS && (username != "" || parsed.Scheme == schemeSMTPS) {
		return nil, errors.New("mail: WithoutTLS cannot be used with credentials or with smtps://")
	}

	clientOpts := []gomail.Option{
		gomail.WithPort(port),
		gomail.WithTimeout(cfg.timeout),
	}
	switch {
	case cfg.withoutTLS:
		clientOpts = append(clientOpts, gomail.WithTLSPolicy(gomail.NoTLS))
	case parsed.Scheme == schemeSMTPS:
		clientOpts = append(clientOpts, gomail.WithSSL())
	default:
		clientOpts = append(clientOpts, gomail.WithTLSPolicy(gomail.TLSMandatory))
	}
	if username != "" {
		clientOpts = append(clientOpts,
			gomail.WithSMTPAuth(gomail.SMTPAuthAutoDiscover),
			gomail.WithUsername(username),
			gomail.WithPassword(password),
		)
	}

	client, err := gomail.NewClient(host, clientOpts...)
	if err != nil {
		return nil, fmt.Errorf("mail: configure the SMTP client: %w", err)
	}

	return &SMTP{client: client, from: cfg.from}, nil
}

// Send delivers the message to the server. An error says whether a retry can
// help through IsPermanent. When the server refuses one recipient, the message
// goes to none of them.
func (s *SMTP) Send(ctx context.Context, msg Message) error {
	built, err := build(msg, s.from)
	if err != nil {
		return err
	}
	if err := s.client.DialAndSendWithContext(ctx, built); err != nil {
		return fmt.Errorf("mail: send through SMTP: %w", err)
	}
	return nil
}

// build turns a Message into the library's, with the sender's default From.
// Every address is parsed here, so a malformed one is an ErrInvalidMessage and
// not a failed conversation with the server.
func build(msg Message, defaultFrom string) (*gomail.Msg, error) {
	if err := msg.Validate(); err != nil {
		return nil, err
	}

	from := msg.From
	if from == "" {
		from = defaultFrom
	}
	if from == "" {
		return nil, fmt.Errorf("%w: no sender", ErrInvalidMessage)
	}

	out := gomail.NewMsg()
	if err := out.From(from); err != nil {
		return nil, fmt.Errorf("%w: the sender is not an address", ErrInvalidMessage)
	}
	if err := out.To(msg.To...); err != nil {
		return nil, fmt.Errorf("%w: a To recipient is not an address", ErrInvalidMessage)
	}
	if err := out.Cc(msg.Cc...); err != nil {
		return nil, fmt.Errorf("%w: a Cc recipient is not an address", ErrInvalidMessage)
	}
	if err := out.Bcc(msg.Bcc...); err != nil {
		return nil, fmt.Errorf("%w: a Bcc recipient is not an address", ErrInvalidMessage)
	}
	if msg.ReplyTo != "" {
		if err := out.ReplyTo(msg.ReplyTo); err != nil {
			return nil, fmt.Errorf("%w: the reply-to is not an address", ErrInvalidMessage)
		}
	}

	out.Subject(msg.Subject)
	for name, value := range msg.Headers {
		out.SetGenHeader(gomail.Header(name), value)
	}

	switch {
	case msg.Text != "" && msg.HTML != "":
		out.SetBodyString(gomail.TypeTextPlain, msg.Text)
		out.AddAlternativeString(gomail.TypeTextHTML, msg.HTML)
	case msg.HTML != "":
		out.SetBodyString(gomail.TypeTextHTML, msg.HTML)
	default:
		out.SetBodyString(gomail.TypeTextPlain, msg.Text)
	}

	return out, nil
}

// Log is a Sender that sends nothing and writes each message to the log,
// body included, so a link in it can be followed. It is for development:
// production mail holds addresses and tokens that do not belong in a log.
type Log struct {
	logger *slog.Logger
	from   string
}

// NewLog builds a Log sender. It takes WithFrom; the other options are
// SMTP's and do nothing here.
func NewLog(logger *slog.Logger, opts ...Option) *Log {
	var cfg smtpConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	return &Log{logger: logger, from: cfg.from}
}

// Send validates the message the way SMTP does, then logs it.
func (l *Log) Send(ctx context.Context, msg Message) error {
	if _, err := build(msg, l.from); err != nil {
		return err
	}

	from := msg.From
	if from == "" {
		from = l.from
	}
	body := msg.Text
	if body == "" {
		body = msg.HTML
	}
	l.logger.InfoContext(ctx, "mail not sent: logged instead",
		slog.String("from", from),
		slog.Any("to", msg.To),
		slog.Any("cc", msg.Cc),
		slog.Any("bcc", msg.Bcc),
		slog.String("subject", msg.Subject),
		slog.String("body", body),
	)
	return nil
}
