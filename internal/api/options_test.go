package api

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/erraggy/oastools-web/internal/config"
	"github.com/erraggy/oastools-web/internal/templates"
	"github.com/erraggy/oastools/joiner"
)

// A browser sends nothing for an unchecked checkbox, so a box that starts
// checked can only be switched off when a hidden field of the same name follows
// it and carries "off". FormValue reads the first value: "on" from the box when
// it is checked, "off" from the hidden field when it is not.
func TestCheckedByDefaultCheckboxesCanBeSwitchedOff(t *testing.T) {
	checked := regexp.MustCompile(`<input type="checkbox" name="([A-Za-z]+)" checked>`)

	pages, err := fs.Glob(templates.FS, "*.html")
	if err != nil {
		t.Fatalf("list templates: %v", err)
	}
	found := 0
	for _, page := range pages {
		content, err := fs.ReadFile(templates.FS, page)
		if err != nil {
			t.Fatalf("read %s: %v", page, err)
		}
		for _, m := range checked.FindAllSubmatchIndex(content, -1) {
			found++
			name := string(content[m[2]:m[3]])
			hidden := `<input type="hidden" name="` + name + `" value="off">`
			rest := string(content[m[1]:])
			at := strings.Index(rest, hidden)
			next := strings.Index(rest, `<input type="checkbox"`)
			if at < 0 || (next >= 0 && next < at) {
				t.Errorf("%s: checkbox %q starts checked and no hidden %q field follows it, so unchecking it changes nothing", page, name, "off")
			}
		}
	}
	if found < 3 {
		t.Errorf("found %d checked-by-default checkboxes, want at least 3: the pattern no longer matches the templates", found)
	}
}

// Every checkbox a page offers is read by the handler the page posts to.
func TestEveryCheckboxIsReadByItsHandler(t *testing.T) {
	checkbox := regexp.MustCompile(`<input type="checkbox" name="([A-Za-z]+)"`)
	sources := map[string]string{
		"validate.html": "validate.go",
		"convert.html":  "convert.go",
		"diff.html":     "diff.go",
		"fix.html":      "fix.go",
		"join.html":     "join.go",
	}
	for page, source := range sources {
		content, err := fs.ReadFile(templates.FS, page)
		if err != nil {
			t.Fatalf("read %s: %v", page, err)
		}
		code := readSource(t, source)
		names := checkbox.FindAllSubmatch(content, -1)
		if len(names) == 0 {
			t.Errorf("%s: no checkbox found, the pattern no longer matches the template", page)
		}
		for _, m := range names {
			if !strings.Contains(code, `FormValue("`+string(m[1])+`")`) {
				t.Errorf("%s offers the checkbox %q, which %s never reads", page, m[1], source)
			}
		}
	}
}

const convertSource30 = `openapi: "3.0.3"
info:
  title: Test API
  version: "1.0.0"
paths:
  /health:
    get:
      summary: Health check
      responses:
        "200":
          description: OK
`

func convertWith(t *testing.T, h *Handler, spec string, fields map[string]string) (int, ConvertResponse) {
	t.Helper()
	req := createMultipartRequestWithFields(t, "/api/convert", map[string][]byte{"spec": []byte(spec)}, fields)
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("parse form: %v", err)
	}
	resp := h.handleConvert(context.Background(), createHandlerRequest(req))
	body, _ := resp.Body().(ConvertResponse)
	return resp.StatusCode(), body
}

func TestConvertWritesAFullVersionNumber(t *testing.T) {
	h := minimalHandler(t)
	tests := []struct {
		target, source, want string
	}{
		{target: "3.0", source: validSwagger20, want: "3.0.3"},
		{target: "3.1", source: validSwagger20, want: "3.1.0"},
		{target: "3.2", source: validSwagger20, want: "3.2.0"},
		{target: "3.1", source: convertSource30, want: "3.1.0"},
		{target: "3.0.2", source: validSwagger20, want: "3.0.2"},
		{target: "2.0", source: convertSource30, want: "2.0"},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			status, body := convertWith(t, h, tt.source, map[string]string{"target": tt.target})
			if status != http.StatusOK {
				t.Fatalf("status %d, want 200", status)
			}
			if body.TargetVersion != tt.want {
				t.Errorf("targetVersion %q, want %q", body.TargetVersion, tt.want)
			}
			key := "openapi"
			if tt.want == "2.0" {
				key = "swagger"
			}
			wantLine := key + `: "` + tt.want + `"`
			if !strings.Contains(body.Result, wantLine) && !strings.Contains(body.Result, key+": "+tt.want+"\n") {
				t.Errorf("result does not declare %s, got first line %q", wantLine, strings.SplitN(body.Result, "\n", 2)[0])
			}
		})
	}
}

