package mail_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"text/template"

	"github.com/imlargo/medusa/mail"
)

type welcomeData struct {
	Name     string
	LoginURL string
}

var welcome = mail.Template[welcomeData]{
	Name:   "welcome",
	Sample: welcomeData{Name: "Ada", LoginURL: "https://app.example.test/login"},
}

// files builds a template directory from file names and their sources.
func files(sources map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{}
	for name, source := range sources {
		fsys[name] = &fstest.MapFile{Data: []byte(source)}
	}
	return fsys
}

func load(t *testing.T, sources map[string]string, declared ...mail.Declaration) *mail.Templates {
	t.Helper()
	templates, err := mail.LoadTemplates(files(sources), declared)
	if err != nil {
		t.Fatalf("LoadTemplates() = %v", err)
	}
	return templates
}

func TestATemplateRendersAMessageInBothForms(t *testing.T) {
	t.Parallel()
	templates := load(t, map[string]string{
		"layout.txt":   "{{template \"content\" .}}\n\n-- \nThe Example team",
		"layout.html":  "<html><body>{{template \"content\" .}}<footer>The Example team</footer></body></html>",
		"welcome.txt":  "{{define \"subject\"}}Welcome, {{.Name}}{{end}}\nHello {{.Name}}. Sign in at {{.LoginURL}}",
		"welcome.html": "<p>Hello {{.Name}}. <a href=\"{{.LoginURL}}\">Sign in</a></p>",
	}, welcome)

	msg, err := welcome.Render(templates, welcomeData{Name: "Grace & Co <b>", LoginURL: "https://app.example.test/login?next=/a&b"})
	if err != nil {
		t.Fatalf("Render() = %v", err)
	}

	// The subject and the text are text: nothing is escaped.
	if want := "Welcome, Grace & Co <b>"; msg.Subject != want {
		t.Errorf("Subject = %q, want %q", msg.Subject, want)
	}
	if want := "Hello Grace & Co <b>. Sign in at https://app.example.test/login?next=/a&b\n\n-- \nThe Example team\n"; msg.Text != want {
		t.Errorf("Text = %q, want %q", msg.Text, want)
	}
	// The HTML is escaped for where each value lands.
	for _, want := range []string{
		"<html><body><p>Hello Grace &amp; Co &lt;b&gt;.",
		`<a href="https://app.example.test/login?next=/a&amp;b">Sign in</a>`,
		"<footer>The Example team</footer></body></html>\n",
	} {
		if !strings.Contains(msg.HTML, want) {
			t.Errorf("HTML = %q, want it to contain %q", msg.HTML, want)
		}
	}

	// The rest of the message is the caller's, and it is a valid one once
	// it has a recipient.
	msg.To = []string{"grace@example.test"}
	if err := msg.Validate(); err != nil {
		t.Errorf("the rendered message is not valid: %v", err)
	}
}

func TestATemplateNeedsNoLayoutAndNoHTML(t *testing.T) {
	t.Parallel()
	templates := load(t, map[string]string{
		"welcome.txt": "{{define \"subject\"}}Welcome{{end}}\nHello {{.Name}}.\n",
	}, welcome)

	msg, err := welcome.Render(templates, welcome.Sample)
	if err != nil {
		t.Fatalf("Render() = %v", err)
	}
	if msg.Subject != "Welcome" || msg.Text != "Hello Ada.\n" || msg.HTML != "" {
		t.Errorf("Render() = %+v, want the subject, the text and no HTML", msg)
	}
}

func TestTemplatesSharePartialsAndFunctions(t *testing.T) {
	t.Parallel()
	templates, err := mail.LoadTemplates(files(map[string]string{
		"_button.html": `<a class="button" href="{{.LoginURL}}">{{product}}</a>`,
		"_footer.txt":  "Sent by {{product}}",
		"welcome.txt":  "{{define \"subject\"}}Welcome to {{product}}{{end}}\nHello.\n{{template \"footer\" .}}",
		"welcome.html": `<p>Hello.</p>{{template "button" .}}`,
	}), []mail.Declaration{welcome}, mail.WithFuncs(template.FuncMap{"product": func() string { return "Example <App>" }}))
	if err != nil {
		t.Fatalf("LoadTemplates() = %v", err)
	}

	msg, err := welcome.Render(templates, welcome.Sample)
	if err != nil {
		t.Fatalf("Render() = %v", err)
	}
	if want := "Welcome to Example <App>"; msg.Subject != want {
		t.Errorf("Subject = %q, want %q", msg.Subject, want)
	}
	if want := "Hello.\nSent by Example <App>\n"; msg.Text != want {
		t.Errorf("Text = %q, want %q", msg.Text, want)
	}
	if want := `<p>Hello.</p><a class="button" href="https://app.example.test/login">Example &lt;App&gt;</a>` + "\n"; msg.HTML != want {
		t.Errorf("HTML = %q, want %q", msg.HTML, want)
	}
}

