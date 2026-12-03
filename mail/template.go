package mail

import (
	"bytes"
	"fmt"
	htmltemplate "html/template"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	texttemplate "text/template"
	"text/template/parse"
)

// The names a set of templates gives to its files and to what they define.
const (
	// layoutName is the file, without its extension, that wraps every
	// message of its kind: layout.txt the text bodies, layout.html the HTML
	// ones. A layout says where the message goes with
	// {{template "content" .}}.
	layoutName = "layout"

	// contentName is what a layout calls the message it wraps.
	contentName = "content"

	// subjectName is what a message's .txt file defines its subject as.
	subjectName = "subject"

	// partialPrefix starts the name of a file that is not a message: a piece
	// every message of its kind can use. _button.html is {{template "button" .}}.
	partialPrefix = "_"

	textExt = ".txt"
	htmlExt = ".html"

	// unsafeValue is what html/template writes in place of a value it
	// refuses, such as a javascript: link.
	unsafeValue = "ZgotmplZ"
)

// reservedPartials are the partials that would take the place of what the
// templates define themselves, or that have no name at all.
var reservedPartials = []string{
	partialPrefix,
	partialPrefix + layoutName,
	partialPrefix + contentName,
	partialPrefix + subjectName,
}

// Template declares one kind of message: the name of its files, the type of
// the data it is written for, and a sample of that data.
//
//	type WelcomeData struct{ Name, LoginURL string }
//
//	var Welcome = mail.Template[WelcomeData]{
//	    Name:   "welcome",
//	    Sample: WelcomeData{Name: "Ada", LoginURL: "https://app.example.com/login"},
//	}
//
// Declare it once, as a package variable, and give it to [LoadTemplates].
// The sample is what the template is rendered with when it is loaded, so a
// field the template names and the data does not have fails there, and what
// [Templates.Preview] shows.
type Template[T any] struct {
	// Name is the name of the template's files without their extension:
	// "welcome" for welcome.txt and welcome.html.
	Name string

	// Sample is data a message could really be sent with. Fill every field
	// the template reads.
	Sample T
}

// Render returns the message for data: its subject, its text and, when the
// template has an .html file, its HTML. The caller adds the recipients.
//
// It fails when set was loaded without this template.
func (t Template[T]) Render(set *Templates, data T) (Message, error) {
	return set.render(t.Name, data)
}

func (t Template[T]) declaration() (name string, sample any) { return t.Name, t.Sample }

// Declaration is a [Template] of any data type, as [LoadTemplates] takes
// them.
type Declaration interface {
	declaration() (name string, sample any)
}

// Templates is a set of message templates, loaded and checked once. It is
// safe for concurrent use.
type Templates struct {
	messages map[string]*messageTemplate
}

// messageTemplate is one message, parsed with the layout and the partials of
// each of its two forms.
type messageTemplate struct {
	text *texttemplate.Template
	// html is nil for a message that is text only.
	html   *htmltemplate.Template
	sample any
}

type templateConfig struct {
	funcs texttemplate.FuncMap
}

// TemplateOption configures [LoadTemplates].
type TemplateOption func(*templateConfig)

// WithFuncs adds functions every template and layout can call, for what
// does not belong to one message: the product's name, a link to the app.
//
//	mail.WithFuncs(template.FuncMap{"appURL": func(path string) string { return base + path }})
//
// A function returns text. In an HTML template its result is escaped like
// any other value. Given twice, the functions of both are available. A
// value that is not a function the template packages accept makes
// LoadTemplates panic, as it makes their Funcs.
func WithFuncs(funcs texttemplate.FuncMap) TemplateOption {
	return func(c *templateConfig) {
		if c.funcs == nil {
			c.funcs = texttemplate.FuncMap{}
		}
		maps.Copy(c.funcs, funcs)
	}
}

