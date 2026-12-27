package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/erraggy/oastools/builder"
)

func analysisOf(t *testing.T, hash, spec string) *ExploreAnalysis {
	t.Helper()
	cacheAnalysis(t, hash, spec)
	analysis, ok := exploreCache.Get(hash)
	if !ok {
		t.Fatalf("analysis %q is not cached", hash)
	}
	return analysis
}

func exampleSpec(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile("../../static/examples/" + name)
	if err != nil {
		t.Fatalf("failed to read example: %v", err)
	}
	return string(content)
}

func componentNames(analysis *ExploreAnalysis) []string {
	schemas := analysis.ComponentSchemas()
	names := make([]string, 0, len(schemas))
	for _, schema := range schemas {
		names = append(names, schema.Name)
	}
	return names
}

func TestComponentSchemasAreTheNamedSchemasOnly(t *testing.T) {
	tests := []struct {
		name string
		spec string
		want []string
	}{
		{
			name: "OAS 2.0 definitions, without their properties",
			spec: exampleSpec(t, "petstore-2.0.yaml"),
			want: []string{"Error", "NewPet", "Pet"},
		},
		{
			name: "OAS 3.x component schemas, without their properties and items",
			spec: `openapi: 3.0.3
info:
  title: Named
  version: 1.0.0
paths: {}
components:
  schemas:
    Zebra:
      type: object
      properties:
        stripes:
          type: array
          items:
            type: string
    Ant:
      type: string
    Blank:
`,
			want: []string{"Ant", "Blank", "Zebra"},
		},
		{
			name: "a document with no schemas",
			spec: `openapi: 3.0.3
info:
  title: None
  version: 1.0.0
paths: {}
`,
			want: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			analysis := analysisOf(t, "component-schemas", tt.spec)
			for range orderRuns {
				if got := componentNames(analysis); !slices.Equal(got, tt.want) {
					t.Fatalf("component schemas = %v, want %v", got, tt.want)
				}
			}
			stats := computeExploreStats(analysis.ParseResult, analysis.Operations, analysis.Schemas)
			if stats.SchemaCount != len(tt.want) {
				t.Errorf("schema count = %d, want %d", stats.SchemaCount, len(tt.want))
			}
		})
	}
}

const blankSchemaSpec = `openapi: 3.0.3
info:
  title: Blank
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
                $ref: '#/components/schemas/Blank'
components:
  schemas:
    Blank:
    "":
      type: string
    Pet:
      type: object
`

// The schemas tab and a schema's detail have to render a schema written with
// no value, and one whose name is the empty string.
func TestSchemaPagesShowABlankSchemaAndAnEmptyName(t *testing.T) {
	h := newTestHandler(t)
	const hash = "blank-schema"
	cacheAnalysis(t, hash, blankSchemaSpec)

	tests := []struct {
		name   string
		handle func(context.Context, *builder.Request) builder.Response
		query  string
		want   []string
	}{
		{
			name:   "the schemas tab",
			handle: h.handleExploreSchemas,
			want:   []string{`<span class="schema-name">Blank</span>`, `<span class="schema-name">Pet</span>`, "Component Schemas (3)"},
		},
		{
			name:   "a blank schema's detail",
			handle: h.handleExploreSchemaDetail,
			query:  "&name=Blank",
			want:   []string{`<span class="schema-name">Blank</span>`, "response 200"},
		},
		{
			name:   "the detail of a schema named with the empty string",
			handle: h.handleExploreSchemaDetail,
			query:  "&name=",
			want:   []string{`<span class="schema-name"></span>`, "string"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/explore/x?h="+hash+tt.query, nil)
			rec := httptest.NewRecorder()
			if err := tt.handle(context.Background(), &builder.Request{HTTPRequest: req}).WriteTo(rec); err != nil {
				t.Fatalf("WriteTo failed: %v", err)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
			}
			for _, want := range tt.want {
				if !strings.Contains(rec.Body.String(), want) {
					t.Errorf("page does not hold %q:\n%s", want, rec.Body.String())
				}
			}
		})
	}
}

