# Changelog

All notable changes to `github.com/imlargo/medusa/mail`. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while it is `v0`, a minor version may break the API.

## [Unreleased]

## [0.3.0] - 2026-12-03

### Added

- Templates. `Template[T]{Name, Sample}` declares a message and the type of its data, and `Render(set, data)` returns a `Message` with its subject, text and HTML. `LoadTemplates(fsys, declared, opts...)` reads them from an `fs.FS`: `name.txt` defines the subject (`{{define "subject"}}`) and holds the text body, `name.html` is optional and holds the HTML body, `layout.txt` and `layout.html` wrap every body, and a file that starts with `_` is a piece any template can use. HTML is `html/template`, text and the subject are `text/template`. Loading renders every template with its sample and returns an error for a file that does not parse, a field or a key the sample does not have, a message with no text or no subject, a subject that is empty or has a line break, and a file no declaration names. Also refused: an empty body, a link `html/template` will not write (a scheme other than http, https and mailto), and a partial named `_layout`, `_content` or `_subject`. `Declaration` is a `Template` of any type, and `WithFuncs`, a `TemplateOption`, adds functions to every template.
- `Templates.Preview()`: an `http.Handler` for development that lists the templates and shows each one rendered with its sample, the HTML in a sandboxed frame.

## [0.2.0] - 2026-12-03

### Added

- `mailtest.Sender`: a `Sender` for tests whose zero value keeps every message. `Sent()` returns them, narrowed with `To(address)` (To, Cc or Bcc, ignoring display name and case) and `Subject(subject)`. It refuses what a real sender refuses, with `ErrInvalidMessage`, and `FailWith(err)` makes every send fail.

## [0.1.0] - 2026-11-30

### Added

- `Message`: one email as plain data (recipients, subject, a text body, an HTML body or both, extra headers). It marshals to JSON, so it is a job's payload as it is.
- `Sender`, the interface code sends through, and `Message.Validate`.
- `NewSMTP` sends through an SMTP server given as a URL (`smtp://` with STARTTLS required, `smtps://` with TLS from the start). `WithFrom` sets the default sender, `WithTimeout` the time limit, and `WithoutTLS` allows a local mail catcher, never together with credentials.
- `NewLog` sends nothing and writes each message to the log, for development.
- `IsPermanent` says whether a retry can help: false for a timeout or an SMTP 4xx reply, true for an invalid message or a 5xx reply.

[Unreleased]: https://github.com/imlargo/medusa/compare/mail/v0.3.0...HEAD
[0.3.0]: https://github.com/imlargo/medusa/releases/tag/mail/v0.3.0
[0.2.0]: https://github.com/imlargo/medusa/releases/tag/mail/v0.2.0
[0.1.0]: https://github.com/imlargo/medusa/releases/tag/mail/v0.1.0
