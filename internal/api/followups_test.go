package api

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/erraggy/oastools-web/internal/config"
	"github.com/erraggy/oastools/converter"
	"github.com/erraggy/oastools/parser"
	"go.yaml.in/yaml/v4"
)

// joinRequest builds a join request from documents and optional overlay files.
func joinRequest(t *testing.T, specs []string, files, fields map[string]string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	write := func(field, name, content string) {
		part, err := w.CreateFormFile(field, name)
		if err != nil {
			t.Fatalf("create form file: %v", err)
		}
		if _, err := part.Write([]byte(content)); err != nil {
			t.Fatalf("write form file: %v", err)
		}
	}
	for i, spec := range specs {
		write("specs", fmt.Sprintf("spec%d.yaml", i), spec)
	}
	for field, content := range files {
		write(field, field+".yaml", content)
	}
	for key, value := range fields {
		if err := w.WriteField(key, value); err != nil {
			t.Fatalf("write field: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/join", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("parse form: %v", err)
	}
	return req
}

const titleOverlay = `overlay: "1.0.0"
info:
  title: Retitle
  version: "1.0.0"
actions:
  - target: $.info
    update:
      title: TITLE
`

func TestJoinAppliesTheUploadedOverlays(t *testing.T) {
	h := minimalHandler(t)
	stock := strings.Replace(joinStock, "PATH", "/stock", 1)
	specs := []string{joinProducts, stock}
	fields := map[string]string{"strategy": "rename"}

	join := func(files map[string]string) (int, any) {
		resp := h.handleJoin(context.Background(), createHandlerRequest(joinRequest(t, specs, files, fields)))
		return resp.StatusCode(), resp.Body()
	}

	t.Run("the post-join overlay changes the result", func(t *testing.T) {
		status, body := join(map[string]string{"postOverlay": strings.Replace(titleOverlay, "TITLE", "Joined by overlay", 1)})
		if status != http.StatusOK {
			t.Fatalf("status %d: %v", status, body)
		}
		if result := body.(JoinResponse).Result; !strings.Contains(result, "title: Joined by overlay") {
			t.Errorf("the post-join overlay was not applied:\n%s", result)
		}
	})

	t.Run("the pre-join overlay changes every document before the join", func(t *testing.T) {
		// Both documents declare Product; removing it from each leaves nothing
		// to collide, so no schema is renamed.
		const dropProduct = `overlay: "1.0.0"
info:
  title: Drop
  version: "1.0.0"
actions:
  - target: $.components.schemas.Product
    remove: true
`
		status, body := join(map[string]string{"preOverlay": dropProduct})
		if status != http.StatusOK {
			t.Fatalf("status %d: %v", status, body)
		}
		resp := body.(JoinResponse)
		if strings.Contains(resp.Result, "quantity:") || strings.Contains(resp.Result, "name:") {
			t.Errorf("the pre-join overlay was not applied to both documents:\n%s", resp.Result)
		}
		if resp.CollisionCount != 0 {
			t.Errorf("collisions %d, want 0 once both Product schemas are removed", resp.CollisionCount)
		}
	})

	t.Run("an overlay that cannot be read is refused", func(t *testing.T) {
		for _, field := range []string{"preOverlay", "postOverlay"} {
			status, body := join(map[string]string{field: "{{{{not an overlay"})
			if status != http.StatusBadRequest {
				t.Errorf("%s: status %d, want 400: %v", field, status, body)
			}
		}
	})

	t.Run("an empty upload is no overlay", func(t *testing.T) {
		status, body := join(map[string]string{"preOverlay": "", "postOverlay": ""})
		if status != http.StatusOK {
			t.Fatalf("status %d: %v", status, body)
		}
	})
}

// The joiner counts a collision of responses, parameters and the other
// component maps and reports nothing (oastools #797), so the page names them.
func TestJoinNamesTheComponentsItKeptTheFirstOf(t *testing.T) {
	h, err := NewHandler(config.Load(), "test")
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	t.Cleanup(h.Stop)

	const response = `
  responses:
    NotFound:
      description: DESCRIPTION
`
	first := joinProducts + strings.Replace(response, "DESCRIPTION", "no such product", 1)
	second := strings.Replace(joinStock, "PATH", "/stock", 1) + strings.Replace(response, "DESCRIPTION", "nothing in stock", 1)

	run := func(specs []string, fields map[string]string, html bool) (JoinResponse, string) {
		req := joinRequest(t, specs, nil, fields)
		if html {
			req.Header.Set("HX-Request", "true")
		}
		resp := h.handleJoin(context.Background(), createHandlerRequest(req))
		rec := httptest.NewRecorder()
		if err := resp.WriteTo(rec); err != nil {
			t.Fatalf("write response: %v", err)
		}
		body, _ := resp.Body().(JoinResponse)
		return body, rec.Body.String()
	}
	mentions := func(warnings []string) bool {
		for _, w := range warnings {
			if strings.Contains(w, "components.responses") && strings.Contains(w, "NotFound") &&
				strings.Contains(w, "spec0.yaml") && strings.Contains(w, "spec1.yaml") {
				return true
			}
		}
		return false
	}

	for _, strategy := range []string{"rename", "first"} {
		fields := map[string]string{"strategy": strategy, "schemaStrategy": "rename"}
		body, _ := run([]string{first, second}, fields, false)
		if !mentions(body.Warnings) {
			t.Errorf("%s: no warning names the response kept from the first document: %v", strategy, body.Warnings)
		}
		_, page := run([]string{first, second}, fields, true)
		if strings.Contains(page, "No issues occurred") {
			t.Errorf("%s: the page says no issues occurred though a response was dropped", strategy)
		}
		if !strings.Contains(page, "NotFound") {
			t.Errorf("%s: the page does not name the response", strategy)
		}
	}

	t.Run("nothing is added when no component collides", func(t *testing.T) {
		body, _ := run([]string{first, strings.Replace(joinStock, "PATH", "/stock", 1)},
			map[string]string{"strategy": "rename"}, false)
		if mentions(body.Warnings) {
			t.Errorf("a warning names a response only one document declares: %v", body.Warnings)
		}
	})

	t.Run("OAS 2.0 root maps are covered", func(t *testing.T) {
		doc := func(title, path, description string) string {
			return `swagger: "2.0"
info:
  title: ` + title + `
  version: "1.0.0"
paths:
  ` + path + `:
    get:
      responses:
        "200":
          description: OK
parameters:
  limit:
    name: limit
    in: query
    type: integer
    description: ` + description + `
`
		}
		body, _ := run([]string{doc("A", "/a", "first"), doc("B", "/b", "second")}, map[string]string{"strategy": "first"}, false)
		found := false
		for _, w := range body.Warnings {
			if strings.Contains(w, "parameters") && strings.Contains(w, "limit") {
				found = true
			}
		}
		if !found {
			t.Errorf("no warning names the OAS 2.0 parameter kept from the first document: %v", body.Warnings)
		}
	})
}

func TestOverlayResultKeepsTheDocumentInItsUsualOrder(t *testing.T) {
	h := minimalHandler(t)
	spec := convertSource30 + `components:
  schemas:
    Thing:
      type: object
`
	req := createMultipartRequestWithFields(t, "/api/overlay",
		map[string][]byte{"spec": []byte(spec), "overlay": []byte(strings.Replace(titleOverlay, "TITLE", "Changed", 1))}, nil)
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("parse form: %v", err)
	}
	resp := h.handleOverlay(context.Background(), createHandlerRequest(req))
	body, ok := resp.Body().(OverlayResponse)
	if !ok {
		t.Fatalf("status %d, body is not an OverlayResponse", resp.StatusCode())
	}
	if !strings.Contains(body.Result, "title: Changed") {
		t.Fatalf("the overlay was not applied:\n%s", body.Result)
	}
	at := func(key string) int { return strings.Index(body.Result, "\n"+key+":") }
	if !strings.HasPrefix(body.Result, "openapi:") {
		t.Errorf("the result does not start with the openapi field:\n%s", body.Result)
	}
	if at("info") >= at("paths") || at("paths") >= at("components") {
		t.Errorf("want info, paths, components in that order:\n%s", body.Result)
	}
}

// A result over the limit is not reordered, and the response says so.
func TestALargeOverlayResultKeepsItsSortedKeys(t *testing.T) {
	h := newTestHandler(t)
	run := func(padding int) OverlayResponse {
		spec := convertSource30 + "x-padding: " + strings.Repeat("a", padding) + "\n"
		req := createMultipartRequestWithFields(t, "/api/overlay",
			map[string][]byte{"spec": []byte(spec), "overlay": []byte(strings.Replace(titleOverlay, "TITLE", "Changed", 1))}, nil)
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		body, ok := h.handleOverlay(context.Background(), createHandlerRequest(req)).Body().(OverlayResponse)
		if !ok {
			t.Fatal("body is not an OverlayResponse")
		}
		return body
	}
	small := run(100)
	if small.KeysSorted || !strings.HasPrefix(small.Result, "openapi:") {
		t.Errorf("a small result: keysSorted %v, starts %q", small.KeysSorted, small.Result[:20])
	}
	large := run(maxReorderBytes)
	if !large.KeysSorted || !strings.HasPrefix(large.Result, "info:") {
		t.Errorf("a large result: keysSorted %v, starts %q", large.KeysSorted, large.Result[:20])
	}
	page := h.renderHTML("overlay-result.html", large)
	if html, _ := page.Body().(string); !strings.Contains(html, "alphabetical order") {
		t.Error("the page does not say the keys are in alphabetical order")
	}
	page = h.renderHTML("overlay-result.html", small)
	if html, _ := page.Body().(string); strings.Contains(html, "alphabetical order") {
		t.Error("the page says the keys of a small result are in alphabetical order")
	}
}

func TestConvertStrictRefusalNamesTheIssues(t *testing.T) {
	h, err := NewHandler(config.Load(), "test")
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	t.Cleanup(h.Stop)
	lossy := `openapi: "3.1.0"
info:
  title: Test API
  version: "1.0.0"
paths: {}
webhooks:
  ping:
    post:
      responses:
        "200":
          description: OK
`
	run := func(html bool) (any, string) {
		req := createMultipartRequestWithFields(t, "/api/convert", map[string][]byte{"spec": []byte(lossy)},
			map[string]string{"target": "2.0", "strict": "on"})
		if html {
			req.Header.Set("HX-Request", "true")
		}
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		resp := h.handleConvert(context.Background(), createHandlerRequest(req))
		if resp.StatusCode() != http.StatusUnprocessableEntity {
			t.Fatalf("status %d, want 422", resp.StatusCode())
		}
		rec := httptest.NewRecorder()
		if err := resp.WriteTo(rec); err != nil {
			t.Fatalf("write response: %v", err)
		}
		return resp.Body(), rec.Body.String()
	}

	body, _ := run(false)
	details := body.(ErrorResponse).Error.Details
	if len(details) == 0 {
		t.Fatal("the refusal names no issue")
	}
	named := false
	for _, d := range details {
		if strings.Contains(d.Message, "webhooks") {
			named = true
		}
	}
	if !named {
		t.Errorf("no detail names the webhooks that cannot be converted: %+v", details)
	}
	for _, d := range details {
		if d.Code == "info" {
			t.Errorf("an informational note is listed as a reason for the refusal: %+v", d)
		}
	}
	if _, page := run(true); !strings.Contains(page, "webhooks") {
		t.Errorf("the page does not name the issue:\n%s", page)
	}
}

func TestInDocumentOrderLosesNothing(t *testing.T) {
	t.Run("a value the document types cannot hold is kept", func(t *testing.T) {
		// A title that is a list is a type fault: the document read back
		// leaves it out, so it must come from the text given.
		faulty := "info:\n    title:\n        - a\n    version: \"1\"\nopenapi: 3.0.3\npaths: {}\n"
		want := "openapi: 3.0.3\ninfo:\n    title:\n        - a\n    version: \"1\"\npaths: {}\n"
		if got := inDocumentOrder(faulty, "yaml"); got != want {
			t.Errorf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("text that is no document is left as it came", func(t *testing.T) {
		for _, text := range []string{"", "just a string\n", "a: 1\n"} {
			if got := inDocumentOrder(text, "yaml"); got != text {
				t.Errorf("%q was rewritten to %q", text, got)
			}
		}
	})

	// Read back as a document, each of these values is dropped or changed:
	// an empty string or list, false, null, an integer past 2^53 in a number
	// field, a date. Only the keys may move.
	t.Run("empty, false, null and exact values survive in YAML", func(t *testing.T) {
		sorted := `info:
    title: 2020-01-02
    version: "1"
openapi: 3.0.3
paths:
    /a:
        get:
            deprecated: false
            requestBody:
                content: {}
                required: false
            responses:
                "200":
                    description: ""
            servers: []
            summary: ""
            tags: []
            x-big: 9007199254740993
    /b:
        get:
            responses:
                "200":
                    content:
                        application/json:
                            schema:
                                default: null
                                maximum: 9007199254740993
                                uniqueItems: false
                    description: OK
`
		got := inDocumentOrder(sorted, "yaml")
		for _, want := range []string{
			"deprecated: false", "content: {}", "required: false", `description: ""`, "servers: []",
			`summary: ""`, "tags: []", "default: null", "maximum: 9007199254740993", "uniqueItems: false",
			"title: 2020-01-02", "x-big: 9007199254740993",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("the result lost %q:\n%s", want, got)
			}
		}
		if !strings.HasPrefix(got, "openapi:") {
			t.Errorf("not reordered:\n%s", got)
		}
		// Keys the document type writes come in its order, and one it would
		// have dropped follows them.
		get := got[strings.Index(got, "/a:"):strings.Index(got, "/b:")]
		if at := strings.Index; at(get, "requestBody:") > at(get, "responses:") || at(get, "responses:") > at(get, "x-big:") || at(get, "x-big:") > at(get, "deprecated:") {
			t.Errorf("want requestBody, responses, x-big, then the keys the type drops:\n%s", get)
		}
		if again := inDocumentOrder(got, "yaml"); again != got {
			t.Errorf("reordering twice changed the text:\n%s", again)
		}
	})

	t.Run("empty, false, null and exact values survive in JSON", func(t *testing.T) {
		sorted := `{
  "info": {
    "title": "T \u003cb\u003e",
    "version": "1",
    "x-big": 9007199254740993,
    "x-float": 1.0
  },
  "openapi": "3.0.3",
  "paths": {
    "/a": {
      "get": {
        "deprecated": false,
        "responses": {
          "200": {
            "description": ""
          }
        },
        "summary": "",
        "tags": []
      }
    }
  },
  "x-null": null
}`
		got := inDocumentOrder(sorted, "json")
		want := `{
  "openapi": "3.0.3",
  "info": {
    "title": "T \u003cb\u003e",
    "version": "1",
    "x-big": 9007199254740993,
    "x-float": 1.0
  },
  "paths": {
    "/a": {
      "get": {
        "responses": {
          "200": {
            "description": ""
          }
        },
        "deprecated": false,
        "summary": "",
        "tags": []
      }
    }
  },
  "x-null": null
}`
		if got != want {
			t.Errorf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	// Each entry follows its own counterpart: the second parameter holds
	// keys the first lacks, which the type writes in another order than the
	// alphabet does.
	t.Run("a list is reordered element by element", func(t *testing.T) {
		sorted := `info:
    title: T
    version: "1"
openapi: 3.0.3
paths:
    /a:
        get:
            parameters:
                - in: query
                  name: a
                - deprecated: true
                  in: query
                  name: b
                  required: true
            responses:
                "200":
                    description: OK
`
		got := inDocumentOrder(sorted, "yaml")
		want := "- name: a\n                  in: query\n                - name: b\n                  in: query\n                  required: true\n                  deprecated: true\n"
		if !strings.Contains(got, want) {
			t.Errorf("want each parameter in the order its type writes:\n%s", got)
		}

		asJSON := `{"info":{"title":"T","version":"1","x-empty":{}},"openapi":"3.0.3","paths":{"/a":{"get":{"parameters":[{"in":"query","name":"a"},{"deprecated":true,"in":"query","name":"b","required":true}],"responses":{"200":{"description":"OK"}}}}}}`
		got = inDocumentOrder(asJSON, "json")
		want = `"parameters": [
          {
            "name": "a",
            "in": "query"
          },
          {
            "name": "b",
            "in": "query",
            "required": true,
            "deprecated": true
          }
        ]`
		if !strings.Contains(got, want) || !strings.Contains(got, `"x-empty": {}`) {
			t.Errorf("want each parameter in the order its type writes, and the empty object kept:\n%s", got)
		}
	})

	t.Run("every value survives the reordering", func(t *testing.T) {
		sorted := `components:
    schemas:
        Thing:
            type: object
            x-note: kept
            unknownKeyword: kept too
info:
    title: T
    version: "1"
    x-audience: public
openapi: 3.0.3
paths:
    /a:
        get:
            responses:
                "200":
                    description: OK
            x-internal: true
x-root: 9007199254740993
`
		got := inDocumentOrder(sorted, "yaml")
		if !strings.HasPrefix(got, "openapi:") {
			t.Fatalf("not reordered:\n%s", got)
		}
		var want, have any
		if err := yaml.Unmarshal([]byte(sorted), &want); err != nil {
			t.Fatalf("read source: %v", err)
		}
		if err := yaml.Unmarshal([]byte(got), &have); err != nil {
			t.Fatalf("read result: %v", err)
		}
		if !reflect.DeepEqual(want, have) {
			t.Errorf("the reordered document differs in content:\n%s", got)
		}
	})
}

func TestKeptFirstComponents(t *testing.T) {
	parse := func(name, doc string) parser.ParseResult {
		res, err := parser.ParseWithOptions(parser.WithBytes([]byte(doc)), parser.WithSourceName(name))
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		return *res
	}
	// Each document shares a schema, an extension map, a section the joiner
	// does not know and leaves out, and a root key that only OAS 2.0 gives a
	// meaning, none of which is a kept-first component,
	// and each declares one response the other lacks.
	doc := func(title, own string) string {
		return `openapi: "3.0.3"
info:
  title: ` + title + `
  version: "1.0.0"
paths: {}
parameters:
  limit: {}
components:
  schemas:
    Shared:
      type: object
  x-notes:
    Shared: yes
  widgets:
    Shared: {}
  responses:
    ` + own + `:
      description: only here
    Gone:
      description: in both
  securitySchemes:
    key:
      type: apiKey
      name: k
      in: header
`
	}
	docs := []parser.ParseResult{parse("a.yaml", doc("A", "OnlyA")), parse("b.yaml", doc("B", "OnlyB"))}
	want := []string{
		"components.responses 'Gone' is declared in a.yaml, b.yaml: the join kept the one from a.yaml and pointed references from the other documents at it",
		"components.securitySchemes 'key' is declared in a.yaml, b.yaml: the join kept the one from a.yaml and pointed references from the other documents at it",
	}
	if got := slices.Collect(keptFirstComponents(docs, false)); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
	// A post-join overlay may have changed what was kept.
	for i := range want {
		want[i] += ", before the post-join overlay ran"
	}
	if got := slices.Collect(keptFirstComponents(docs, true)); !reflect.DeepEqual(got, want) {
		t.Errorf("with a post-join overlay:\ngot %q\nwant %q", got, want)
	}
}

func TestJoinWithAPreOverlayNamesNoComponent(t *testing.T) {
	h := minimalHandler(t)
	const response = `
  responses:
    NotFound:
      description: DESCRIPTION
`
	first := joinProducts + strings.Replace(response, "DESCRIPTION", "no such product", 1)
	second := strings.Replace(joinStock, "PATH", "/stock", 1) + strings.Replace(response, "DESCRIPTION", "nothing in stock", 1)
	// The overlay removes the response from both documents, so none collides.
	const dropResponse = `overlay: "1.0.0"
info:
  title: Drop
  version: "1.0.0"
actions:
  - target: $.components.responses.NotFound
    remove: true
`
	req := joinRequest(t, []string{first, second}, map[string]string{"preOverlay": dropResponse}, map[string]string{"strategy": "rename"})
	resp := h.handleJoin(context.Background(), createHandlerRequest(req))
	body, ok := resp.Body().(JoinResponse)
	if !ok {
		t.Fatalf("status %d: %v", resp.StatusCode(), resp.Body())
	}
	for _, w := range body.Warnings {
		if strings.Contains(w, "NotFound") {
			t.Errorf("a warning names a response the pre-join overlay removed: %s", w)
		}
	}

	// An overlay that leaves the response in place: the second document's is
	// dropped, and the names cannot be read from the uploads, so the page
	// says what happens to such a component.
	const addExtension = `overlay: "1.0.0"
info:
  title: Mark
  version: "1.0.0"
actions:
  - target: $.info
    update:
      x-marked: true
`
	req = joinRequest(t, []string{first, second}, map[string]string{"preOverlay": addExtension}, map[string]string{"strategy": "rename"})
	resp = h.handleJoin(context.Background(), createHandlerRequest(req))
	body, ok = resp.Body().(JoinResponse)
	if !ok {
		t.Fatalf("status %d: %v", resp.StatusCode(), resp.Body())
	}
	if body.CollisionCount == 0 {
		t.Fatal("the shared response did not count as a collision")
	}
	if !slices.Contains(body.Warnings, preOverlayCollisionNote) {
		t.Errorf("a response was dropped after a pre-join overlay and no warning says so: %q", body.Warnings)
	}

	// The same documents with a post-join overlay instead: the names are known.
	req = joinRequest(t, []string{first, second}, map[string]string{"postOverlay": addExtension}, map[string]string{"strategy": "rename"})
	resp = h.handleJoin(context.Background(), createHandlerRequest(req))
	body, _ = resp.Body().(JoinResponse)
	named := false
	for _, w := range body.Warnings {
		named = named || (strings.Contains(w, "'NotFound'") && strings.HasSuffix(w, "before the post-join overlay ran"))
	}
	if !named {
		t.Errorf("want the dropped response named, as of before the post-join overlay: %q", body.Warnings)
	}
}

func TestAnOverlayUploadOverTheLimitIsRefused(t *testing.T) {
	h := minimalHandler(t)
	big := titleOverlay + "# " + strings.Repeat("x", maxOverlaySize) + "\n"
	req := joinRequest(t, []string{joinProducts, strings.Replace(joinStock, "PATH", "/stock", 1)},
		map[string]string{"postOverlay": big}, map[string]string{"strategy": "rename"})
	if status := h.handleJoin(context.Background(), createHandlerRequest(req)).StatusCode(); status != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d, want 413", status)
	}
}

func TestRefusalDetailsLeaveOutInformationalNotes(t *testing.T) {
	got := refusalDetails([]converter.ConversionIssue{
		{Path: "openapi", Message: "updated version", Severity: converter.SeverityInfo},
		{Path: "webhooks", Message: "cannot be converted", Severity: converter.SeverityCritical},
		{Path: "paths./a", Message: "lossy", Severity: converter.SeverityWarning},
	})
	want := []ErrorDetail{
		{Code: converter.SeverityCritical.String(), Message: "webhooks: cannot be converted"},
		{Code: converter.SeverityWarning.String(), Message: "paths./a: lossy"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}