func TestSchemaDetailNeedsANameParameter(t *testing.T) {
	h := newTestHandler(t)
	const hash = "no-name"
	cacheAnalysis(t, hash, blankSchemaSpec)

	req := httptest.NewRequest(http.MethodGet, "/api/explore/schema?h="+hash, nil)
	resp := h.handleExploreSchemaDetail(context.Background(), &builder.Request{HTTPRequest: req})
	if resp.StatusCode() != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", resp.StatusCode(), http.StatusBadRequest)
	}
}

const usageSpec = `openapi: 3.0.3
info:
  title: Usages
  version: 1.0.0
paths:
  /pets:
    parameters:
      - $ref: '#/components/parameters/Shared'
      - name: like
        in: query
        schema:
          $ref: '#/components/schemas/Pet'
    get:
      parameters:
        - name: shared
          in: query
          schema:
            type: string
      requestBody:
        $ref: '#/components/requestBodies/PetBody'
      callbacks:
        changed:
          '{$request.body#/url}':
            post:
              responses:
                "204":
                  description: ok
                  content:
                    application/json:
                      schema:
                        $ref: '#/components/schemas/Callback'
      responses:
        "200":
          description: ok
          headers:
            X-Tag:
              schema:
                $ref: '#/components/schemas/Tag'
          content:
            application/json:
              schema:
                type: array
                items:
                  $ref: '#/components/schemas/Pet'
        "404":
          description: missing
          content:
            application/json:
              schema:
                allOf:
                  - $ref: '#/components/schemas/Error'
        default:
          $ref: '#/components/responses/Failure'
    post:
      parameters:
        - $ref: '#/components/parameters/Shared'
      responses:
        "201":
          description: created
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Loop'
            application/xml:
              schema:
                $ref: '#/components/schemas/Pets'
components:
  parameters:
    Shared:
      name: shared
      in: query
      schema:
        $ref: '#/components/schemas/Tag'
  requestBodies:
    PetBody:
      content:
        application/json:
          schema:
            $ref: '#/components/schemas/Pet'
  responses:
    Failure:
      description: failed
      content:
        application/json:
          schema:
            $ref: '#/components/schemas/Problem'
  schemas:
    Alias:
      $ref: '#/components/schemas/Pet'
    Callback:
      type: object
    Error:
      type: object
    Loop:
      type: object
      properties:
        next:
          $ref: '#/components/schemas/Loop'
        other:
          $ref: '#/components/schemas/Mirror'
    Mirror:
      type: object
      properties:
        back:
          $ref: '#/components/schemas/Loop'
        tag:
          $ref: '#/components/schemas/Tag'
    Pet:
      type: object
      properties:
        tag:
          $ref: '#/components/schemas/Tag'
    Pets:
      type: array
      items:
        $ref: '#/components/schemas/Pet'
    Problem:
      allOf:
        - $ref: '#/components/schemas/Error'
    Tag:
      type: string
    Unused:
      type: string
`

