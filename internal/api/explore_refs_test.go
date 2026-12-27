package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/parser"
	"github.com/erraggy/oastools/walker"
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
				get("query parameter like", ""),
				get("response 200", ""),
				post("query parameter like", ""),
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
				get("query parameter like", "Pet"),
				get("response 200", ""),
				post("query parameter shared", ""),
				post("query parameter like", "Pet"),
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
				if got := listedUsages(analysis, tt.schema); !slices.Equal(got, tt.want) {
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
			for _, usage := range listedUsages(analysis, tt.schema) {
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
  /bodies:
    parameters:
      - name: wrapped
        in: body
        schema:
          $ref: '#/definitions/Wrapper'
      - name: plain
        in: body
        schema:
          $ref: '#/definitions/Target'
    get:
      responses:
        "200":
          description: the path item's body parameters, the schema itself second
    post:
      parameters:
        - name: first
          in: body
          schema:
            $ref: '#/definitions/Wrapper'
        - name: second
          in: body
          schema:
            $ref: '#/definitions/Target'
        - name: plain
          in: body
          schema:
            type: string
      responses:
        "200":
          description: its own body parameters, the schema itself second
  /inherited:
    parameters:
      - name: wrapped
        in: body
        schema:
          $ref: '#/definitions/Wrapper'
    put:
      parameters:
        - name: own
          in: body
          schema:
            $ref: '#/definitions/Target'
      responses:
        "200":
          description: its own names the schema, the path item's leads to it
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
  Target:
    type: object
  Wrapper:
    type: object
    properties:
      target:
        $ref: '#/definitions/Target'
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
		{
			// A body stated in several parameters is one request body,
			// and a reference to the schema itself is the one shown.
			schema: "Target",
			want: []SchemaUsage{
				{Method: "get", PathTemplate: "/bodies", Context: "request body"},
				{Method: "post", PathTemplate: "/bodies", Context: "request body"},
				{Method: "put", PathTemplate: "/inherited", Context: "request body"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.schema, func(t *testing.T) {
			if got := listedUsages(analysis, tt.schema); !slices.Equal(got, tt.want) {
				t.Errorf("usages = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPetstoreExampleListsTheArrayResponse(t *testing.T) {
	analysis := analysisOf(t, "petstore-2", exampleSpec(t, "petstore-2.0.yaml"))
	want := SchemaUsage{Method: "get", PathTemplate: "/pets", Context: "response 200"}
	if got := listedUsages(analysis, "Pet"); !slices.Contains(got, want) {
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
			if got := listedUsages(analysis, tt.schema); !slices.Equal(got, tt.want) {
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
	if got := listedUsages(analysis, "Pet"); !slices.Equal(got, want) {
		t.Errorf("usages = %+v, want %+v", got, want)
	}
}

// listedUsages returns the usages the page lists for a schema.
func listedUsages(analysis *ExploreAnalysis, schemaName string) []SchemaUsage {
	usages, _ := findSchemaUsages(analysis, schemaName)
	return usages
}

func TestSchemaUsagesFollowSharedHeadersAndChainedParameters(t *testing.T) {
	const spec = `openapi: 3.0.3
info:
  title: Shared
  version: 1.0.0
paths:
  /direct:
    get:
      responses:
        "200":
          description: a response that references a shared header
          headers:
            X-Tag:
              $ref: '#/components/headers/Tagged'
  /nested:
    get:
      responses:
        "200":
          $ref: '#/components/responses/WithHeader'
  /chained:
    parameters:
      - $ref: '#/components/parameters/Chain'
      - $ref: '#/components/parameters/Circle'
      - $ref: '#/components/parameters/Missing'
      - $ref: '#/components/parameters/Blank'
      - $ref: '#/components/parameters/Odd'
      - name: limit
        in: query
        schema:
          $ref: '#/components/schemas/Tag'
      - name: twice
        in: query
        schema:
          type: string
      - name: twice
        in: query
        schema:
          $ref: '#/components/schemas/Tag'
    get:
      parameters:
        - name: page
          in: query
          schema:
            type: integer
      responses:
        "200":
          description: ok
    put:
      parameters:
        - name: page
          in: header
          schema:
            $ref: '#/components/schemas/Tag'
      responses:
        "200":
          description: ok
components:
  headers:
    Tagged:
      schema:
        $ref: '#/components/schemas/Tag'
    Again:
      $ref: '#/components/headers/Tagged'
  parameters:
    Chain:
      $ref: '#/components/parameters/Page'
    Page:
      name: page
      in: query
      schema:
        $ref: '#/components/schemas/Tag'
    Circle:
      $ref: '#/components/parameters/Circle'
    Blank:
    Odd:
      $ref: '#/components/schemas/Limit'
    Limit:
      name: limit
      in: query
      schema:
        $ref: '#/components/schemas/Tag'
  responses:
    WithHeader:
      description: a shared response whose header is shared too
      headers:
        X-Tag:
          $ref: '#/components/headers/Again'
  schemas:
    Limit:
      type: integer
    Tag:
      type: string
`
	analysis := analysisOf(t, "shared", spec)
	want := []SchemaUsage{
		// GET states its own query parameter named page, which replaces the
		// path item's; PUT's is a header, so both count there. Odd references
		// a schema named as a parameter is, so it is no parameter and does
		// not stand in the way of limit. The first of two parameters named
		// twice is the one that counts.
		{Method: "get", PathTemplate: "/chained", Context: "query parameter limit"},
		{Method: "put", PathTemplate: "/chained", Context: "header parameter page"},
		{Method: "put", PathTemplate: "/chained", Context: "query parameter page"},
		{Method: "put", PathTemplate: "/chained", Context: "query parameter limit"},
		{Method: "get", PathTemplate: "/direct", Context: "response 200"},
		{Method: "get", PathTemplate: "/nested", Context: "response 200"},
	}
	if got := listedUsages(analysis, "Tag"); !slices.Equal(got, want) {
		t.Errorf("usages = %+v, want %+v", got, want)
	}
}

// A reference names an object of the kind its place takes: a schema's $ref
// to a response is not a reference to anything a schema can be.
func TestSchemaUsagesIgnoreAReferenceToAnotherKind(t *testing.T) {
	const spec = `openapi: 3.0.3
info:
  title: Kind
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
                $ref: '#/components/responses/Wrapped'
components:
  responses:
    Wrapped:
      description: wraps a schema
      content:
        application/json:
          schema:
            $ref: '#/components/schemas/Pet'
  schemas:
    Pet:
      type: object
`
	analysis := analysisOf(t, "kind", spec)
	if got := listedUsages(analysis, "Pet"); got != nil {
		t.Errorf("usages = %+v, want none", got)
	}
}

// allocatedBytes returns how much memory a call allocates. A map that grows
// counts for little as a number of allocations, so the cost tests measure
// bytes.
func allocatedBytes(call func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	call()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// manyResponses is one operation whose n responses all reference one shared
// response, which names n schemas.
func manyResponses(n int) string {
	var spec strings.Builder
	spec.WriteString("openapi: 3.0.3\ninfo:\n  title: Many\n  version: 1.0.0\npaths:\n  /many:\n    get:\n      responses:\n")
	for i := range n {
		fmt.Fprintf(&spec, "        \"%d\":\n          $ref: '#/components/responses/Shared'\n", 1000+i)
	}
	spec.WriteString("components:\n  responses:\n    Shared:\n      description: shared\n      content:\n        application/json:\n          schema:\n            allOf:\n")
	for i := range n {
		fmt.Fprintf(&spec, "              - $ref: '#/components/schemas/S%d'\n", i)
	}
	spec.WriteString("  schemas:\n    Lone:\n      type: string\n")
	for i := range n {
		fmt.Fprintf(&spec, "    S%d:\n      type: object\n      properties:\n        next:\n          $ref: '#/components/schemas/S%d'\n", i, (i+1)%n)
	}
	return spec.String()
}

// The search for one schema's usages reads each reference a bounded number of
// times, so a document four times the size costs about four times as much. A
// search that worked out, per response, every schema the response leads to
// cost sixteen times as much, and minutes for a document under the upload
// limit.
func TestSchemaUsagesCostGrowsWithTheDocument(t *testing.T) {
	cost := func(n int) uint64 {
		analysis := analysisOf(t, fmt.Sprintf("many-%d", n), manyResponses(n))
		listedUsages(analysis, "Lone") // reads the document's references once
		return allocatedBytes(func() {
			listedUsages(analysis, "Lone")
			listedUsages(analysis, "S0")
		})
	}
	small, large := cost(100), cost(400)
	if large > 8*small {
		t.Errorf("400 responses cost %d bytes and 100 cost %d: more than 8 times as much", large, small)
	}
}

func TestSchemaUsagesListedAreCapped(t *testing.T) {
	const n = maxShownUsages + 50
	analysis := analysisOf(t, "capped", manyResponses(n))

	usages, omitted := findSchemaUsages(analysis, "S0")
	if len(usages) != maxShownUsages || omitted != 50 {
		t.Errorf("listed %d and omitted %d, want %d and 50", len(usages), omitted, maxShownUsages)
	}
	if first := (SchemaUsage{Method: "get", PathTemplate: "/many", Context: "response 1000"}); usages[0] != first {
		t.Errorf("first usage = %+v, want %+v", usages[0], first)
	}

	h := newTestHandler(t)
	req := httptest.NewRequest(http.MethodGet, "/api/explore/schema?h=capped&name=S0", nil)
	rec := httptest.NewRecorder()
	if err := h.handleExploreSchemaDetail(context.Background(), &builder.Request{HTTPRequest: req}).WriteTo(rec); err != nil {
		t.Fatalf("WriteTo failed: %v", err)
	}
	if want := "and 50 more"; !strings.Contains(rec.Body.String(), want) {
		t.Errorf("schema detail does not say %q", want)
	}
}

func TestSchemaUsagesNameTheFirstSchemaOnTheWay(t *testing.T) {
	const spec = `openapi: 3.0.3
info:
  title: Through
  version: 1.0.0
paths:
  /both-ways:
    get:
      responses:
        "200":
          description: the schema itself, after a schema that leads to it
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Zed'
            application/xml:
              schema:
                $ref: '#/components/schemas/Target'
  /shared:
    get:
      responses:
        "200":
          $ref: '#/components/responses/Outer'
  /two:
    get:
      responses:
        "200":
          description: two schemas that lead to it, the later in name first
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Zed'
            application/xml:
              schema:
                $ref: '#/components/schemas/Abe'
  /wrong-kind:
    parameters:
      - name: shared
        in: query
        schema:
          $ref: '#/components/schemas/Target'
    get:
      parameters:
        - $ref: '#/components/schemas/Shared'
      responses:
        "200":
          description: ok
components:
  parameters:
    Shared:
      name: shared
      in: query
      schema:
        type: string
  responses:
    Outer:
      $ref: '#/components/responses/Inner'
    Inner:
      description: a shared response reached through another
      content:
        application/json:
          schema:
            oneOf:
              - $ref: '#/components/schemas/Zed'
              - $ref: '#/components/schemas/Abe'
  schemas:
    Abe:
      type: object
      properties:
        target:
          $ref: '#/components/schemas/Target'
    Shared:
      type: string
    Target:
      type: object
    Zed:
      type: object
      properties:
        target:
          $ref: '#/components/schemas/Target'
`
	analysis := analysisOf(t, "through", spec)
	want := []SchemaUsage{
		{Method: "get", PathTemplate: "/both-ways", Context: "response 200"},
		{Method: "get", PathTemplate: "/shared", Context: "response 200", Through: "Abe"},
		{Method: "get", PathTemplate: "/two", Context: "response 200", Through: "Abe"},
		// The operation's entry references a schema, so it is no parameter
		// and does not replace the path item's parameter of that name.
		{Method: "get", PathTemplate: "/wrong-kind", Context: "query parameter shared"},
	}
	for range orderRuns {
		if got := listedUsages(analysis, "Target"); !slices.Equal(got, want) {
			t.Fatalf("usages = %+v, want %+v", got, want)
		}
	}
}

// manyItemParameters is one path item with n parameters, each a usage of
// Pet, and n operations that inherit them (OAS 3.2 additionalOperations).
func manyItemParameters(n int) string {
	return itemParameters(n, "")
}

// itemParameters is manyItemParameters with something more written in each
// operation.
func itemParameters(n int, inOperation string) string {
	var spec strings.Builder
	spec.WriteString("openapi: 3.2.0\ninfo:\n  title: Many\n  version: 1.0.0\npaths:\n  /many:\n    parameters:\n")
	for i := range n {
		fmt.Fprintf(&spec, "      - name: p%d\n        in: query\n        schema:\n          $ref: '#/components/schemas/Pet'\n", i)
	}
	spec.WriteString("    additionalOperations:\n")
	for i := range n {
		fmt.Fprintf(&spec, "      M%d:\n%s        responses:\n          \"200\":\n            description: ok\n", i, inOperation)
	}
	spec.WriteString("components:\n  schemas:\n    Pet:\n      type: object\n")
	return spec.String()
}

// manyChainedParameters is one operation with n parameter entries, each
// entering a chain of n shared parameters at its start.
func manyChainedParameters(n int) string {
	var spec strings.Builder
	spec.WriteString("openapi: 3.0.3\ninfo:\n  title: Many\n  version: 1.0.0\npaths:\n  /many:\n    get:\n      parameters:\n")
	for range n {
		spec.WriteString("        - $ref: '#/components/parameters/P0'\n")
	}
	spec.WriteString("      responses:\n        \"200\":\n          description: ok\ncomponents:\n  parameters:\n")
	for i := range n - 1 {
		fmt.Fprintf(&spec, "    P%d:\n      $ref: '#/components/parameters/P%d'\n", i, i+1)
	}
	fmt.Fprintf(&spec, "    P%d:\n      name: last\n      in: query\n      schema:\n        $ref: '#/components/schemas/Pet'\n", n-1)
	spec.WriteString("  schemas:\n    Pet:\n      type: object\n")
	return spec.String()
}

// What a path item's parameters mean for a schema is worked out once for the
// path item, not once for each operation under it, and a chain of shared
// parameters is followed once, not once for each entry that enters it. Each
// was the number of operations, or entries, times as much work.
func TestSchemaUsagesCostOfParametersGrowsWithTheDocument(t *testing.T) {
	shapes := []struct {
		name string
		spec func(int) string
	}{
		{name: "a path item's parameters under many operations", spec: manyItemParameters},
		{name: "many entries into one chain of shared parameters", spec: manyChainedParameters},
	}

	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			cost := func(n int) uint64 {
				analysis := analysisOf(t, "many-parameters", shape.spec(n))
				// Reading the document's references is counted too.
				return allocatedBytes(func() { listedUsages(analysis, "Pet") })
			}
			small, large := cost(100), cost(400)
			if large > 8*small {
				t.Errorf("400 cost %d bytes and 100 cost %d: more than 8 times as much", large, small)
			}
		})
	}
}

func TestSchemaUsagesCountEveryInheritedParameter(t *testing.T) {
	const n = 30
	analysis := analysisOf(t, "inherited", manyItemParameters(n))
	usages, omitted := findSchemaUsages(analysis, "Pet")
	if len(usages) != maxShownUsages || omitted != n*n-maxShownUsages {
		t.Errorf("listed %d and omitted %d, want %d and %d", len(usages), omitted, maxShownUsages, n*n-maxShownUsages)
	}
	// Operations in order of method name, each with the parameters in the
	// order the path item lists them.
	want := []SchemaUsage{
		{Method: "M0", PathTemplate: "/many", Context: "query parameter p0"},
		{Method: "M0", PathTemplate: "/many", Context: "query parameter p1"},
	}
	if !slices.Equal(usages[:2], want) {
		t.Errorf("first usages = %+v, want %+v", usages[:2], want)
	}

	// Each operation states its own p0 and p1, which use no schema, so it
	// keeps the other 28 of the path item's.
	const ownParameters = `        parameters:
          - name: p0
            in: query
            schema:
              type: string
          - name: p1
            in: query
            schema:
              type: string
          - name: p1
            in: header
            schema:
              type: string
`
	analysis = analysisOf(t, "replaced", itemParameters(n, ownParameters))
	usages, omitted = findSchemaUsages(analysis, "Pet")
	if len(usages) != maxShownUsages || omitted != n*(n-2)-maxShownUsages {
		t.Errorf("listed %d and omitted %d, want %d and %d", len(usages), omitted, maxShownUsages, n*(n-2)-maxShownUsages)
	}
	if first := (SchemaUsage{Method: "M0", PathTemplate: "/many", Context: "query parameter p2"}); usages[0] != first {
		t.Errorf("first usage = %+v, want %+v", usages[0], first)
	}
}

// A shared parameter's name is read once however many entries stand for it.
// Comparing a long name again for each entry allocates nothing and is the
// number of entries times its length in steps, so this test measures time,
// with a wide margin.
func TestSharedParameterNameIsReadOnce(t *testing.T) {
	const entries = 50000
	shared := &parser.Parameter{Name: strings.Repeat("n", 8<<20), In: "query"}
	g := newRefGraph(nil)
	g.pointers = map[string]refKind{"#/components/parameters/": refParameter}
	g.parameters = map[string]*parser.Parameter{"P": shared}
	g.numberComponents()
	g.resolveSharedParameters()

	entry := &parser.Parameter{Ref: "#/components/parameters/P"}
	op := &parser.Operation{Parameters: slices.Repeat([]*parser.Parameter{entry}, entries)}
	item := &parser.PathItem{Parameters: op.Parameters}
	g.itemOf[op] = item
	operations := []*walker.OperationInfo{{Operation: op, Method: "get", PathTemplate: "/many"}}

	start := time.Now()
	listed, omitted := g.usages(operations, "Pet", maxShownUsages)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("%d entries for one shared parameter took %v", entries, took)
	}
	if len(listed) != 0 || omitted != 0 {
		t.Errorf("listed %d and omitted %d usages of a schema nothing references", len(listed), omitted)
	}
}

// A YAML alias gives every place that uses it the same text, so a document
// can repeat a name or a reference of any length at the cost of a few bytes
// each. Such a text is read once: reading it again at each place is the number
// of places times its length in steps and allocates nothing, so this test
// measures time, with a wide margin.
func TestARepeatedLongTextIsReadOnce(t *testing.T) {
	const places = 20000
	long := strings.Repeat("n", 8<<20)
	toSchema := "#/components/schemas/" + long
	toParameter := "#/components/parameters/" + long

	// Parameters of their own that share a name, and name the schema by a
	// shared reference; then entries that share a reference to one parameter.
	// A few short names come first: a lookup among a handful of names
	// compares them where they lie and reads none.
	parameters := make([]*parser.Parameter, 0, 20+2*places)
	for i := range 20 {
		parameters = append(parameters, &parser.Parameter{Name: fmt.Sprintf("p%d", i), In: "query"})
	}
	for range places {
		parameters = append(parameters, &parser.Parameter{
			Name: long, In: "query", Schema: &parser.Schema{Ref: toSchema},
		})
	}
	for range places {
		parameters = append(parameters, &parser.Parameter{Ref: toParameter})
	}
	item := &parser.PathItem{
		Parameters: parameters,
		Get: &parser.Operation{
			Parameters: parameters,
			Responses:  &parser.Responses{Codes: map[string]*parser.Response{"200": {Description: "ok"}}},
		},
	}
	result := &parser.ParseResult{
		Version:    "3.0.3",
		OASVersion: parser.OASVersion303,
		Document: &parser.OAS3Document{
			OpenAPI:    "3.0.3",
			OASVersion: parser.OASVersion303,
			Info:       &parser.Info{Title: "Repeated", Version: "1"},
			Paths:      parser.Paths{"/many": item},
			Components: &parser.Components{
				Schemas:    map[string]*parser.Schema{long: {Type: "object"}},
				Parameters: map[string]*parser.Parameter{long: {Name: "other", In: "query", Schema: &parser.Schema{Ref: toSchema}}},
			},
		},
	}
	// Short names among the shared parameters too, for the same reason.
	for i := range 20 {
		name := fmt.Sprintf("P%d", i)
		result.Document.(*parser.OAS3Document).Components.Parameters[name] = &parser.Parameter{Name: name, In: "query"}
	}
	operations := []*walker.OperationInfo{{Operation: item.Get, Method: "get", PathTemplate: "/many"}}

	start := time.Now()
	g := newRefGraph(result)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("reading the references of %d places took %v", 2*places, took)
	}
	start = time.Now()
	listed, omitted := g.usages(operations, long, maxShownUsages)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("finding the usages in %d places took %v", 2*places, took)
	}
	// The operation states every one of its path item's parameters again.
	if len(listed) != maxShownUsages || omitted != 2*places-maxShownUsages {
		t.Errorf("listed %d and omitted %d, want %d and %d", len(listed), omitted, maxShownUsages, 2*places-maxShownUsages)
	}

	// Requests share the graph, so a reference none of them met while it
	// was built is read without being kept.
	kept := len(g.read)
	if _, ok := g.target("#/components/schemas/Unseen"); ok || len(g.read) != kept {
		t.Errorf("a reference read for a request was found (%t) or kept (%d, was %d)", ok, len(g.read), kept)
	}
}

// A reference that leads nowhere still leads nowhere the second time its text
// is met, which a YAML alias arranges.
func TestSchemaUsagesReadARepeatedDanglingReferenceAlike(t *testing.T) {
	spec := `openapi: 3.0.3
info:
  title: Dangling
  version: 1.0.0
x-missing: &missing '#/components/schemas/Missing'
paths:
  /pets:
    get:
      parameters:
        - name: a
          in: query
          schema:
            $ref: *missing
        - name: b
          in: query
          schema:
            $ref: *missing
      responses:
        "200":
          description: ok
components:
  schemas:
    Pet:
      type: object
`
	analysis := analysisOf(t, "dangling", spec)
	if got := listedUsages(analysis, "Pet"); len(got) != 0 {
		t.Errorf("usages = %+v, want none", got)
	}
}

// A chain of shared parameters is followed once however many of its members
// are asked about. Following it from each member anew is the square of its
// length in steps, which at this length is minutes and allocates little, so
// this test measures time, with a wide margin.
func TestSharedParameterChainIsFollowedOnce(t *testing.T) {
	const n = 40000
	g := newRefGraph(nil)
	g.pointers = map[string]refKind{"#/components/parameters/": refParameter}
	g.parameters = make(map[string]*parser.Parameter, n)
	for i := range n - 1 {
		g.parameters[fmt.Sprintf("P%d", i)] = &parser.Parameter{Ref: fmt.Sprintf("#/components/parameters/P%d", i+1)}
	}
	last := &parser.Parameter{Name: "last", In: "query"}
	g.parameters[fmt.Sprintf("P%d", n-1)] = last
	g.numberComponents()

	start := time.Now()
	g.resolveSharedParameters()
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("following a chain of %d shared parameters took %v", n, took)
	}
	for _, name := range []string{"P0", fmt.Sprintf("P%d", n/2), fmt.Sprintf("P%d", n-1)} {
		if g.sharedParameter[g.targetOf[namedTarget{refParameter, name}]] != last {
			t.Errorf("%s does not stand for the last parameter of the chain", name)
		}
	}
}

// A usage row repeats the path, the place and the schema on the way, so a
// name of any length would be repeated on every row.
func TestSchemaUsagesShortenALongName(t *testing.T) {
	long := strings.Repeat("é", 300)
	spec := `openapi: 3.0.3
info:
  title: Long
  version: 1.0.0
paths:
  /` + long + `:
    get:
      parameters:
        - name: ` + long + `
          in: query
          schema:
            $ref: '#/components/schemas/` + long + `'
      responses:
        ` + long + `:
          description: a status code of any length
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Pet'
components:
  schemas:
    ` + long + `:
      $ref: '#/components/schemas/Pet'
    Pet:
      type: object
`
	analysis := analysisOf(t, "long", spec)
	short := strings.Repeat("é", maxShownNameRunes) + "…"
	path := "/" + strings.Repeat("é", maxShownNameRunes-1) + "…"
	want := []SchemaUsage{
		{Method: "get", PathTemplate: path, Context: "query parameter " + short, Through: short},
		{Method: "get", PathTemplate: path, Context: "response " + short},
	}
	if got := listedUsages(analysis, "Pet"); !slices.Equal(got, want) {
		t.Errorf("usages = %+v, want %+v", got, want)
	}

	// A method of OAS 3.2 and a parameter's location are of any length too.
	spec = `openapi: 3.2.0
info:
  title: Long
  version: 1.0.0
paths:
  /pets:
    additionalOperations:
      ` + long + `:
        parameters:
          - name: where
            in: ` + long + `
            schema:
              $ref: '#/components/schemas/Pet'
        responses:
          "200":
            description: ok
components:
  schemas:
    Pet:
      type: object
`
	analysis = analysisOf(t, "long-method", spec)
	want = []SchemaUsage{{Method: short, PathTemplate: "/pets", Context: short + " parameter where"}}
	if got := listedUsages(analysis, "Pet"); !slices.Equal(got, want) {
		t.Errorf("usages = %+v, want %+v", got, want)
	}
}
