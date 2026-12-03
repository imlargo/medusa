package bootstrap

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/imlargo/sse"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/health"

	"github.com/imlargo/medusa/app/internal/config"
)

// OpenAPI returns the API's OpenAPI document, as the running API serves it
// at /openapi.json. It registers the same routes on the same contract, with
// nothing behind them: no database, no Redis and no environment, so it runs
// anywhere the code compiles, CI included.
//
// It is the whole contract only while every route is registered whatever
// the configuration says: a route behind `if c.Storage != nil` would be
// missing here, and from the comparison CI makes.
func OpenAPI() ([]byte, error) {
	_, contract := newRouterAndContract(documentContainer())

	encoded, err := json.Marshal(contract.OpenAPI())
	if err != nil {
		return nil, fmt.Errorf("encode the document: %w", err)
	}
	return indent(encoded)
}

// indent makes the document readable in a diff, one value per line.
func indent(document []byte) ([]byte, error) {
	var out bytes.Buffer
	if err := json.Indent(&out, document, "", "  "); err != nil {
		return nil, fmt.Errorf("indent the document: %w", err)
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

// documentContainer is a container whose routes can be registered and never
// called. The document says what the routes take and answer, which is in
// the code; nothing in it comes from the configuration.
func documentContainer() *Container {
	c := &Container{
		// Production, so Gin does not print the routes on the standard
		// output, where the document goes.
		Config: &config.Config{Environment: config.EnvProduction},
		Logger: slog.New(slog.DiscardHandler),
		// A key nothing is ever signed with.
		JWT:             auth.MustNewJWT[int64](strings.Repeat("0", 32)),
		HealthService:   health.New(time.Second),
		Events:          sse.NewBroker("events", sse.NewMemoryLog(sse.Retention{})),
		EventsLifecycle: sse.NewLifecycle(),
	}
	c.Config.Server.Host = "localhost"
	c.Config.Runtime.RequestTimeout = time.Minute
	c.Config.Runtime.MaxRequestBody = 1 << 20

	c.Services = c.buildServices()
	c.Handlers = c.buildHandlers()
	return c
}