// LoadTemplates reads the templates declared from the top directory of
// fsys, usually an embed.FS, and checks each one by rendering it with its
// sample.
//
//	templates/
//	  layout.html     optional: wraps every HTML body
//	  layout.txt      optional: wraps every text body
//	  _button.html    optional: a piece any HTML template can use
//	  welcome.txt     required: the subject and the text body
//	  welcome.html    optional: the HTML body
//
// A message's .txt file defines its subject and holds the text body:
//
//	{{define "subject"}}Welcome, {{.Name}}{{end}}
//	Your account is ready. Sign in at {{.LoginURL}}
//
// Its .html file holds only what goes inside the layout. HTML templates are
// html/template, so data is escaped for where it lands; text templates are
// text/template, and so is the subject. A layout places the message with
// {{template "content" .}} and is given the same data. The white space a
// text body starts and ends with in its file is not part of it.
//
// Embed the directory with patterns that name the files, since a directory
// embedded by its name alone leaves out the files that start with "_":
//
//	//go:embed templates/*.txt templates/*.html
//	var files embed.FS
//
// What can be wrong with a template is an error here, so that one test
// that loads them finds it: a file that does not parse, a message with no
// .txt file, no subject or an empty body, a field or a key its sample does
// not have, a subject that is empty or longer than a line, a link that
// html/template refuses, and a file that no declaration names. The sample
// only checks what it reaches: a field read inside an {{if}} the sample
// makes false is not checked.
//
// Files are parsed in the order of their names, and a name defined twice
// ({{define}} in two files) keeps the last definition.
func LoadTemplates(fsys fs.FS, declared []Declaration, opts ...TemplateOption) (*Templates, error) {
	var cfg templateConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	files, err := readTemplateFiles(fsys)
	if err != nil {
		return nil, err
	}

	for _, file := range slices.Sorted(maps.Keys(files)) {
		if slices.Contains(reservedPartials, strings.TrimSuffix(file, path.Ext(file))) {
			return nil, fmt.Errorf("mail: %s takes a name the templates use themselves: rename the file", file)
		}
	}

	set := &Templates{messages: make(map[string]*messageTemplate, len(declared))}
	for _, declaration := range declared {
		name, sample := declaration.declaration()
		switch {
		case name == "" || name == layoutName || strings.HasPrefix(name, partialPrefix):
			return nil, fmt.Errorf("mail: %q is not a name a template can have", name)
		case set.messages[name] != nil:
			return nil, fmt.Errorf("mail: the template %q is declared twice", name)
		}

		message, err := parseMessage(name, files, cfg.funcs)
		if err != nil {
			return nil, err
		}
		message.sample = sample
		if _, err := message.render(name, sample); err != nil {
			return nil, fmt.Errorf("%w (rendered with its sample)", err)
		}
		set.messages[name] = message
	}

	for _, file := range slices.Sorted(maps.Keys(files)) {
		name := strings.TrimSuffix(file, path.Ext(file))
		if name == layoutName || strings.HasPrefix(name, partialPrefix) || set.messages[name] != nil {
			continue
		}
		return nil, fmt.Errorf("mail: %s belongs to no declared template: declare %q or remove the file", file, name)
	}
	return set, nil
}

// names returns the names of the templates, sorted.
func (t *Templates) names() []string {
	return slices.Sorted(maps.Keys(t.messages))
}

func (t *Templates) render(name string, data any) (Message, error) {
	if t == nil {
		return Message{}, fmt.Errorf("mail: the template %q is rendered with no templates loaded", name)
	}
	message, ok := t.messages[name]
	if !ok {
		return Message{}, fmt.Errorf("mail: the template %q was not given to LoadTemplates", name)
	}
	return message.render(name, data)
}

// readTemplateFiles returns the source of every .txt and .html file in the
// top directory of fsys, by file name.
func readTemplateFiles(fsys fs.FS) (map[string]string, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("mail: read the templates: %w", err)
	}

	files := make(map[string]string, len(entries))
	for _, entry := range entries {
		ext := path.Ext(entry.Name())
		if entry.IsDir() || (ext != textExt && ext != htmlExt) {
			continue
		}
		source, err := fs.ReadFile(fsys, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("mail: read the template %s: %w", entry.Name(), err)
		}
		files[entry.Name()] = string(source)
	}
	return files, nil
}

// parseMessage parses the two forms of the message name, each with the
// layout and the partials of its kind.
func parseMessage(name string, files map[string]string, funcs texttemplate.FuncMap) (*messageTemplate, error) {
	if _, ok := files[name+textExt]; !ok {
		return nil, fmt.Errorf("mail: the template %q has no %s file: every message needs a text body, and its subject is defined there", name, name+textExt)
	}

	// "missingkey=error": a key a map does not have is an error, not the
	// text "<no value>" in a message somebody receives.
	text := texttemplate.New(contentName).Option("missingkey=error").Funcs(funcs)
	for _, file := range shared(files, name, textExt) {
		// The message is the root template; the layout and the partials
		// are templates of their own next to it.
		source := files[file]
		target := text
		if as := templateName(file, name); as != contentName {
			target = text.New(as)
		}
		if _, err := target.Parse(source); err != nil {
			return nil, fmt.Errorf("mail: parse %s: %w", file, err)
		}
	}
	trimEnds(text.Tree)
	// Checked here and not on what is rendered: inside a layout an empty
	// message still renders the layout.
	if tree := text.Tree; tree == nil || parse.IsEmptyTree(tree.Root) {
		return nil, fmt.Errorf("mail: the text of %q is empty", name)
	}
	if text.Lookup(subjectName) == nil {
		return nil, fmt.Errorf(`mail: %s defines no subject: add {{define "subject"}}...{{end}}`, name+textExt)
	}
	message := &messageTemplate{text: text}

	if _, ok := files[name+htmlExt]; !ok {
		return message, nil
	}
	html := htmltemplate.New(contentName).Option("missingkey=error").Funcs(funcs)
	for _, file := range shared(files, name, htmlExt) {
		source := files[file]
		target := html
		if as := templateName(file, name); as != contentName {
			target = html.New(as)
		}
		if _, err := target.Parse(source); err != nil {
			return nil, fmt.Errorf("mail: parse %s: %w", file, err)
		}
	}
	if tree := html.Tree; tree == nil || parse.IsEmptyTree(tree.Root) {
		return nil, fmt.Errorf("mail: the HTML of %q is empty", name)
	}
	message.html = html
	return message, nil
}