func TestSchemaUsagesFollowReferences(t *testing.T) {
	analysis := analysisOf(t, "usages", usageSpec)
	get := func(usageContext, through string) SchemaUsage {
		return SchemaUsage{Method: "get", PathTemplate: "/pets", Context: usageContext, Through: through}
	}
	post := func(usageContext, through string) SchemaUsage {
		return SchemaUsage{Method: "post", PathTemplate: "/pets", Context: usageContext, Through: through}
	}

	tests := []struct {
		schema string
		want   []SchemaUsage
	}{
		{
			// A shared request body, a path item's parameter, an array's
			// items, and a schema of the same response that names it.
			schema: "Pet",
			want: []SchemaUsage{
				get("request body", ""),
				get("parameter like", ""),
				get("response 200", ""),
				post("parameter like", ""),
				post("response 201", "Pets"),
			},
		},
		{
			// Through a shared parameter, which the operation's own
			// parameter of that name replaces for GET, through Pet, and
			// from a response header.
			schema: "Tag",
			want: []SchemaUsage{
				get("request body", "Pet"),
				get("parameter like", "Pet"),
				get("response 200", ""),
				post("parameter shared", ""),
				post("parameter like", "Pet"),
				post("response 201", "Loop"),
			},
		},
		{
			// An allOf member, and a shared response's schema.
			schema: "Error",
			want: []SchemaUsage{
				get("response 404", ""),
				get("response default", "Problem"),
			},
		},
		{schema: "Problem", want: []SchemaUsage{get("response default", "")}},
		{schema: "Pets", want: []SchemaUsage{post("response 201", "")}},
		{schema: "Loop", want: []SchemaUsage{post("response 201", "")}},
		{schema: "Mirror", want: []SchemaUsage{post("response 201", "Loop")}},
		// The page lists a callback's operation under its expression.
		{
			schema: "Callback",
			want: []SchemaUsage{
				{Method: "post", PathTemplate: "{$request.body#/url}", Context: "response 204"},
			},
		},
		{schema: "Alias", want: nil},
		{schema: "Unused", want: nil},
		{schema: "NoSuchSchema", want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.schema, func(t *testing.T) {
			for range orderRuns {
				if got := findSchemaUsages(analysis, tt.schema); !slices.Equal(got, tt.want) {
					t.Fatalf("usages = %+v, want %+v", got, tt.want)
				}
			}
		})
	}
}

