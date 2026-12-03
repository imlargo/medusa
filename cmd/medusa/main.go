// Command medusa writes into an application the code Medusa cannot ship as
// a package.
//
//	medusa gen auth [-dir path]
//
// gen auth writes the storage of the auth battery: the tables, queries and
// stores of refresh tokens, one-time tokens (password reset, email
// verification) and the identities of sign-in providers. A battery never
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
	"time"

	"github.com/imlargo/medusa/cmd/medusa/internal/authgen"
)

const usage = `medusa writes into an application the code Medusa cannot ship as a package.

Usage:

  medusa gen auth [-dir path]   the tables, queries and stores of the auth battery

Run "medusa gen auth -h" for the flags of a command.
`

func main() {
	err := run(os.Args[1:], os.Stdout, time.Now())
	if err == nil || errors.Is(err, flag.ErrHelp) {
		// The flags of a command were asked for, and printed.
		return
	}
	fmt.Fprintln(os.Stderr, "medusa:", err)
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
		return fmt.Errorf("unknown command %q: run \"medusa help\"", args)
	}
}

func genAuth(args []string, out io.Writer, now time.Time) error {
	flags := flag.NewFlagSet("medusa gen auth", flag.ContinueOnError)
	flags.SetOutput(out)
	dir := flags.String("dir", ".", "the application's module: the directory of its go.mod")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("gen auth takes no arguments, got %q", flags.Args())
	}

	result, err := authgen.Generate(authgen.Options{Dir: *dir, Now: now})
	if err != nil {
		return err
	}
	return result.Report(out)
}
