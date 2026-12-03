// Command openapi prints the API's OpenAPI document, built from the routes
// without starting the API: it needs no database and no environment.
//
//	go run ./cmd/openapi > openapi.json
//
// CI builds the document of a pull request and of its base with it, and
// compares the two for changes that break clients.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/imlargo/medusa/app/cmd/api/bootstrap"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "openapi: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	downgrade := flag.Bool("downgrade", false, "print the OpenAPI 3.0.3 form of the document, for tools that do not read 3.1")
	flag.Parse()

	document, err := bootstrap.OpenAPI(*downgrade)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(document)
	return err
}
