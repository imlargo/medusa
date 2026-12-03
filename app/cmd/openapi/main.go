// Command openapi prints the API's OpenAPI document, built from the routes
// without starting the API: it needs no database and no environment.
//
//	go run ./cmd/openapi > openapi.json
//
// CI builds the document of a pull request and of its base with it, and
// compares the two for changes that break clients.
package main

import (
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
	document, err := bootstrap.OpenAPI()
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(document)
	return err
}