func TestSchemaUsagesReadAReferenceExactly(t *testing.T) {
	const spec = `openapi: 3.0.3
info:
  title: Exact
  version: 1.0.0
paths:
  /deeper:
    get:
      responses:
        "200":
          description: a pointer past a component is a reference to that component
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Order/properties/Pet'
  /encoded:
    get:
      responses:
        "200":
          description: a percent-encoded pointer
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/P%65t'
  /escaped:
    get:
      responses:
        "200":
          description: a name holding a slash and a tilde
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/pkg~1Pet~0v1'
  /tilde:
    get:
      responses:
        "200":
          description: an escaped tilde before a one is not an escaped slash
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/a~01b'
  /literal:
    get:
      responses:
        "200":
          description: a name that is itself percent text
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Odd%20Name'
  /other-file:
    get:
      responses:
        "200":
          description: another document's schema of the same name
          content:
            application/json:
              schema:
                $ref: 'other.yaml#/components/schemas/Pet'
  /other-kind:
    get:
      responses:
        "200":
          description: a response of the same name
          content:
            application/json:
              schema:
                $ref: '#/components/responses/Pet'
  /unescaped:
    get:
      responses:
        "200":
          description: a slash written without its escape names no schema
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/pkg/Pet'
components:
  responses:
    Pet:
      description: not a schema
  schemas:
    Odd Name:
      type: string
    Odd%20Name:
      type: string
    Order:
      type: object
      properties:
        Pet:
          type: string
    Pet:
      type: object
    a/b:
      type: object
    a~1b:
      type: object
    pkg/Pet~v1:
      type: object
`
	analysis := analysisOf(t, "exact", spec)

	tests := []struct {
		schema string
		want   []string
	}{
		{schema: "Pet", want: []string{"/encoded"}},
		{schema: "Order", want: []string{"/deeper"}},
		{schema: "pkg/Pet~v1", want: []string{"/escaped"}},
		{schema: "Odd%20Name", want: []string{"/literal"}},
		{schema: "Odd Name", want: nil},
		{schema: "a~1b", want: []string{"/tilde"}},
		{schema: "a/b", want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.schema, func(t *testing.T) {
			var got []string
			for _, usage := range findSchemaUsages(analysis, tt.schema) {
				got = append(got, usage.PathTemplate)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("used in %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSchemaUsagesInOAS2(t *testing.T) {
	const spec = `swagger: "2.0"
info:
  title: Two
  version: 1.0.0
paths:
  /pets:
    parameters:
      - $ref: '#/parameters/PetBody'
    get:
      responses:
        "200":
          description: ok
          schema:
            type: array
            items:
              $ref: '#/definitions/Pet'
        default:
          $ref: '#/responses/Failure'
    post:
      parameters:
        - name: pet
          in: body
          schema:
            $ref: '#/definitions/Error'
      responses:
        "200":
          description: ok
parameters:
  PetBody:
    name: pet
    in: body
    schema:
      $ref: '#/definitions/Pet'
responses:
  Failure:
    description: failed
    schema:
      $ref: '#/definitions/Error'
definitions:
  Error:
    type: object
  Pet:
    type: object
`
	analysis := analysisOf(t, "usages-2", spec)

	tests := []struct {
		schema string
		want   []SchemaUsage
	}{
		{
			schema: "Pet",
			want: []SchemaUsage{
				{Method: "get", PathTemplate: "/pets", Context: "request body"},
				{Method: "get", PathTemplate: "/pets", Context: "response 200"},
			},
		},
		{
			// POST states its own body parameter, which replaces the path item's.
			schema: "Error",
			want: []SchemaUsage{
				{Method: "get", PathTemplate: "/pets", Context: "response default"},
				{Method: "post", PathTemplate: "/pets", Context: "request body"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.schema, func(t *testing.T) {
			if got := findSchemaUsages(analysis, tt.schema); !slices.Equal(got, tt.want) {
				t.Errorf("usages = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPetstoreExampleListsTheArrayResponse(t *testing.T) {
	analysis := analysisOf(t, "petstore-2", exampleSpec(t, "petstore-2.0.yaml"))
	want := SchemaUsage{Method: "get", PathTemplate: "/pets", Context: "response 200"}
	if got := findSchemaUsages(analysis, "Pet"); !slices.Contains(got, want) {
		t.Errorf("usages = %+v, want them to hold %+v", got, want)
	}
}

// A shared response, request body or parameter may carry the name of a
// schema, and is a different object.
func TestSchemaUsagesKeepKindsOfTheSameNameApart(t *testing.T) {
	const spec = `openapi: 3.0.3
info:
  title: Kinds
  version: 1.0.0
paths:
  /wrapped:
    get:
      parameters:
        - $ref: '#/components/schemas/Shared'
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Wrapper'
components:
  parameters:
    Shared:
      name: shared
      in: query
      schema:
        type: string
  responses:
    Wrapper:
      description: a response named as the schema is
      content:
        application/json:
          schema:
            $ref: '#/components/schemas/Target'
  schemas:
    Shared:
      type: string
    Target:
      type: object
    Wrapper:
      type: object
`
	analysis := analysisOf(t, "kinds", spec)

	tests := []struct {
		schema string
		want   []SchemaUsage
	}{
		// The response named Wrapper references Target; the schema does not.
		{schema: "Target", want: nil},
		{schema: "Wrapper", want: []SchemaUsage{{Method: "get", PathTemplate: "/wrapped", Context: "response 200"}}},
		// A parameters entry that references a schema is no parameter.
		{schema: "Shared", want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.schema, func(t *testing.T) {
			if got := findSchemaUsages(analysis, tt.schema); !slices.Equal(got, tt.want) {
				t.Errorf("usages = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// Shared objects that reference each other in a circle lead to no schema, and
// the search has to end.
func TestSchemaUsagesEndOnACircleOfSharedObjects(t *testing.T) {
	const spec = `openapi: 3.0.3
info:
  title: Circle
  version: 1.0.0
paths:
  /round:
    get:
      responses:
        "200":
          $ref: '#/components/responses/One'
        "201":
          description: ok
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Pet'
components:
  responses:
    One:
      $ref: '#/components/responses/Two'
    Two:
      $ref: '#/components/responses/One'
  schemas:
    Pet:
      type: object
`
	analysis := analysisOf(t, "circle", spec)
	want := []SchemaUsage{{Method: "get", PathTemplate: "/round", Context: "response 201"}}
	if got := findSchemaUsages(analysis, "Pet"); !slices.Equal(got, want) {
		t.Errorf("usages = %+v, want %+v", got, want)
	}
}