// trimEnds removes the white space a text body starts and ends with in its
// file: the line break after the subject's definition and the one the file
// ends with. A layout then decides what surrounds the message.
func trimEnds(tree *parse.Tree) {
	if tree == nil || tree.Root == nil || len(tree.Root.Nodes) == 0 {
		return
	}
	nodes := tree.Root.Nodes
	if first, ok := nodes[0].(*parse.TextNode); ok {
		first.Text = bytes.TrimLeft(first.Text, " \t\r\n")
	}
	if last, ok := nodes[len(nodes)-1].(*parse.TextNode); ok {
		last.Text = bytes.TrimRight(last.Text, " \t\r\n")
	}
}

// shared returns the names of the files one form of the message name is
// parsed from: its own, the layout and the partials with the extension ext.
// They are sorted, so what is parsed last does not change between runs.
func shared(files map[string]string, name, ext string) []string {
	var out []string
	for file := range files {
		base := strings.TrimSuffix(file, ext)
		if base == file {
			continue
		}
		if base == name || base == layoutName || strings.HasPrefix(base, partialPrefix) {
			out = append(out, file)
		}
	}
	slices.Sort(out)
	return out
}

// templateName is the name a file's top-level text is known by: "content"
// for the message, "layout" for the layout, and the file name without its
// underscore for a partial.
func templateName(file, message string) string {
	base := strings.TrimSuffix(file, path.Ext(file))
	if base == message {
		return contentName
	}
	return strings.TrimPrefix(base, partialPrefix)
}

func (m *messageTemplate) render(name string, data any) (Message, error) {
	var subject bytes.Buffer
	if err := m.text.ExecuteTemplate(&subject, subjectName, data); err != nil {
		return Message{}, fmt.Errorf("mail: render the subject of %q: %w", name, err)
	}
	msg := Message{Subject: strings.TrimSpace(subject.String())}
	switch {
	case msg.Subject == "":
		return Message{}, fmt.Errorf("mail: the subject of %q is empty", name)
	case strings.ContainsAny(msg.Subject, "\r\n"):
		// A subject is one header line. Data that brings a line break would
		// otherwise decide what comes after it.
		return Message{}, fmt.Errorf("mail: the subject of %q has more than one line", name)
	}

	var body bytes.Buffer
	if err := m.text.ExecuteTemplate(&body, entry(m.text.Lookup(layoutName) != nil), data); err != nil {
		return Message{}, fmt.Errorf("mail: render the text of %q: %w", name, err)
	}
	if msg.Text = strings.TrimSpace(body.String()); msg.Text == "" {
		return Message{}, fmt.Errorf("mail: the text of %q is empty", name)
	}
	msg.Text += "\n"

	if m.html == nil {
		return msg, nil
	}
	body.Reset()
	if err := m.html.ExecuteTemplate(&body, entry(m.html.Lookup(layoutName) != nil), data); err != nil {
		return Message{}, fmt.Errorf("mail: render the HTML of %q: %w", name, err)
	}
	if msg.HTML = strings.TrimSpace(body.String()); msg.HTML == "" {
		return Message{}, fmt.Errorf("mail: the HTML of %q is empty", name)
	}
	if strings.Contains(msg.HTML, unsafeValue) {
		// html/template writes this in place of a value it will not put
		// where the template puts it, and reports nothing.
		return Message{}, fmt.Errorf("mail: the HTML of %q holds a value html/template refused, such as a link that is not http, https or mailto", name)
	}
	msg.HTML += "\n"
	return msg, nil
}

// entry is the template a body is rendered from: the layout when there is
// one, which then places the message, and the message itself otherwise.
func entry(hasLayout bool) string {
	if hasLayout {
		return layoutName
	}
	return contentName
}
