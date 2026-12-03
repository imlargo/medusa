package authgen

import (
	"bytes"
	"flag"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the templates from the example app")

// appRoot is the example app, relative to this package, and features are
// the ones of it the generator writes.
var (
	appRoot  = filepath.Join("..", "..", "..", "..", "app")
	features = []string{"identity", "session", "token"}
)

// appFiles lists what the generator has to write: every file of the auth
// features of the example app, but their tests, which are written against
// the app's own users, and the code sqlc generates.
func appFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, feature := range features {
		root := filepath.Join(appRoot, "internal", feature)
		err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "db" && filepath.Base(filepath.Dir(name)) == "internal" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(name, "_test.go") {
				return nil
			}
			relative, err := filepath.Rel(appRoot, name)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(relative))
			return nil
		})
		if err != nil {
			t.Fatalf("list the files of %s in the example app: %v", feature, err)
		}
	}
	slices.Sort(files)
	return files
}

// The generator writes the example app's own auth storage: code that is
// compiled, tested and run in this repository. When the app changes one of
// those files, this fails until the templates follow:
//
//	go test ./internal/authgen -run TestTheTemplatesAreTheExampleAppsFiles -update
func TestTheTemplatesAreTheExampleAppsFiles(t *testing.T) {
	want := appFiles(t)

	if *update {
		if err := os.RemoveAll(templateRoot); err != nil {
			t.Fatal(err)
		}
		for _, file := range want {
			content, err := os.ReadFile(filepath.Join(appRoot, filepath.FromSlash(file)))
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(templateRoot, filepath.FromSlash(file)+templateSuffix)
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, content, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return
	}

	files, err := templateFiles()
	if err != nil {
		t.Fatalf("templateFiles() = %v", err)
	}
	var got []string
	for _, file := range files {
		got = append(got, strings.TrimSuffix(file.template, templateSuffix))

		template, err := templates.ReadFile(path.Join(templateRoot, file.template))
		if err != nil {
			t.Fatal(err)
		}
		inApp, err := os.ReadFile(filepath.Join(appRoot, filepath.FromSlash(strings.TrimSuffix(file.template, templateSuffix))))
		if err != nil {
			t.Errorf("the template %s has no file in the example app: %v", file.template, err)
			continue
		}
		if !bytes.Equal(template, inApp) {
			t.Errorf("the template %s is not the example app's file any more: run this test with -update", file.template)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the templates are\n  %s\nwant the files of the example app\n  %s\nrun this test with -update", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

const shop = "example.com/shop"

// newApp is an application's module with nothing in it.
func newApp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+shop+"\n\ngo 1.27.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func generate(t *testing.T, dir string, now time.Time) Result {
	t.Helper()
	result, err := Generate(Options{Dir: dir, Now: now})
	if err != nil {
		t.Fatalf("Generate() = %v", err)
	}
	return result
}

var generatedAt = time.Date(2027, 3, 1, 9, 30, 0, 0, time.UTC)

func TestGenerateWritesTheAuthStorageIntoTheApplicationsModule(t *testing.T) {
	t.Parallel()
	dir := newApp(t)

	result := generate(t, dir, generatedAt)
	if result.Module != shop || len(result.Unchanged) != 0 || len(result.Kept) != 0 {
		t.Fatalf("Generate() = %+v, want everything written into %s", result, shop)
	}
	for _, want := range []string{
		"internal/session/repository.go",
		"internal/session/migrations.go",
		"internal/session/queries/refresh_tokens.sql",
		"internal/token/repository.go",
		"internal/token/queries/one_time_tokens.sql",
		"internal/identity/repository.go",
		"internal/identity/queries/identities.sql",
	} {
		if !slices.Contains(result.Written, want) {
			t.Errorf("Generate() did not write %s; it wrote %v", want, result.Written)
		}
	}

	for _, name := range result.Written {
		content, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			t.Fatalf("%s is reported as written: %v", name, err)
		}
		if bytes.Contains(content, []byte(templatePackages)) {
			t.Errorf("%s still imports the example app (%s)", name, templatePackages)
		}
		if strings.HasSuffix(name, ".go") {
			if _, err := parser.ParseFile(token.NewFileSet(), name, content, parser.AllErrors); err != nil {
				t.Errorf("%s does not parse: %v", name, err)
			}
		}
		if strings.HasSuffix(name, templateSuffix) || strings.HasSuffix(name, "_test.go") {
			t.Errorf("Generate() wrote %s, want neither a template nor a test", name)
		}
	}

	// Medusa's own packages keep their paths, also the one whose name
	// starts like the example app's module.
	declared, err := os.ReadFile(filepath.Join(dir, "internal", "identity", "errors.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(declared, []byte(`"github.com/imlargo/medusa/apperr"`)) {
		t.Errorf("internal/identity/errors.go does not import Medusa's apperr:\n%s", declared)
	}

	// A Go file of a feature imports its own generated queries under the
	// application's module, and Medusa's batteries where they are.
	repository, err := os.ReadFile(filepath.Join(dir, "internal", "session", "repository.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"` + shop + `/internal/session/internal/db"`, `"github.com/imlargo/medusa/postgres"`, `"github.com/imlargo/medusa/auth"`} {
		if !bytes.Contains(repository, []byte(want)) {
			t.Errorf("internal/session/repository.go does not import %s", want)
		}
	}
}

// An application that is already deployed has applied migrations: goose
// refuses one older than those. So the migrations are stamped with the time
// they are generated at, in the order they were first written.
func TestGenerateStampsTheMigrationsInTheirOrder(t *testing.T) {
	t.Parallel()
	dir := newApp(t)
	result := generate(t, dir, generatedAt)

	files, err := templateFiles()
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	stamp := generatedAt
	for _, file := range files {
		if file.migration == "" {
			continue
		}
		want = append(want, path.Join(path.Dir(file.target), stamp.Format(versionLayout)+"_"+file.migration))
		stamp = stamp.Add(time.Second)
	}
	if len(want) < 3 {
		t.Fatalf("the templates hold %d migrations, want one per table at least", len(want))
	}

	var got []string
	for _, name := range result.Written {
		if path.Base(path.Dir(name)) == migrationsDir {
			got = append(got, name)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("Generate() wrote the migrations\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}

	// The table is created before what alters it: the versions follow the
	// versions of the templates.
	created := slices.IndexFunc(got, func(name string) bool { return strings.HasSuffix(name, "_create_refresh_tokens.sql") })
	altered := slices.IndexFunc(got, func(name string) bool { return strings.HasSuffix(name, "_add_refresh_token_session.sql") })
	if created < 0 || altered < 0 || created > altered {
		t.Errorf("refresh_tokens is created at position %d and altered at %d of %v, want it created first", created, altered, got)
	}
}

func TestGenerateAgainWritesOverNothing(t *testing.T) {
	t.Parallel()
	dir := newApp(t)
	first := generate(t, dir, generatedAt)

	// Later, so a migration found by its version alone would be written
	// a second time.
	later := generatedAt.Add(48 * time.Hour)
	again := generate(t, dir, later)
	if len(again.Written) != 0 || len(again.Kept) != 0 || !slices.Equal(again.Unchanged, first.Written) {
		t.Fatalf("Generate() again = wrote %v, kept %v, want nothing written and every file unchanged", again.Written, again.Kept)
	}

	// The application changes one file and deletes another.
	changed := filepath.Join(dir, "internal", "session", "repository.go")
	if err := os.WriteFile(changed, []byte("package session\n\n// ours now\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deleted := filepath.Join(dir, "internal", "token", "repository.go")
	if err := os.Remove(deleted); err != nil {
		t.Fatal(err)
	}
	migration := first.Written[slices.IndexFunc(first.Written, func(name string) bool { return strings.HasSuffix(name, "_create_identities.sql") })]
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(migration)), []byte("-- +goose Up\n-- changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	third := generate(t, dir, later)
	if !slices.Equal(third.Written, []string{"internal/token/repository.go"}) {
		t.Errorf("Generate() wrote %v, want only the file that was deleted", third.Written)
	}
	if want := []string{migration, "internal/session/repository.go"}; !slices.Equal(third.Kept, want) {
		t.Errorf("Generate() kept %v, want the two files the application changed, %v", third.Kept, want)
	}
	if content, err := os.ReadFile(changed); err != nil || !bytes.Contains(content, []byte("ours now")) {
		t.Errorf("the file the application changed was written over: %s, %v", content, err)
	}

	var report strings.Builder
	if err := third.Report(&report); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"wrote      internal/token/repository.go", "kept       internal/session/repository.go", "session.NewRepository(pool)"} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("the report does not say %q:\n%s", want, report.String())
		}
	}
}

func TestGenerateNeedsTheApplicationsModule(t *testing.T) {
	t.Parallel()
	if _, err := Generate(Options{Dir: t.TempDir(), Now: generatedAt}); err == nil || !strings.Contains(err.Error(), "go.mod") {
		t.Errorf("Generate() in a directory without a go.mod = %v, want an error that names it", err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("go 1.27.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(Options{Dir: dir, Now: generatedAt}); err == nil {
		t.Error("Generate() with a go.mod that names no module = nil, want an error")
	}
}

// goose refuses a migration older than one it applied. An application can
// have one dated after now, written by hand or on a clock that was wrong:
// the generated ones follow it.
func TestGenerateStampsAfterTheApplicationsNewestMigration(t *testing.T) {
	t.Parallel()
	dir := newApp(t)
	ahead := generatedAt.Add(6 * time.Hour)
	existing := filepath.Join(dir, "internal", "user", "migrations")
	if err := os.MkdirAll(existing, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"00001_create_users.sql", ahead.Format(versionLayout) + "_add_users_pending_email.sql"} {
		if err := os.WriteFile(filepath.Join(existing, name), []byte("-- +goose Up\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A dependency's migrations are not the application's.
	vendored := filepath.Join(dir, "vendor", "example.com", "lib", "migrations")
	if err := os.MkdirAll(vendored, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vendored, "20990101000000_far.sql"), []byte("-- +goose Up\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A directory that cannot be read, like the data of a local database,
	// does not stop the run.
	locked := filepath.Join(dir, "pgdata")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // G302: a directory, made removable again

	result := generate(t, dir, generatedAt)
	next := ahead.Add(time.Second)
	count := 0
	for _, name := range result.Written {
		if path.Base(path.Dir(name)) != migrationsDir {
			continue
		}
		count++
		version, _, _ := strings.Cut(path.Base(name), "_")
		if version != next.Format(versionLayout) {
			t.Errorf("Generate() wrote the migration %s, want version %s: one second after the one before, starting after the application's newest", name, next.Format(versionLayout))
		}
		next = next.Add(time.Second)
	}
	if count == 0 {
		t.Fatal("Generate() wrote no migration")
	}
}

// The example app is an application too: generating into a module with its
// path changes nothing in the files.
func TestGenerateIntoTheExampleAppsModuleWritesItsFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	module := strings.TrimSuffix(templatePackages, "/")
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+module+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	generate(t, dir, generatedAt)

	const file = "internal/session/repository.go"
	got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
	if err != nil {
		t.Fatal(err)
	}
	want, err := templates.ReadFile(path.Join(templateRoot, file+templateSuffix))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s generated into %s differs from its template", file, module)
	}
}

func TestModulePathReadsEveryFormOfTheDirective(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, goMod, want string
	}{
		{"bare", "module example.com/shop\n\ngo 1.27.0\n", "example.com/shop"},
		{"a comment after it", "module example.com/shop // the shop\n", "example.com/shop"},
		{"comments before it", "// Deprecated: no\n\nmodule example.com/shop\n", "example.com/shop"},
		{"quoted", "module \"example.com/shop\"\n", "example.com/shop"},
		{"backquoted", "module `example.com/shop`\n", "example.com/shop"},
		{"a major version", "module example.com/shop/v2\n", "example.com/shop/v2"},
		{"a block", "module (\n\texample.com/shop\n)\n", "example.com/shop"},
		{"replace lines that name modules", "go 1.27.0\n\nreplace example.com/other => ../other\n\nmodule example.com/shop\n", "example.com/shop"},
		{"no module", "go 1.27.0\n", ""},
		{"an empty block", "module (\n)\n", ""},
		{"a quote that does not end", "module \"example.com/shop\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			goMod := filepath.Join(t.TempDir(), "go.mod")
			if err := os.WriteFile(goMod, []byte(tt.goMod), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := modulePath(goMod)
			if got != tt.want || (err == nil) != (tt.want != "") {
				t.Errorf("modulePath() = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}
