// Command medusa writes into an application the code Medusa cannot ship as
// a package.
//
//	medusa gen auth [-dir path]
//
// gen auth writes the storage of the auth battery: the tables, queries and
// stores of refresh tokens, of one-time tokens (the tokens of a password
// reset or an email verification) and of the identities of sign-in
// providers. A battery never
// imports another, so auth defines the store interfaces and the
// application owns their Postgres implementation.
//
// Install it with:
//
//	go install github.com/imlargo/medusa/cmd/medusa@latest
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/imlargo/medusa/cmd/medusa/internal/authgen"
)

const usage = `medusa writes into an application the code Medusa cannot ship as a package.

Usage:

  medusa gen auth [-dir path]   the tables, queries and stores of the auth battery

Run "medusa gen auth -h" for the flags of a command.
`

// usageError is a command that was written wrong, as opposed to one that
// failed: the process exits with 2, as the flag package does.
type usageError struct{ error }

func main() {
	err := run(os.Args[1:], os.Stdout, time.Now())
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, "medusa:", err)
	var wrong usageError
	if errors.As(err, &wrong) {
		os.Exit(2)
	}
	os.Exit(1)
}

// run executes the command args name and writes what it did to out. now
// stamps the migrations it creates.
func run(args []string, out io.Writer, now time.Time) error {
	switch {
	case len(args) >= 2 && args[0] == "gen" && args[1] == "auth":
		return genAuth(args[2:], out, now)
	case len(args) == 0, args[0] == "help", args[0] == "-h", args[0] == "--help":
		_, err := io.WriteString(out, usage)
		return err
	default:
		return usageError{fmt.Errorf("unknown command %q: run \"medusa help\"", strings.Join(args, " "))}
	}
}

const genAuthUsage = `Usage: medusa gen auth [-dir path]

Writes the storage of the auth battery into an application: the features
session, token and identity under internal/, each with its migrations, its
sqlc queries and its repository. It only creates files.

  -dir path   the application's module: the directory of its go.mod (default ".")
`

func genAuth(args []string, out io.Writer, now time.Time) error {
	flags := flag.NewFlagSet("medusa gen auth", flag.ContinueOnError)
	// The error of a flag is returned and printed once, by main.
	flags.SetOutput(io.Discard)
	dir := flags.String("dir", ".", "")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err := io.WriteString(out, genAuthUsage)
			return err
		}
		return usageError{err}
	}
	if flags.NArg() > 0 {
		return usageError{fmt.Errorf("gen auth takes no arguments, got %q", strings.Join(flags.Args(), " "))}
	}

	result, err := authgen.Generate(authgen.Options{Dir: *dir, Now: now})
	if err != nil {
		return err
	}
	return result.Report(out)
}
