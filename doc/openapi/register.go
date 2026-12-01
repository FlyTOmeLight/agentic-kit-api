// Package openapi registers the embedded Swagger/OpenAPI specification.
package openapi

import (
	_ "embed"

	"github.com/FlyTOmeLight/server-go/swagger"
)

//go:embed Agentic_swagger.json
var agenticSwaggerJSON []byte

func init() {
	swagger.Register("Agentic", agenticSwaggerJSON)
}
