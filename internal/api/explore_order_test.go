package api

import (
	"slices"
	"testing"

	"github.com/erraggy/oastools/parser"
	"github.com/erraggy/oastools/walker"
)

const orderSpec = `openapi: 3.0.3
info:
  title: Order
  version: 1.0.0
paths:
  /pets:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Pet'
        "201":
          description: created
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Pet'
        "202":
          description: accepted
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Pet'
        "404":
          description: missing
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Pet'
        "500":
          description: failed
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Pet'
components:
  schemas:
    Pet:
      type: object
  securitySchemes:
    echo:
      type: http
      scheme: basic
    alpha:
      type: http
      scheme: bearer
    delta:
      type: apiKey
      in: header
      name: X-Delta
    charlie:
      type: apiKey
      in: query
      name: charlie
    bravo:
      type: http
      scheme: bearer
`

// A map range visits its keys in a different order on each run, so each case
// runs many times and has to give the one order every time.
const orderRuns = 50

func orderAnalysis(t *testing.T) *ExploreAnalysis {
	t.Helper()
	parseResult, err := parser.ParseWithOptions(parser.WithBytes([]byte(orderSpec)))
	if err != nil {
		t.Fatalf("failed to parse test spec: %v", err)
	}
	operations, err := walker.CollectOperations(parseResult)
	if err != nil {
		t.Fatalf("failed to collect operations: %v", err)
	}
	return &ExploreAnalysis{ParseResult: parseResult, Operations: operations}
}

func TestSecuritySchemesAreListedByName(t *testing.T) {
	analysis := orderAnalysis(t)
	want := []string{"alpha", "bravo", "charlie", "delta", "echo"}

	for range orderRuns {
		got := make([]string, 0, len(want))
		for _, scheme := range extractSecuritySchemes(analysis.ParseResult, analysis.Operations) {
			got = append(got, scheme.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("scheme names = %v, want %v", got, want)
		}
	}
}

func TestSchemaUsagesAreListedByStatusCode(t *testing.T) {
	analysis := orderAnalysis(t)
	want := []string{"response 200", "response 201", "response 202", "response 404", "response 500"}

	for range orderRuns {
		got := make([]string, 0, len(want))
		for _, usage := range findSchemaUsages(analysis, "Pet") {
			got = append(got, usage.Context)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("usage contexts = %v, want %v", got, want)
		}
	}
}