func TestConvertOptions(t *testing.T) {
	h := minimalHandler(t)

	t.Run("informational messages are shown unless switched off", func(t *testing.T) {
		_, body := convertWith(t, h, convertSource30, map[string]string{"target": "3.1"})
		if len(body.Issues) == 0 {
			t.Fatal("want the note about the version change, got no issues")
		}
		_, body = convertWith(t, h, convertSource30, map[string]string{"target": "3.1", "includeInfo": "off"})
		if len(body.Issues) != 0 {
			t.Errorf("includeInfo=off: want no issues, got %v", body.Issues)
		}
	})

	t.Run("strict mode refuses a conversion that reports a problem", func(t *testing.T) {
		// OAS 2.0 has no webhooks, so converting them is reported as a loss.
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
		status, _ := convertWith(t, h, lossy, map[string]string{"target": "2.0"})
		if status != http.StatusOK {
			t.Fatalf("without strict: status %d, want 200", status)
		}
		status, _ = convertWith(t, h, lossy, map[string]string{"target": "2.0", "strict": "on"})
		if status != http.StatusUnprocessableEntity {
			t.Errorf("with strict: status %d, want 422", status)
		}
	})
}

func TestDiffSimpleModeJudgesNoSeverity(t *testing.T) {
	h := minimalHandler(t)
	head := strings.Replace(convertSource30, "  /health:", "  /status:", 1)

	diff := func(mode string) DiffResponse {
		req := createMultipartRequestWithFields(t, "/api/diff",
			map[string][]byte{"base": []byte(convertSource30), "head": []byte(head)},
			map[string]string{"mode": mode})
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		resp := h.handleDiff(context.Background(), createHandlerRequest(req))
		body, ok := resp.Body().(DiffResponse)
		if !ok {
			t.Fatalf("status %d, body is not a DiffResponse", resp.StatusCode())
		}
		return body
	}

	breaking := diff("breaking")
	if breaking.Mode != "breaking" || breaking.Summary.Breaking == 0 {
		t.Fatalf("breaking mode: mode %q with %d breaking changes, want a removed path to count as breaking", breaking.Mode, breaking.Summary.Breaking)
	}

	simple := diff("simple")
	if simple.Mode != "simple" {
		t.Errorf("mode %q, want simple", simple.Mode)
	}
	if simple.Summary.Total == 0 {
		t.Fatal("simple mode found no change")
	}
	if simple.Summary.Breaking != 0 || simple.Summary.Warnings != 0 || simple.Summary.Info != 0 {
		t.Errorf("simple mode judges no severity, got summary %+v", simple.Summary)
	}
	for _, c := range simple.Changes {
		if c.Severity != "" {
			t.Errorf("simple mode: change at %s has severity %q, want none", c.Path, c.Severity)
		}
	}
}

const joinProducts = `openapi: "3.0.3"
info:
  title: Products
  version: "1.0.0"
paths:
  /products:
    get:
      operationId: listProducts
      responses:
        "200":
          description: OK
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Product'
components:
  schemas:
    Product:
      type: object
      properties:
        name:
          type: string
`

// joinStock declares Product with another shape; its path is given per test.
const joinStock = `openapi: "3.0.3"
info:
  title: Stock
  version: "1.0.0"
paths:
  PATH:
    get:
      operationId: listStock
      responses:
        "200":
          description: OK
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Product'
components:
  schemas:
    Product:
      type: object
      properties:
        quantity:
          type: integer
`