// Everything that can be wrong with a template is found when it is loaded,
// which one test of the application does.
func TestLoadTemplatesRefusesWhatWouldFailWhenAMessageIsSent(t *testing.T) {
	t.Parallel()

	subject := "{{define \"subject\"}}Welcome{{end}}\n"
	byKey := mail.Template[map[string]string]{Name: "welcome", Sample: map[string]string{"Name": "Ada"}}

	tests := map[string]struct {
		files    map[string]string
		declared []mail.Declaration
		want     string
	}{
		"a template that does not parse": {
			files: map[string]string{"welcome.txt": subject + "Hello {{.Name"},
			want:  "parse welcome.txt",
		},
		"an HTML template that does not parse": {
			files: map[string]string{"welcome.txt": subject + "Hello", "welcome.html": "<p>{{if}}</p>"},
			want:  "parse welcome.html",
		},
		"a layout that does not parse": {
			files: map[string]string{"welcome.txt": subject + "Hello", "layout.txt": "{{template}}"},
			want:  "parse layout.txt",
		},
		"a message with no text": {
			files: map[string]string{"welcome.html": "<p>Hello</p>"},
			want:  "no welcome.txt file",
		},
		"a message with no subject": {
			files: map[string]string{"welcome.txt": "Hello"},
			want:  "defines no subject",
		},
		"a field the data does not have": {
			files: map[string]string{"welcome.txt": subject + "Hello {{.FirstName}}"},
			want:  "FirstName",
		},
		"a field the data does not have, in the HTML": {
			files: map[string]string{"welcome.txt": subject + "Hello", "welcome.html": "<p>{{.FirstName}}</p>"},
			want:  "FirstName",
		},
		"a key the data does not have": {
			files:    map[string]string{"welcome.txt": subject + "Hello {{.FirstName}}"},
			declared: []mail.Declaration{byKey},
			want:     "FirstName",
		},
		"a layout that names a template nobody defines": {
			files: map[string]string{"welcome.txt": subject + "Hello", "layout.txt": "{{template \"body\" .}}"},
			want:  "body",
		},
		"an empty subject": {
			files: map[string]string{"welcome.txt": "{{define \"subject\"}} {{end}}Hello"},
			want:  "subject of \"welcome\" is empty",
		},
		"a subject of two lines": {
			files: map[string]string{"welcome.txt": "{{define \"subject\"}}Welcome\nBcc: eve@example.test{{end}}Hello"},
			want:  "more than one line",
		},
		"an empty body": {
			files: map[string]string{"welcome.txt": subject},
			want:  "text of \"welcome\" is empty",
		},
		"an empty body inside a layout": {
			files: map[string]string{"welcome.txt": subject, "layout.txt": "{{template \"content\" .}}\n-- \nThe team"},
			want:  "text of \"welcome\" is empty",
		},
		"an empty HTML body inside a layout": {
			files: map[string]string{"welcome.txt": subject + "Hello", "welcome.html": " \n", "layout.html": "<body>{{template \"content\" .}}</body>"},
			want:  "HTML of \"welcome\" is empty",
		},
		"a link html/template refuses": {
			files: map[string]string{"welcome.txt": subject + "Hello", "welcome.html": "<a href=\"{{.LoginURL}}\">Sign in</a>"},
			declared: []mail.Declaration{mail.Template[welcomeData]{
				Name: "welcome", Sample: welcomeData{Name: "Ada", LoginURL: "myapp://login"},
			}},
			want: "html/template refused",
		},
		"a partial named like the layout": {
			files: map[string]string{"welcome.txt": subject + "Hello", "_layout.txt": "x"},
			want:  "_layout.txt takes a name the templates use themselves",
		},
		"a partial named like the message": {
			files: map[string]string{"welcome.txt": subject + "Hello", "_content.html": "x"},
			want:  "_content.html takes a name",
		},
		"a partial named like the subject": {
			files: map[string]string{"welcome.txt": subject + "Hello", "_subject.txt": "x"},
			want:  "_subject.txt takes a name",
		},
		"a file no declaration names": {
			files: map[string]string{"welcome.txt": subject + "Hello", "welcom.html": "<p>Hello</p>"},
			want:  "welcom.html belongs to no declared template",
		},
		"a template declared twice": {
			files:    map[string]string{"welcome.txt": subject + "Hello"},
			declared: []mail.Declaration{welcome, welcome},
			want:     "declared twice",
		},
		"a template named like the layout": {
			files:    map[string]string{"layout.txt": subject + "Hello"},
			declared: []mail.Declaration{mail.Template[struct{}]{Name: "layout"}},
			want:     "not a name a template can have",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			declared := tt.declared
			if declared == nil {
				declared = []mail.Declaration{welcome}
			}
			_, err := mail.LoadTemplates(files(tt.files), declared)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("LoadTemplates() = %v, want an error about %q", err, tt.want)
			}
		})
	}
}

