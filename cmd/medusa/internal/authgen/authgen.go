// Package authgen writes the storage of the auth battery into an
// application: the features that own refresh_tokens, one_time_tokens and
// identities, each with its migrations, its sqlc queries and its
// repository.
//
// What it writes is the example app's own code. A test keeps the templates
// equal to those files, so the generator cannot drift from code that is
// compiled, tested and run.
package authgen

import (
	"bytes"
	"cmp"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// templates holds the files, under the path each has in an application and
// with the suffix that keeps the Go ones out of this module's build.
//
//go:embed all:templates
var templates embed.FS

const (
	templateRoot   = "templates"
	templateSuffix = ".tmpl"

	// templatePackages starts the import path of every package of the
	// module the templates were written in. It becomes the application's.
	// With its slash: github.com/imlargo/medusa/apperr is Medusa's, and
	// stays.
	templatePackages = "github.com/imlargo/medusa/app/"

	migrationsDir = "migrations"

	// versionLayout is how goose reads the time a migration was written at
	// from the start of its file name.
	versionLayout = "20060102150405"
)

// Options says where to write.
type Options struct {
	// Dir is the application's module: the directory of its go.mod.
	Dir string

	// Now stamps the migrations that are created, unless the application
	// has a migration dated later: then they follow that one. Either way
	// they sort after every migration the application already has, which
	// is what lets an application that is already deployed apply them.
	Now time.Time
}

// Result is what a run did to each file, as paths relative to the
// application's module, with forward slashes.
type Result struct {
	// Module is the application's module path.
	Module string

	// Written are the files that did not exist and were created.
	Written []string

	// Unchanged are the files that are already what the generator writes.
	Unchanged []string

	// Kept are the files the application has changed. They are never
	// written over.
	Kept []string
}

// Generate writes the files an application does not have yet, and leaves
// every file it finds as it is. Running it again is safe: it only creates.
func Generate(opts Options) (Result, error) {
	module, err := modulePath(filepath.Join(opts.Dir, "go.mod"))
	if err != nil {
		return Result{}, err
	}
	result := Result{Module: module}

	files, err := templateFiles()
	if err != nil {
		return Result{}, err
	}

	stamp := opts.Now.UTC().Truncate(time.Second)
	latest, err := latestMigration(opts.Dir)
	if err != nil {
		return Result{}, err
	}
	if !latest.Before(stamp) {
		// A migration dated in the future, by hand or by a clock that was
		// wrong: goose refuses a migration older than one it applied.
		stamp = latest.Add(time.Second)
	}
	for _, file := range files {
		content, err := templates.ReadFile(path.Join(templateRoot, file.template))
		if err != nil {
			return Result{}, fmt.Errorf("read the template of %s: %w", file.target, err)
		}
		content = bytes.ReplaceAll(content, []byte(templatePackages), []byte(module+"/"))

		target := file.target
		if file.migration != "" {
			existing, err := findMigration(opts.Dir, path.Dir(file.target), file.migration)
			if err != nil {
				return Result{}, err
			}
			if existing != "" {
				target = existing
			} else {
				// One second apart, in the order they were first written:
				// goose applies them by this number.
				target = path.Join(path.Dir(file.target), stamp.Format(versionLayout)+"_"+file.migration)
				stamp = stamp.Add(time.Second)
			}
		}

		outcome, err := writeNew(filepath.Join(opts.Dir, filepath.FromSlash(target)), content)
		if err != nil {
			return Result{}, err
		}
		switch outcome {
		case written:
			result.Written = append(result.Written, target)
		case unchanged:
			result.Unchanged = append(result.Unchanged, target)
		case kept:
			result.Kept = append(result.Kept, target)
		}
	}
	return result, nil
}

// templateFile is one file the generator writes.
type templateFile struct {
	// template is its path under the templates, and target its path in an
	// application.
	template string
	target   string

	// migration is the name of a migration without its version:
	// "create_refresh_tokens.sql". Empty for any other file.
	migration string

	// version is the version the migration has in the templates, which
	// orders it among the others.
	version int64
}

// templateFiles lists the templates: the migrations first, in the order of
// their versions, then every other file by path.
func templateFiles() ([]templateFile, error) {
	var files []templateFile
	err := fs.WalkDir(templates, templateRoot, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative := strings.TrimPrefix(name, templateRoot+"/")
		file := templateFile{template: relative, target: strings.TrimSuffix(relative, templateSuffix)}

		if path.Base(path.Dir(file.target)) == migrationsDir {
			version, rest, found := strings.Cut(path.Base(file.target), "_")
			number, parseErr := strconv.ParseInt(version, 10, 64)
			if !found || parseErr != nil {
				return fmt.Errorf("the template %s is a migration without a version", relative)
			}
			file.migration, file.version = rest, number
		}
		files = append(files, file)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list the templates: %w", err)
	}

	slices.SortStableFunc(files, func(a, b templateFile) int {
		switch {
		case a.migration != "" && b.migration != "":
			return cmp.Compare(a.version, b.version)
		case a.migration != "":
			return -1
		case b.migration != "":
			return 1
		}
		return strings.Compare(a.target, b.target)
	})
	return files, nil
}

// latestMigration returns the time of the newest migration under root that
// is named by a timestamp, in any directory called migrations. The zero
// time when there is none.
func latestMigration(root string) (time.Time, error) {
	var latest time.Time
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			if name != root && entry != nil && entry.IsDir() {
				// A directory that cannot be read, such as the data of a
				// database kept next to the code: no migration is in it.
				return filepath.SkipDir
			}
			return err
		}
		if entry.IsDir() {
			// Not the application's own: dependencies and version control.
			if base := entry.Name(); name != root && (strings.HasPrefix(base, ".") || base == "vendor" || base == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Base(filepath.Dir(name)) != migrationsDir || filepath.Ext(name) != ".sql" {
			return nil
		}
		version, _, _ := strings.Cut(entry.Name(), "_")
		if written, err := time.Parse(versionLayout, version); err == nil && written.After(latest) {
			latest = written
		}
		return nil
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("look for the application's migrations: %w", err)
	}
	return latest, nil
}

// findMigration returns the migration called name in dir, whatever its
// version: an application has it under the time it was generated at. Empty
// when there is none.
func findMigration(root, dir, name string) (string, error) {
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(dir)))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("look for the migration %s: %w", name, err)
	}
	for _, entry := range entries {
		if _, rest, found := strings.Cut(entry.Name(), "_"); found && rest == name {
			return path.Join(dir, entry.Name()), nil
		}
	}
	return "", nil
}

