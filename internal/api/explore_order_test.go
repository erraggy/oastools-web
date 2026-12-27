package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/erraggy/oastools/builder"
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

func usagesOf(t *testing.T, spec, schemaName string) []SchemaUsage {
	t.Helper()
	parseResult, err := parser.ParseWithOptions(parser.WithBytes([]byte(spec)))
	if err != nil {
		t.Fatalf("failed to parse test spec: %v", err)
	}
	operations, err := walker.CollectOperations(parseResult)
	if err != nil {
		t.Fatalf("failed to collect operations: %v", err)
	}
	return findSchemaUsages(&ExploreAnalysis{ParseResult: parseResult, Operations: operations}, schemaName)
}

func TestSchemaUsages(t *testing.T) {
	tests := []struct {
		name string
		spec string
		want []SchemaUsage
	}{
		{
			name: "a media type written with no value is passed over",
			spec: `openapi: 3.0.3
info:
  title: Blank
  version: 1.0.0
paths:
  /pets:
    post:
      requestBody:
        content:
          application/json:
          application/xml:
            schema:
              $ref: '#/components/schemas/Pet'
      responses:
        "200":
          description: ok
          content:
            application/json:
            application/xml:
              schema:
                $ref: '#/components/schemas/Pet'
        default:
          description: other
          content:
            application/json:
components:
  schemas:
    Pet:
      type: object
`,
			want: []SchemaUsage{
				{Method: "post", PathTemplate: "/pets", Context: "request body"},
				{Method: "post", PathTemplate: "/pets", Context: "response 200"},
			},
		},
		{
			name: "the default response is searched, after the status codes",
			spec: `openapi: 3.0.3
info:
  title: Default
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
        default:
          description: other
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Pet'
components:
  schemas:
    Pet:
      type: object
`,
			want: []SchemaUsage{
				{Method: "get", PathTemplate: "/pets", Context: "response 200"},
				{Method: "get", PathTemplate: "/pets", Context: "response default"},
			},
		},
		{
			name: "a parameter outside the body is a usage of its own, and an operation needs no responses",
			spec: `openapi: 3.0.3
info:
  title: Elsewhere
  version: 1.0.0
paths:
  /pets:
    get:
      parameters:
        - name: like
          in: query
          schema:
            $ref: '#/components/schemas/Pet'
components:
  schemas:
    Pet:
      type: object
`,
			want: []SchemaUsage{
				{Method: "get", PathTemplate: "/pets", Context: "parameter like"},
			},
		},
		{
			name: "one schema under two media types is one usage",
			spec: `openapi: 3.0.3
info:
  title: Twice
  version: 1.0.0
paths:
  /pets:
    post:
      requestBody:
        content:
          application/json:
            schema:
              $ref: '#/components/schemas/Pet'
          application/xml:
            schema:
              $ref: '#/components/schemas/Pet'
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Pet'
            application/xml:
              schema:
                $ref: '#/components/schemas/Pet'
components:
  schemas:
    Pet:
      type: object
`,
			want: []SchemaUsage{
				{Method: "post", PathTemplate: "/pets", Context: "request body"},
				{Method: "post", PathTemplate: "/pets", Context: "response 200"},
			},
		},
		{
			name: "an OAS 2.0 body parameter and response schema are searched",
			spec: `swagger: "2.0"
info:
  title: Two
  version: 1.0.0
paths:
  /pets:
    post:
      parameters:
        - name: pet
          in: body
          schema:
            $ref: '#/definitions/Pet'
      responses:
        "200":
          description: ok
          schema:
            $ref: '#/definitions/Pet'
        default:
          description: other
          schema:
            $ref: '#/definitions/Pet'
definitions:
  Pet:
    type: object
`,
			want: []SchemaUsage{
				{Method: "post", PathTemplate: "/pets", Context: "request body"},
				{Method: "post", PathTemplate: "/pets", Context: "response 200"},
				{Method: "post", PathTemplate: "/pets", Context: "response default"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := usagesOf(t, tt.spec, "Pet")
			if !slices.Equal(got, tt.want) {
				t.Errorf("usages = %+v, want %+v", got, tt.want)
			}
		})
	}
}

const blankMediaTypeSpec = `openapi: 3.0.3
info:
  title: Blank
  version: 1.0.0
paths:
  /pets:
    post:
      requestBody:
        content:
          application/json:
          application/xml:
            schema:
              $ref: '#/components/schemas/Pet'
      responses:
        "200":
          description: ok
          content:
            text/plain:
            application/xml:
              schema:
                $ref: '#/components/schemas/Pet'
        default:
          description: other
          content:
            text/csv:
components:
  schemas:
    Pet:
      type: object
`

// A media type written with no value is a nil entry of the content map, and
// the operation detail has to list it without reading a schema from it.
func TestOperationDetailShowsAMediaTypeWrittenWithNoValue(t *testing.T) {
	h := newTestHandler(t)
	parseResult, err := parser.ParseWithOptions(parser.WithBytes([]byte(blankMediaTypeSpec)))
	if err != nil {
		t.Fatalf("failed to parse test spec: %v", err)
	}
	operations, err := walker.CollectOperations(parseResult)
	if err != nil {
		t.Fatalf("failed to collect operations: %v", err)
	}
	const hash = "blank-media-type"
	exploreCache.Set(hash, &ExploreAnalysis{Hash: hash, ParseResult: parseResult, Operations: operations})
	t.Cleanup(func() { exploreCache.Delete(hash) })

	req := httptest.NewRequest(http.MethodGet, "/api/explore/operation?h="+hash+"&path=/pets&method=post", nil)
	resp := h.handleExploreOperationDetail(context.Background(), &builder.Request{HTTPRequest: req})
	rec := httptest.NewRecorder()
	if err := resp.WriteTo(rec); err != nil {
		t.Fatalf("WriteTo failed: %v", err)
	}

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"application/json", "application/xml", "Pet"} {
		if !strings.Contains(body, want) {
			t.Errorf("operation detail does not mention %q", want)
		}
	}
}