func TestJoinCollisionStrategyReachesSchemas(t *testing.T) {
	h := minimalHandler(t)
	stock := strings.Replace(joinStock, "PATH", "/stock", 1)

	join := func(fields map[string]string, second string) (int, any) {
		req := createMultiFileRequest(t, "/api/join", "specs", [][]byte{[]byte(joinProducts), []byte(second)}, fields)
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		resp := h.handleJoin(context.Background(), createHandlerRequest(req))
		return resp.StatusCode(), resp.Body()
	}

	t.Run("rename keeps both schemas", func(t *testing.T) {
		status, body := join(map[string]string{"strategy": "rename"}, stock)
		if status != http.StatusOK {
			t.Fatalf("status %d, want 200: %v", status, body)
		}
		result := body.(JoinResponse).Result
		if !strings.Contains(result, "quantity:") || !strings.Contains(result, "name:") {
			t.Errorf("rename lost one of the two Product schemas:\n%s", result)
		}
		// Each document's operation still answers with its own schema.
		refs := regexp.MustCompile(`\$ref: '?#/components/schemas/([A-Za-z0-9_.-]+)`).FindAllStringSubmatch(result, -1)
		if len(refs) != 2 || refs[0][1] == refs[1][1] {
			t.Errorf("want /products and /stock to reference two different schemas, got %v", refs)
		}
	})

	t.Run("first keeps the first schema", func(t *testing.T) {
		status, body := join(map[string]string{"strategy": "first"}, stock)
		if status != http.StatusOK {
			t.Fatalf("status %d, want 200: %v", status, body)
		}
		if result := body.(JoinResponse).Result; strings.Contains(result, "quantity:") {
			t.Errorf("first kept the second Product schema:\n%s", result)
		}
	})

	t.Run("error refuses the schema collision", func(t *testing.T) {
		status, body := join(map[string]string{"strategy": "error"}, stock)
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("status %d, want 422", status)
		}
		msg := errorMessage(t, body)
		if !strings.Contains(msg, `"Rename"`) || strings.Contains(msg, "Path Collision Strategy") {
			t.Errorf("the advice for a schema collision should offer the main strategy, not the path setting: %s", msg)
		}
	})

	t.Run("the main strategy reaches the other components too", func(t *testing.T) {
		const response = `
  responses:
    NotFound:
      description: DESCRIPTION
`
		first := joinProducts + strings.Replace(response, "DESCRIPTION", "no such product", 1)
		second := stock + strings.Replace(response, "DESCRIPTION", "nothing in stock", 1)
		joinBoth := func(strategy string) int {
			req := createMultiFileRequest(t, "/api/join", "specs", [][]byte{[]byte(first), []byte(second)},
				map[string]string{"strategy": strategy, "schemaStrategy": "first"})
			if err := req.ParseMultipartForm(32 << 20); err != nil {
				t.Fatalf("parse form: %v", err)
			}
			return h.handleJoin(context.Background(), createHandlerRequest(req)).StatusCode()
		}
		if status := joinBoth("error"); status != http.StatusUnprocessableEntity {
			t.Errorf("error: status %d, want 422 for two responses named NotFound", status)
		}
		if status := joinBoth("first"); status != http.StatusOK {
			t.Errorf("first: status %d, want 200", status)
		}
		// The joiner renames schemas only and refuses the strategy elsewhere,
		// so under Rename the other components keep the first, as they did.
		if status := joinBoth("rename"); status != http.StatusOK {
			t.Errorf("rename: status %d, want 200", status)
		}
	})

	t.Run("the schema strategy still wins over the main one", func(t *testing.T) {
		status, body := join(map[string]string{"strategy": "error", "schemaStrategy": "first"}, stock)
		if status != http.StatusOK {
			t.Fatalf("status %d, want 200: %v", status, body)
		}
	})

	t.Run("a path collision is refused whatever the main strategy, and the advice names the path setting", func(t *testing.T) {
		samePath := strings.Replace(joinStock, "PATH", "/products", 1)
		for _, strategy := range []string{"rename", "first", "error"} {
			status, body := join(map[string]string{"strategy": strategy, "schemaStrategy": "first"}, samePath)
			if status != http.StatusUnprocessableEntity {
				t.Errorf("strategy %s: status %d, want 422 (keeping one side of a path drops the other's operations)", strategy, status)
				continue
			}
			msg := errorMessage(t, body)
			if !strings.Contains(msg, "Path Collision Strategy") || !strings.Contains(msg, "Advanced Options") {
				t.Errorf("strategy %s: the advice does not name the setting that resolves it: %s", strategy, msg)
			}
			if strings.Contains(msg, `"Rename"`) {
				t.Errorf("strategy %s: the advice offers Rename, which paths do not have: %s", strategy, msg)
			}
		}
		status, _ := join(map[string]string{"strategy": "rename", "pathStrategy": "first"}, samePath)
		if status != http.StatusOK {
			t.Errorf("pathStrategy first: status %d, want 200", status)
		}
	})
}

