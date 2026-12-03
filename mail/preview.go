package mail

import (
	htmltemplate "html/template"
	"net/http"
)

// previewParam is the query parameter that names the template to show.
const previewParam = "template"

// previewPage is the page Preview serves: the list of templates, and the
// one that was asked for, rendered with its sample. The HTML body goes in a
// sandboxed frame, so nothing in a template runs or reaches the page around
// it.
var previewPage = htmltemplate.Must(htmltemplate.New("preview").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Mail templates</title>
<style>
  body { font: 14px/1.5 system-ui, sans-serif; margin: 0; display: flex; min-height: 100vh; color: #1a1a1a; }
  nav { width: 220px; padding: 16px; border-right: 1px solid #ddd; }
  nav a { display: block; padding: 4px 8px; color: inherit; text-decoration: none; border-radius: 4px; }
  nav a[aria-current] { background: #eee; font-weight: 600; }
  main { flex: 1; padding: 16px 24px; min-width: 0; }
  h1 { font-size: 14px; margin: 0 0 8px; }
  h2 { font-size: 12px; margin: 24px 0 8px; color: #666; font-weight: 600; }
  pre { white-space: pre-wrap; background: #f6f6f6; padding: 12px; border-radius: 4px; margin: 0; }
  iframe { width: 100%; height: 640px; border: 1px solid #ddd; border-radius: 4px; background: #fff; }
  .error { color: #b00020; }
</style>
</head>
<body>
<nav>
  <h1>Mail templates</h1>
  {{range .Names}}<a href="?{{$.Param}}={{.}}"{{if eq . $.Name}} aria-current="page"{{end}}>{{.}}</a>
  {{end}}
</nav>
<main>
{{if .Error}}<p class="error">{{.Error}}</p>
{{else if .Name}}
  <h2>Subject</h2>
  <pre>{{.Message.Subject}}</pre>
  {{if .Message.HTML}}<h2>HTML</h2>
  <iframe sandbox title="HTML body" srcdoc="{{.Message.HTML}}"></iframe>{{end}}
  <h2>Text</h2>
  <pre>{{.Message.Text}}</pre>
{{else}}<p>Each template is shown with the sample of its declaration.</p>
{{end}}
</main>
</body>
</html>
`))

// Preview returns a page that lists the templates and shows each one
// rendered with its sample: the subject, the HTML body and the text body.
// It is for development. Mount it where only developers reach it:
//
//	if cfg.Environment.IsDevelopment() {
//	    router.GET("/dev/mail", gin.WrapH(templates.Preview()))
//	}
//
// The template shown is named by the query parameter "template", so the
// handler works under any path.
func (t *Templates) Preview() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := struct {
			Param   string
			Names   []string
			Name    string
			Message Message
			Error   string
		}{Param: previewParam, Names: t.Names(), Name: r.URL.Query().Get(previewParam)}

		status := http.StatusOK
		if page.Name != "" {
			message, ok := t.messages[page.Name]
			switch {
			case !ok:
				status, page.Error = http.StatusNotFound, "There is no template with that name."
			default:
				rendered, err := message.render(page.Name, message.sample)
				if err != nil {
					// Loading rendered it with the same sample, so this is
					// a function of the application that failed now.
					status, page.Error = http.StatusInternalServerError, err.Error()
				}
				page.Message = rendered
			}
		}

		header := w.Header()
		header.Set("Content-Type", "text/html; charset=utf-8")
		header.Set("Cache-Control", "no-store")
		// No script runs, in the page or in the frame, whatever a template
		// or its sample holds.
		header.Set("Content-Security-Policy", "script-src 'none'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		w.WriteHeader(status)
		_ = previewPage.Execute(w, page)
	})
}