const blankEntriesSpec = `openapi: 3.0.3
info:
  title: Blank
  version: 1.0.0
paths:
  /pets:
    get:
      parameters:
        -
        - name: limit
          in: query
          schema:
            type: integer
      responses:
        "200":
          description: ok
components:
  schemas:
    Pet:
      type: object
      properties:
        unwritten:
        name:
          type: string
`

// cacheAnalysis stores the analysis of spec for the detail handlers to read.
func cacheAnalysis(t *testing.T, hash, spec string) {
	t.Helper()
	parseResult, err := parser.ParseWithOptions(parser.WithBytes([]byte(spec)))
	if err != nil {
		t.Fatalf("failed to parse test spec: %v", err)
	}
	operations, err := walker.CollectOperations(parseResult)
	if err != nil {
		t.Fatalf("failed to collect operations: %v", err)
	}
	schemas, err := walker.CollectSchemas(parseResult)
	if err != nil {
		t.Fatalf("failed to collect schemas: %v", err)
	}
	exploreCache.Set(hash, &ExploreAnalysis{Hash: hash, ParseResult: parseResult, Operations: operations, Schemas: schemas})
	t.Cleanup(func() { exploreCache.Delete(hash) })
}

// A list entry or a property written with no value is a nil entry, and a
// detail has to render the entries beside it.
func TestDetailsShowWhatStandsBesideABlankEntry(t *testing.T) {
	h := newTestHandler(t)
	const hash = "blank-entries"
	cacheAnalysis(t, hash, blankEntriesSpec)

	tests := []struct {
		name   string
		handle func(context.Context, *builder.Request) builder.Response
		query  string
		want   []string
	}{
		{
			name:   "a blank parameter",
			handle: h.handleExploreOperationDetail,
			query:  "path=/pets&method=get",
			want:   []string{"<code>limit</code>"},
		},
		{
			name:   "a blank property",
			handle: h.handleExploreSchemaDetail,
			query:  "name=Pet",
			want:   []string{"<code>unwritten</code>", "<code>name</code>"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/explore/detail?h="+hash+"&"+tt.query, nil)
			rec := httptest.NewRecorder()
			if err := tt.handle(context.Background(), &builder.Request{HTTPRequest: req}).WriteTo(rec); err != nil {
				t.Fatalf("WriteTo failed: %v", err)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
			}
			for _, want := range tt.want {
				if !strings.Contains(rec.Body.String(), want) {
					t.Errorf("detail does not hold %q", want)
				}
			}
		})
	}
}