func TestUnknownPageIsAStyledNotFoundPage(t *testing.T) {
	h, err := NewHandler(config.Load(), "test")
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	t.Cleanup(h.Stop)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Page not found", `href="/validate"`, "/static/css/style.css"} {
		if !strings.Contains(body, want) {
			t.Errorf("404 page lacks %q", want)
		}
	}
}

func TestHomePageLinksEveryTool(t *testing.T) {
	h, err := NewHandler(config.Load(), "test")
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	t.Cleanup(h.Stop)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	main := body[strings.Index(body, "<main>"):]
	for _, tool := range []string{"validate", "convert", "diff", "fix", "join", "overlay", "explore"} {
		if !strings.Contains(main, `<a href="/`+tool+`" class="btn">`) {
			t.Errorf("home page has no card for /%s", tool)
		}
	}
	if !strings.Contains(body, `<meta name="description"`) {
		t.Error("home page has no meta description")
	}
}

// readSource returns a handler source file of this package.
func readSource(t *testing.T, name string) string {
	t.Helper()
	// Beside this file, wherever another test has moved the working directory.
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test file")
	}
	content, err := os.ReadFile(filepath.Join(filepath.Dir(self), name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(content)
}

// errorMessage returns the message of an error response body.
func errorMessage(t *testing.T, body any) string {
	t.Helper()
	resp, ok := body.(ErrorResponse)
	if !ok {
		t.Fatalf("body is %T, want ErrorResponse", body)
	}
	return resp.Error.Message
}

// The page parses the document itself, so the structure option has to reach
// the parser: set on the validator alone it changes nothing.
func TestValidateStructureOptionReachesTheParser(t *testing.T) {
	h := minimalHandler(t)
	// An operation with no responses is a structure fault the parser reports.
	spec := `openapi: "3.0.3"
info:
  title: Test API
  version: "1.0.0"
paths:
  /health:
    get:
      summary: Health check
`
	validate := func(fields map[string]string) ValidateResponse {
		req := createMultipartRequestWithFields(t, "/api/validate", map[string][]byte{"spec": []byte(spec)}, fields)
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		resp := h.handleValidate(context.Background(), createHandlerRequest(req))
		body, ok := resp.Body().(ValidateResponse)
		if !ok {
			t.Fatalf("status %d, body is not a ValidateResponse", resp.StatusCode())
		}
		return body
	}
	fromParser := func(r ValidateResponse) int {
		n := 0
		for _, e := range r.Errors {
			if e.Path == "document" {
				n++
			}
		}
		return n
	}

	if n := fromParser(validate(nil)); n == 0 {
		t.Fatal("by default the parser's structure check reports the operation with no responses")
	}
	if n := fromParser(validate(map[string]string{"validateStructure": "off"})); n != 0 {
		t.Errorf("validateStructure=off: the parser still reported %d structure errors", n)
	}
}

func TestJoinAdviceNamesTheSettingThatResolvesTheCollision(t *testing.T) {
	collision := func(section string) *joiner.CollisionError {
		return &joiner.CollisionError{Section: section, Key: "k", FirstFile: "a.yaml", SecondFile: "b.yaml", Strategy: joiner.StrategyFailOnCollision}
	}
	several := func(section string) error {
		return &joiner.CollisionsError{Collisions: []*joiner.CollisionError{collision(section), collision(section)}}
	}
	// Only a schema can be renamed, and only a path has the path setting.
	tests := []struct {
		name       string
		err        error
		wantPath   bool
		wantRename bool
	}{
		{name: "one path", err: collision("paths"), wantPath: true},
		{name: "one webhook", err: collision("webhooks"), wantPath: true},
		{name: "one schema", err: collision("components.schemas"), wantRename: true},
		{name: "one OAS 2.0 definition", err: collision("definitions"), wantRename: true},
		{name: "one response", err: collision("components.responses")},
		{name: "one OAS 2.0 parameter", err: collision("parameters")},
		{name: "several paths", err: several("paths"), wantPath: true},
		{name: "several schemas", err: several("components.schemas"), wantRename: true},
		{name: "several security schemes", err: several("components.securitySchemes")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := formatJoinError(tt.err)
			if got := strings.Contains(msg, "Path Collision Strategy"); got != tt.wantPath {
				t.Errorf("names the path setting: %v, want %v: %s", got, tt.wantPath, msg)
			}
			if got := strings.Contains(msg, `"Rename"`); got != tt.wantRename {
				t.Errorf("offers Rename: %v, want %v: %s", got, tt.wantRename, msg)
			}
			if !strings.Contains(msg, `"First"`) {
				t.Errorf("does not offer First: %s", msg)
			}
		})
	}
}