type outcome int

const (
	written outcome = iota
	unchanged
	kept
)

// writeNew creates the file with content, or says what was already there.
// It never writes over a file.
func writeNew(name string, content []byte) (outcome, error) {
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil { //nolint:gosec // G301: source directories, readable like the rest of the repository
		return 0, fmt.Errorf("create the directory of %s: %w", name, err)
	}

	// O_EXCL: a file that appears between a check and the write is not
	// written over either.
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // G302, G304: a source file, readable like the rest of the repository, at a path built from the templates
	if errors.Is(err, fs.ErrExist) {
		// Something is there. Whatever it is, a directory or a link to
		// nowhere included, it is the application's and stays.
		existing, readErr := os.ReadFile(name) //nolint:gosec // G304: the same path
		if readErr == nil && bytes.Equal(existing, content) {
			return unchanged, nil
		}
		return kept, nil
	}
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", name, err)
	}

	_, err = file.Write(content)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		// Not left half written: the next run would take it for a file
		// the application changed, and keep it.
		_ = os.Remove(name)
		return 0, fmt.Errorf("write %s: %w", name, err)
	}
	return written, nil
}

// modulePath reads the module path of a go.mod.
func modulePath(goMod string) (string, error) {
	content, err := os.ReadFile(goMod) //nolint:gosec // G304: the go.mod of the directory the user named
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s does not exist: run this in the application's module, or name it with -dir", goMod)
	}
	if err != nil {
		return "", fmt.Errorf("read the application's go.mod: %w", err)
	}

	// The directive is "module path", or "module (" with the path on a
	// line of its own. The path may be quoted.
	inBlock := false
	for line := range strings.Lines(string(content)) {
		line, _, _ = strings.Cut(line, "//")
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0:
			continue
		case inBlock:
			return unquoteModule(goMod, fields[0])
		case fields[0] != "module":
			continue
		case len(fields) >= 2 && fields[1] == "(":
			inBlock = true
		case len(fields) >= 2:
			return unquoteModule(goMod, fields[1])
		}
	}
	return "", fmt.Errorf("%s names no module", goMod)
}