// Data can make a subject two lines when the template alone does not. That
// is found when the message is rendered, before anything is sent.
func TestRenderRefusesASubjectThatDataMadeTwoLines(t *testing.T) {
	t.Parallel()
	templates := load(t, map[string]string{
		"welcome.txt": "{{define \"subject\"}}Welcome, {{.Name}}{{end}}\nHello.",
	}, welcome)

	_, err := welcome.Render(templates, welcomeData{Name: "Ada\r\nBcc: eve@example.test"})
	if err == nil || !strings.Contains(err.Error(), "more than one line") {
		t.Errorf("Render() = %v, want the subject refused", err)
	}
}

func TestFunctionsGivenTwiceAreAllAvailable(t *testing.T) {
	t.Parallel()
	templates, err := mail.LoadTemplates(files(map[string]string{
		"welcome.txt": "{{define \"subject\"}}{{product}}{{end}}\n{{greeting}}, {{.Name}}.",
	}), []mail.Declaration{welcome},
		mail.WithFuncs(template.FuncMap{"product": func() string { return "Example" }}),
		mail.WithFuncs(template.FuncMap{"greeting": func() string { return "Hello" }}),
	)
	if err != nil {
		t.Fatalf("LoadTemplates() = %v", err)
	}
	msg, err := welcome.Render(templates, welcome.Sample)
	if err != nil {
		t.Fatalf("Render() = %v", err)
	}
	if msg.Subject != "Example" || msg.Text != "Hello, Ada.\n" {
		t.Errorf("Render() = %+v, want the functions of both options", msg)
	}
}

// A handler built before the templates were loaded returns an error, and
// the job that called it fails instead of taking the worker down.
func TestRenderWithNoTemplatesIsAnError(t *testing.T) {
	t.Parallel()
	if _, err := welcome.Render(nil, welcome.Sample); err == nil {
		t.Error("Render(nil, ...) = nil error, want one")
	}
}

func TestRenderRefusesATemplateThatWasNotLoaded(t *testing.T) {
	t.Parallel()
	templates := load(t, map[string]string{
		"welcome.txt": "{{define \"subject\"}}Welcome{{end}}\nHello.",
	}, welcome)

	reset := mail.Template[struct{}]{Name: "reset"}
	if _, err := reset.Render(templates, struct{}{}); err == nil || !strings.Contains(err.Error(), `"reset"`) {
		t.Errorf("Render() of a template that was not loaded = %v, want an error that names it", err)
	}
}

func TestPreviewListsTheTemplatesAndShowsEachWithItsSample(t *testing.T) {
	t.Parallel()
	reset := mail.Template[struct{ Link string }]{Name: "reset", Sample: struct{ Link string }{Link: "https://app.example.test/reset"}}
	templates := load(t, map[string]string{
		"welcome.txt":  "{{define \"subject\"}}Welcome, {{.Name}}{{end}}\nHello {{.Name}}.",
		"welcome.html": `<p>Hello <b>{{.Name}}</b>.</p><script>alert(1)</script>`,
		"reset.txt":    "{{define \"subject\"}}Reset your password{{end}}\nOpen {{.Link}}",
	}, welcome, reset)
	preview := templates.Preview()

	get := func(target string) (int, string, http.Header) {
		rec := httptest.NewRecorder()
		preview.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		return rec.Code, rec.Body.String(), rec.Header()
	}

	status, page, header := get("/dev/mail")
	if status != http.StatusOK || !strings.Contains(page, `href="?template=reset"`) || !strings.Contains(page, `href="?template=welcome"`) {
		t.Errorf("the list = %d %s, want a link to each template", status, page)
	}
	if csp := header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'none'") {
		t.Errorf("Content-Security-Policy = %q, want scripts refused", csp)
	}

	status, page, _ = get("/dev/mail?template=welcome")
	if status != http.StatusOK {
		t.Fatalf("the welcome page = %d %s", status, page)
	}
	for _, want := range []string{
		"Welcome, Ada",
		"Hello Ada.",
		// The HTML body is the escaped content of a sandboxed frame: the
		// page shows the template's markup, and runs none of it.
		`<iframe sandbox title="HTML body" srcdoc="&lt;p&gt;Hello &lt;b&gt;Ada&lt;/b&gt;.&lt;/p&gt;&lt;script&gt;`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the welcome page does not contain %q:\n%s", want, page)
		}
	}

	if status, page, _ = get("/dev/mail?template=reset"); status != http.StatusOK || !strings.Contains(page, "Reset your password") || strings.Contains(page, "<iframe") {
		t.Errorf("the reset page = %d %s, want its subject and no HTML frame", status, page)
	}
	if status, _, _ = get("/dev/mail?template=nothing"); status != http.StatusNotFound {
		t.Errorf("a template that does not exist = %d, want 404", status)
	}
}