// The result page is rendered from the real templates, since what it says
// depends on the mode and on what was left out.
func TestDiffResultPageSaysWhatItShows(t *testing.T) {
	h, err := NewHandler(config.Load(), "test")
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	t.Cleanup(h.Stop)
	added := convertSource30 + `  /status:
    get:
      summary: Status
      responses:
        "200":
          description: OK
`
	removed := strings.Replace(convertSource30, "  /health:", "  /status:", 1)

	page := func(head string, fields map[string]string) string {
		req := createMultipartRequestWithFields(t, "/api/diff",
			map[string][]byte{"base": []byte(convertSource30), "head": []byte(head)}, fields)
		req.Header.Set("HX-Request", "true")
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		resp := h.handleDiff(context.Background(), createHandlerRequest(req))
		rec := httptest.NewRecorder()
		if err := resp.WriteTo(rec); err != nil {
			t.Fatalf("write response: %v", err)
		}
		return rec.Body.String()
	}

	t.Run("hidden informational changes are not called no differences", func(t *testing.T) {
		shown := page(added, nil)
		if !strings.Contains(shown, "/status") {
			t.Fatalf("an added path should be listed by default:\n%s", shown)
		}
		hidden := page(added, map[string]string{"includeInfo": "off"})
		if strings.Contains(hidden, "No differences found") {
			t.Errorf("with informational changes hidden the page claims the documents do not differ:\n%s", hidden)
		}
		if !strings.Contains(hidden, "Informational changes are hidden") {
			t.Errorf("the page does not say that informational changes are hidden:\n%s", hidden)
		}
	})

	t.Run("identical documents have no differences", func(t *testing.T) {
		if same := page(convertSource30, nil); !strings.Contains(same, "No differences found") {
			t.Errorf("identical documents:\n%s", same)
		}
	})

	t.Run("one breaking change is singular", func(t *testing.T) {
		got := page(removed, map[string]string{"includeInfo": "off"})
		if !strings.Contains(got, "1 breaking change<") {
			t.Errorf("want \"1 breaking change\":\n%s", got)
		}
	})

	t.Run("simple mode shows no severity", func(t *testing.T) {
		got := page(removed, map[string]string{"mode": "simple"})
		for _, unwanted := range []string{"breaking change", "badge-error", "badge-critical", "stat-breaking"} {
			if strings.Contains(got, unwanted) {
				t.Errorf("simple mode shows %q:\n%s", unwanted, got)
			}
		}
	})
}

// With the structure check switched off a document can pass that is not valid,
// so the result has to say the check was skipped.
func TestValidateResultSaysWhenStructureChecksWereSkipped(t *testing.T) {
	h, err := NewHandler(config.Load(), "test")
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	t.Cleanup(h.Stop)

	run := func(fields map[string]string, html bool) (ValidateResponse, string) {
		req := createMultipartRequestWithFields(t, "/api/validate", map[string][]byte{"spec": []byte(convertSource30)}, fields)
		if html {
			req.Header.Set("HX-Request", "true")
		}
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		resp := h.handleValidate(context.Background(), createHandlerRequest(req))
		rec := httptest.NewRecorder()
		if err := resp.WriteTo(rec); err != nil {
			t.Fatalf("write response: %v", err)
		}
		body, _ := resp.Body().(ValidateResponse)
		return body, rec.Body.String()
	}
	const note = "Structure checks were skipped"

	if body, _ := run(nil, false); body.StructureSkipped {
		t.Error("by default the structure check runs, but the response says it was skipped")
	}
	if _, page := run(nil, true); strings.Contains(page, note) {
		t.Error("by default the page says structure checks were skipped")
	}
	off := map[string]string{"validateStructure": "off"}
	if body, _ := run(off, false); !body.StructureSkipped {
		t.Error("validateStructure=off: the response does not say the check was skipped")
	}
	_, page := run(off, true)
	if !strings.Contains(page, note) {
		t.Errorf("validateStructure=off: the page does not say the check was skipped:\n%s", page)
	}
	if strings.Contains(page, "Your specification is valid") {
		t.Errorf("validateStructure=off: the page still calls the specification valid outright:\n%s", page)
	}
	if _, page := run(nil, true); !strings.Contains(page, "Your specification is valid") {
		t.Errorf("with every check run a clean document is called valid:\n%s", page)
	}
}