// unquoteModule returns a module path as go.mod writes it, bare or quoted.
func unquoteModule(goMod, written string) (string, error) {
	module := written
	if strings.HasPrefix(written, `"`) || strings.HasPrefix(written, "`") {
		unquoted, err := strconv.Unquote(written)
		if err != nil {
			return "", fmt.Errorf("%s names its module as %s, which is not a path", goMod, written)
		}
		module = unquoted
	}
	if module == "" || strings.ContainsAny(module, "()\"` \t") {
		return "", fmt.Errorf("%s names its module as %s, which is not a path", goMod, written)
	}
	return module, nil
}

// Report writes what the run did, and what is left for a person to do.
func (r Result) Report(out io.Writer) error {
	var b strings.Builder
	for _, name := range r.Written {
		fmt.Fprintf(&b, "wrote      %s\n", name)
	}
	for _, name := range r.Unchanged {
		fmt.Fprintf(&b, "unchanged  %s\n", name)
	}
	for _, name := range r.Kept {
		fmt.Fprintf(&b, "kept       %s (it differs from what the generator writes)\n", name)
	}
	if len(r.Written) > 0 {
		b.WriteString(nextSteps)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// nextSteps is what the generator leaves to the application: the files
// that belong to it alone.
const nextSteps = `
What is left to do by hand:

1. The modules the files import, if the application does not have them:

       go get github.com/imlargo/medusa/auth@v0.6.0 github.com/imlargo/medusa/postgres@v0.8.0

   or later ones. The queries are for sqlc 1.30 with pgx v5.

2. The tables reference users(id), a bigint, owned by the feature in
   internal/user. Email verification also needs a column of that table
   for when the address was verified: the generator writes the tokens,
   not the users.

3. Add the features to the migration history, where the application
   merges its migrations (postgres.MustMergeMigrations):

       session.Migrations, token.Migrations, identity.Migrations,

   If the application lints new migrations with squawk, the two oldest of
   session are from before it did, and need an ignore.

4. Add a block per feature under "sql:" in sqlc.yaml (version: "2"), each
   with the users' migrations in its schema, since its table references
   them:

       - engine: postgresql
         schema:
           - internal/session/migrations
           - internal/user/migrations
         queries: internal/session/queries
         gen:
           go:
             package: db
             out: internal/session/internal/db
             sql_package: pgx/v5

   and the same for internal/token and internal/identity.

5. Generate the queries (sqlc generate) and apply the migrations.

6. Build the stores on the pool and hand them to the auth battery:

       session.NewRepository(pool)   // auth.RefreshStore, for auth.NewRefresher
       token.NewRepository(pool)     // auth.OneTimeTokenStore, for auth.NewOneTimeTokens
       identity.NewRepository(pool)  // who a provider account signs in to

7. Call from the application what the stores only offer:

   - session.WithUserAgent on the context of a sign-in and of a refresh,
     for the list of a user's sessions to say which device each is.
   - session.Repository.DeleteExpired and token.Repository.DeleteExpired
     from a daily job: nothing else removes what expired.
   - Where a password is reset, session.Repository.RevokeUser and
     identity.Repository.DeleteOfUser in the same transaction: whoever
     knew the old password may hold a session or have linked a provider
     account of their own.

The example application does all of it: github.com/imlargo/medusa, in app/.

The files are the application's from here: change them as it needs. Running
this again creates only what is missing and never writes over a file.
`
