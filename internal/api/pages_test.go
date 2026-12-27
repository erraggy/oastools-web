package api

import (
	"context"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/erraggy/oastools-web/internal/config"
	"github.com/erraggy/oastools/httpvalidator"
)

// petstoreExample is the example the new pages offer first.
func petstoreExample(t *testing.T) string {
	t.Helper()
	return readSource(t, "../../static/examples/petstore-3.0.yaml")
}

func newTestHandler(t *testing.T) *Handler {
	t.Helper()
	h, err := NewHandler(config.Load(), "test")
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	t.Cleanup(h.Stop)
	return h
}

// specRequest builds the form a page posts: the document and its fields.
func specRequest(t *testing.T, path, spec string, fields map[string]string) *http.Request {
	t.Helper()
	req := createMultipartRequestWithFields(t, path, map[string][]byte{"spec": []byte(spec)}, fields)
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("parse form: %v", err)
	}
	return req
}

func generateWith(t *testing.T, h *Handler, spec string, fields map[string]string) (int, any) {
	t.Helper()
	resp := h.handleGenerate(context.Background(), createHandlerRequest(specRequest(t, "/api/generate", spec, fields)))
	return resp.StatusCode(), resp.Body()
}

func fileNames(files []GeneratedFile) []string {
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.Name)
	}
	return names
}

func TestGenerateWritesTheFilesOfTheChosenOutput(t *testing.T) {
	h := newTestHandler(t)
	tests := []struct {
		output string
		want   []string
		absent []string
	}{
		{output: "", want: []string{"types.go", "client.go"}, absent: []string{"server.go"}},
		{output: "types", want: []string{"types.go"}, absent: []string{"client.go", "server.go"}},
		{output: "client", want: []string{"types.go", "client.go"}, absent: []string{"server.go"}},
		{output: "server", want: []string{"types.go", "server.go"}, absent: []string{"client.go"}},
		{output: "all", want: []string{"types.go", "client.go", "server.go"}},
	}
	for _, tt := range tests {
		t.Run("output "+tt.output, func(t *testing.T) {
			status, body := generateWith(t, h, petstoreExample(t), map[string]string{"output": tt.output, "packageName": "petstore"})
			if status != http.StatusOK {
				t.Fatalf("status %d, body %+v", status, body)
			}
			got, ok := body.(GenerateResponse)
			if !ok {
				t.Fatalf("body is %T", body)
			}
			names := strings.Join(fileNames(got.Files), " ")
			for _, name := range tt.want {
				if !strings.Contains(" "+names+" ", " "+name+" ") {
					t.Errorf("files %q, want %s among them", names, name)
				}
			}
			for _, name := range tt.absent {
				if strings.Contains(" "+names+" ", " "+name+" ") {
					t.Errorf("files %q, want no %s", names, name)
				}
			}
			for _, f := range got.Files {
				if !strings.HasSuffix(f.Name, ".go") {
					continue
				}
				parsed, err := parser.ParseFile(token.NewFileSet(), f.Name, f.Content, parser.PackageClauseOnly)
				if err != nil {
					t.Fatalf("%s is not Go: %v", f.Name, err)
				}
				if parsed.Name.Name != "petstore" {
					t.Errorf("%s is in package %q, want petstore", f.Name, parsed.Name.Name)
				}
				if f.Lines != strings.Count(f.Content, "\n") {
					t.Errorf("%s reports %d lines, content has %d", f.Name, f.Lines, strings.Count(f.Content, "\n"))
				}
				if f.Bytes != len(f.Content) {
					t.Errorf("%s reports %d bytes, content has %d", f.Name, f.Bytes, len(f.Content))
				}
			}
			if got.PackageName != "petstore" || got.Version != "3.0.3" {
				t.Errorf("package %q version %q, want petstore and 3.0.3", got.PackageName, got.Version)
			}
			if got.Types != 3 {
				t.Errorf("types %d, want the example's 3 schemas", got.Types)
			}
			wantMethods := 0
			if tt.output == "" || tt.output == "client" || tt.output == "all" {
				wantMethods = 4
			}
			if got.ClientMethods != wantMethods {
				t.Errorf("client methods %d, want %d", got.ClientMethods, wantMethods)
			}
		})
	}
}

func TestGenerateRefusesAnOutputItDoesNotOffer(t *testing.T) {
	h := newTestHandler(t)
	status, body := generateWith(t, h, petstoreExample(t), map[string]string{"output": "everything"})
	if status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", status)
	}
	if msg := errorMessage(t, body); !strings.Contains(msg, `"everything"`) {
		t.Errorf("message %q does not name the value", msg)
	}
}

// The library writes the package name into the file as given, so a name Go
// cannot use has to be refused here.
func TestGeneratePackageName(t *testing.T) {
	h := newTestHandler(t)
	for _, name := range []string{"my-pkg", "func", "9lives", "_", "a b", "Petstore", "pétstore", "a.b"} {
		status, body := generateWith(t, h, petstoreExample(t), map[string]string{"packageName": name})
		if status != http.StatusBadRequest {
			t.Errorf("package %q: status %d, want 400", name, status)
			continue
		}
		if msg := errorMessage(t, body); !strings.Contains(msg, `"`+name+`"`) {
			t.Errorf("package %q: message %q does not name it", name, msg)
		}
	}
	for name, want := range map[string]string{"": "api", "  ": "api", "petstore2": "petstore2", " pet_store ": "pet_store"} {
		status, body := generateWith(t, h, petstoreExample(t), map[string]string{"packageName": name})
		got, ok := body.(GenerateResponse)
		if status != http.StatusOK || !ok {
			t.Errorf("package %q: status %d, body %T", name, status, body)
			continue
		}
		if got.PackageName != want {
			t.Errorf("package %q: generated %q, want %q", name, got.PackageName, want)
		}
	}
}

func TestGenerateRefusesADocumentThatDoesNotParse(t *testing.T) {
	h := newTestHandler(t)
	status, _ := generateWith(t, h, "not: [a document", nil)
	if status != http.StatusBadRequest {
		t.Errorf("status %d, want 400", status)
	}
	// A value of the wrong type is left out of the parsed document, so the
	// generator refuses it rather than write code for what is left.
	status, body := generateWith(t, h, strings.Replace(petstoreExample(t), "title: Petstore API", "title: [1]", 1), nil)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422, body %+v", status, body)
	}
	if msg := errorMessage(t, body); !strings.Contains(msg, "info.title") {
		t.Errorf("message %q does not name the fault", msg)
	}
}

func TestGenerateReportsWhatTheGeneratorNoted(t *testing.T) {
	h := newTestHandler(t)
	status, body := generateWith(t, h, readSource(t, "../../static/examples/petstore-full.yaml"), nil)
	got, ok := body.(GenerateResponse)
	if status != http.StatusOK || !ok {
		t.Fatalf("status %d, body %+v", status, body)
	}
	if len(got.Issues) == 0 {
		t.Fatal("no issues for a document with union types")
	}
	first := got.Issues[0]
	if first.Severity != "info" || !strings.HasPrefix(first.Path, "components.schemas.") || !strings.Contains(first.Message, "union types") {
		t.Errorf("issue %+v, want an info note about a schema's union types", first)
	}
}

// The generator refuses a document with parse errors by their count alone.
func TestGenerateRefusalNamesTheParseErrors(t *testing.T) {
	h := newTestHandler(t)
	status, body := generateWith(t, h, readSource(t, "../../static/examples/petstore-errors.yaml"), nil)
	resp, ok := body.(ErrorResponse)
	if status != http.StatusUnprocessableEntity || !ok {
		t.Fatalf("status %d, body %+v", status, body)
	}
	if !strings.Contains(resp.Error.Message, "3 parse error") {
		t.Errorf("message %q, want the generator's refusal", resp.Error.Message)
	}
	if len(resp.Error.Details) != 3 {
		t.Fatalf("details %+v, want the 3 parse errors", resp.Error.Details)
	}
	for _, d := range resp.Error.Details {
		if d.Code != "PARSE_ERROR" || d.Message == "" {
			t.Errorf("detail %+v, want a parse error with its message", d)
		}
	}
}

func TestShownWithinKeepsWholeFilesUntilTheLimit(t *testing.T) {
	files := []GeneratedFile{
		{Name: "a.go", Content: "aaaa\n", Bytes: 5, Lines: 1},
		{Name: "b.go", Content: "bbbbbbbb\n", Bytes: 9, Lines: 1},
		{Name: "c.go", Content: "cc\n", Bytes: 3, Lines: 1},
		{Name: "d.go", Content: "d\n", Bytes: 2, Lines: 1},
	}
	// At 10, a.go, c.go and d.go fit exactly and b.go does not.
	if fit, n := shownWithin(files, 10); n != 1 || !fit[1].Omitted || fit[3].Omitted {
		t.Errorf("a limit of 10 omitted %d files, want b.go alone: %+v", n, fit)
	}
	got, omitted := shownWithin(files, 9)
	if omitted != 2 {
		t.Errorf("omitted %d, want 2", omitted)
	}
	want := []struct {
		content string
		omitted bool
	}{{"aaaa\n", false}, {"", true}, {"cc\n", false}, {"", true}}
	for i, w := range want {
		if got[i].Content != w.content || got[i].Omitted != w.omitted {
			t.Errorf("%s: content %q omitted %v, want %q %v", got[i].Name, got[i].Content, got[i].Omitted, w.content, w.omitted)
		}
		if got[i].Bytes != files[i].Bytes || got[i].Lines != files[i].Lines || got[i].Name != files[i].Name {
			t.Errorf("%s: name, size or line count changed: %+v", files[i].Name, got[i])
		}
	}
	if files[1].Content == "" {
		t.Error("the caller's files were changed")
	}
	if all, n := shownWithin(files, 19); n != 0 || all[3].Omitted {
		t.Errorf("a limit equal to the total omitted %d files", n)
	}
}

func TestGenerateResultPage(t *testing.T) {
	h := newTestHandler(t)
	req := specRequest(t, "/api/generate", petstoreExample(t), map[string]string{"output": "client"})
	req.Header.Set("HX-Request", "true")
	resp := h.handleGenerate(context.Background(), createHandlerRequest(req))
	html, _ := resp.Body().(string)
	for _, want := range []string{"types.go", "client.go", "package api", "language-go", "4 client methods", "3 types"} {
		if !strings.Contains(html, want) {
			t.Errorf("result page lacks %q", want)
		}
	}
	// Generated code holds quotes and angle brackets, which have to arrive as text.
	if strings.Contains(html, "`json:\"code\"") {
		t.Error("generated code reached the page unescaped")
	}

	page := h.renderHTML("generate-result.html", GenerateResponse{
		Files: []GeneratedFile{
			{Name: "types.go", Content: "package api\n", Bytes: 12, Lines: 1},
			{Name: "client.go", Bytes: 2 << 20, Lines: 40000, Omitted: true},
		},
		OmittedFiles: 1,
		Issues:       []GenerateIssue{{Severity: "warning", Path: "paths./pets.get", Message: "something was left out"}},
	})
	html, _ = page.Body().(string)
	for _, want := range []string{"not shown", "client.go", "40000 lines", "paths./pets.get", "something was left out", "1 file"} {
		if !strings.Contains(html, want) {
			t.Errorf("result page lacks %q:\n%s", want, html)
		}
	}
}

func httpValidateWith(t *testing.T, h *Handler, spec string, fields map[string]string) (int, any) {
	t.Helper()
	resp := h.handleHTTPValidate(context.Background(), createHandlerRequest(specRequest(t, "/api/httpvalidate", spec, fields)))
	return resp.StatusCode(), resp.Body()
}

func httpResult(t *testing.T, h *Handler, fields map[string]string) HTTPValidateResponse {
	t.Helper()
	status, body := httpValidateWith(t, h, petstoreExample(t), fields)
	got, ok := body.(HTTPValidateResponse)
	if status != http.StatusOK || !ok {
		t.Fatalf("status %d, body %+v", status, body)
	}
	return got
}

func issueText(issues []HTTPIssue) string {
	var b strings.Builder
	for _, i := range issues {
		b.WriteString(i.Path + ": " + i.Message + "\n")
	}
	return b.String()
}

func TestHTTPValidateChecksTheRequest(t *testing.T) {
	h := newTestHandler(t)

	got := httpResult(t, h, map[string]string{"method": "GET", "target": "/pets?limit=5"})
	if !got.Request.Valid || got.Request.MatchedPath != "/pets" || got.Request.Method != "GET" {
		t.Errorf("request %+v, want valid, matched /pets by GET", got.Request)
	}
	if len(got.Request.Params) != 1 || got.Request.Params[0] != (HTTPParam{In: "query", Name: "limit", Value: "5"}) {
		t.Errorf("params %+v, want the query parameter limit read as 5", got.Request.Params)
	}
	if got.Response != nil {
		t.Errorf("response %+v checked though no status was given", got.Response)
	}

	got = httpResult(t, h, map[string]string{"method": "GET", "target": "/pets?limit=abc"})
	if got.Request.Valid || !strings.Contains(issueText(got.Request.Errors), "query.limit: expected type integer") {
		t.Errorf("request %+v, want the limit refused", got.Request)
	}

	got = httpResult(t, h, map[string]string{"method": "GET", "target": "/pets/7"})
	if !got.Request.Valid || got.Request.MatchedPath != "/pets/{petId}" {
		t.Errorf("request %+v, want /pets/{petId} matched", got.Request)
	}
	if len(got.Request.Params) != 1 || got.Request.Params[0] != (HTTPParam{In: "path", Name: "petId", Value: "7"}) {
		t.Errorf("params %+v, want the path parameter petId read as 7", got.Request.Params)
	}

	got = httpResult(t, h, map[string]string{"method": "GET", "target": "/owners"})
	if got.Request.Valid || got.Request.MatchedPath != "" || len(got.Request.Errors) == 0 {
		t.Errorf("request %+v, want no path matched and an error saying so", got.Request)
	}

	// The method is sent as given: the form's default is GET.
	got = httpResult(t, h, map[string]string{"target": "/pets"})
	if got.Request.Method != "GET" || !got.Request.Valid {
		t.Errorf("request %+v, want GET by default", got.Request)
	}
	got = httpResult(t, h, map[string]string{"method": "PUT", "target": "/pets"})
	if got.Request.Valid {
		t.Errorf("request %+v, want PUT refused: the path has no such operation", got.Request)
	}
}

// The example keeps its body schemas behind a $ref, which the library follows
// only in a document parsed with references resolved.
func TestHTTPValidateChecksABodyBehindAReference(t *testing.T) {
	h := newTestHandler(t)
	fields := map[string]string{
		"method":  "POST",
		"target":  "/pets",
		"headers": "Content-Type: application/json",
		"body":    `{"name": 5}`,
	}
	got := httpResult(t, h, fields)
	if got.Request.Valid || !strings.Contains(issueText(got.Request.Errors), "name") {
		t.Errorf("request %+v, want the name refused", got.Request)
	}
	fields["body"] = `{"name": "Rex"}`
	if got = httpResult(t, h, fields); !got.Request.Valid {
		t.Errorf("request %+v, want it valid", got.Request)
	}
}

func TestHTTPValidateChecksTheResponseWhenAStatusIsGiven(t *testing.T) {
	h := newTestHandler(t)
	fields := map[string]string{
		"method":          "GET",
		"target":          "/pets/7",
		"status":          " 200 ",
		"responseHeaders": "Content-Type: application/json",
		"responseBody":    `{"id": "seven"}`,
	}
	got := httpResult(t, h, fields)
	if got.Response == nil {
		t.Fatal("no response result")
	}
	text := issueText(got.Response.Errors)
	if got.Response.Valid || got.Response.StatusCode != 200 || !strings.Contains(text, "response.body.id") || !strings.Contains(text, "response.body.name") {
		t.Errorf("response %+v, want the id and the missing name refused", got.Response)
	}
	if !got.Request.Valid {
		t.Errorf("request %+v, want it valid whatever the response is", got.Request)
	}
	fields["responseBody"] = `{"id": 7, "name": "Rex"}`
	if got = httpResult(t, h, fields); got.Response == nil || !got.Response.Valid {
		t.Errorf("response %+v, want it valid", got.Response)
	}
}

func TestHTTPValidateStrictModeRefusesWhatTheDocumentDoesNotDeclare(t *testing.T) {
	h := newTestHandler(t)
	fields := map[string]string{"method": "GET", "target": "/pets?color=red"}
	if got := httpResult(t, h, fields); !got.Request.Valid {
		t.Errorf("request %+v, want an undeclared query parameter accepted by default", got.Request)
	}
	fields["strict"] = "on"
	if got := httpResult(t, h, fields); got.Request.Valid || !strings.Contains(issueText(got.Request.Errors), "color") {
		t.Errorf("request %+v, want the undeclared query parameter refused in strict mode", got.Request)
	}
}

func TestHTTPValidateRefusesARequestItCannotBuild(t *testing.T) {
	h := newTestHandler(t)
	tests := []struct {
		name   string
		fields map[string]string
		code   string
		says   string
	}{
		{"no target", map[string]string{"method": "GET"}, "INVALID_TARGET", "path"},
		{"target without a slash", map[string]string{"target": "pets"}, "INVALID_TARGET", `"pets"`},
		{"target with a host", map[string]string{"target": "https://example.com/pets"}, "INVALID_TARGET", "https://example.com/pets"},
		{"target that is no URL", map[string]string{"target": "/pets?a=%zz"}, "INVALID_TARGET", "%zz"},
		{"method with a space", map[string]string{"method": "GET IT", "target": "/pets"}, "INVALID_METHOD", `"GET IT"`},
		{"header without a colon", map[string]string{"target": "/pets", "headers": "Accept: text/plain\nnonsense"}, "INVALID_HEADER", "line 2"},
		{"header without a name", map[string]string{"target": "/pets", "headers": ": x"}, "INVALID_HEADER", "line 1"},
		{"header name with a space", map[string]string{"target": "/pets", "headers": "My Header: x"}, "INVALID_HEADER", "line 1"},
		{"response header without a colon", map[string]string{"target": "/pets", "status": "200", "responseHeaders": "nonsense"}, "INVALID_HEADER", "response"},
		{"status that is no number", map[string]string{"target": "/pets", "status": "OK"}, "INVALID_STATUS", `"OK"`},
		{"status out of range", map[string]string{"target": "/pets", "status": "99"}, "INVALID_STATUS", `"99"`},
		{"status out of range above", map[string]string{"target": "/pets", "status": "600"}, "INVALID_STATUS", `"600"`},
		{"response body with no status", map[string]string{"target": "/pets", "responseBody": "{}"}, "INVALID_STATUS", "status"},
		{"response headers with no status", map[string]string{"target": "/pets", "responseHeaders": "A: b"}, "INVALID_STATUS", "status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := httpValidateWith(t, h, petstoreExample(t), tt.fields)
			resp, ok := body.(ErrorResponse)
			if status != http.StatusBadRequest || !ok {
				t.Fatalf("status %d, body %+v, want 400", status, body)
			}
			if resp.Error.Code != tt.code || !strings.Contains(resp.Error.Message, tt.says) {
				t.Errorf("error %s %q, want %s naming %q", resp.Error.Code, resp.Error.Message, tt.code, tt.says)
			}
		})
	}
}

func TestParseHeaderLines(t *testing.T) {
	got, err := parseHeaderLines("accept: text/plain\r\n\n  X-Trace :  a: b  \nAccept: application/json\n")
	if err != nil {
		t.Fatal(err)
	}
	if v := got.Values("Accept"); len(v) != 2 || v[0] != "text/plain" || v[1] != "application/json" {
		t.Errorf("Accept %q, want both values in the order written", v)
	}
	if v := got.Get("X-Trace"); v != "a: b" {
		t.Errorf("X-Trace %q, want the value after the first colon, trimmed", v)
	}
	if len(got) != 2 {
		t.Errorf("headers %v, want two names", got)
	}
	if got, err := parseHeaderLines(" \n"); err != nil || len(got) != 0 {
		t.Errorf("blank text gave %v, %v", got, err)
	}
}

func TestHTTPParamsAreListedByLocationThenName(t *testing.T) {
	got := httpParams(&httpvalidator.RequestValidationResult{
		PathParams:   map[string]any{"petId": int64(7)},
		QueryParams:  map[string]any{"tags": []any{"a", "b"}, "limit": 5, "q": "a b", "filter": map[string]any{"x": true}},
		HeaderParams: map[string]any{"X-Trace": "t1"},
		CookieParams: map[string]any{"session": "s1"},
	})
	want := []HTTPParam{
		{"path", "petId", "7"},
		{"query", "filter", `{"x":true}`},
		{"query", "limit", "5"},
		{"query", "q", "a b"},
		{"query", "tags", `["a","b"]`},
		{"header", "X-Trace", "t1"},
		{"cookie", "session", "s1"},
	}
	if len(got) != len(want) {
		t.Fatalf("params %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("param %d is %+v, want %+v", i, got[i], want[i])
		}
	}
	if got := httpParams(&httpvalidator.RequestValidationResult{}); got == nil || len(got) != 0 {
		t.Errorf("no parameters gave %#v, want an empty list", got)
	}
}

func TestHTTPValidateResultPage(t *testing.T) {
	h := newTestHandler(t)
	req := specRequest(t, "/api/httpvalidate", petstoreExample(t), map[string]string{
		"method": "GET", "target": "/pets?limit=abc", "status": "200",
		"responseHeaders": "Content-Type: application/json", "responseBody": "[]",
	})
	req.Header.Set("HX-Request", "true")
	resp := h.handleHTTPValidate(context.Background(), createHandlerRequest(req))
	html, _ := resp.Body().(string)
	for _, want := range []string{"Request", "1 error", "query.limit", "/pets", "Response", "200", "matches the document"} {
		if !strings.Contains(html, want) {
			t.Errorf("result page lacks %q:\n%s", want, html)
		}
	}

	page := h.renderHTML("httpvalidate-result.html", HTTPValidateResponse{
		Version: "3.0.3",
		Request: HTTPRequestResult{Valid: true, Method: "GET", MatchedPath: "/pets/{petId}",
			Params: []HTTPParam{{In: "path", Name: "petId", Value: "7"}}},
	})
	html, _ = page.Body().(string)
	for _, want := range []string{"matches the document", "/pets/{petId}", "petId", "No response was checked"} {
		if !strings.Contains(html, want) {
			t.Errorf("result page lacks %q:\n%s", want, html)
		}
	}
}

func TestNewPagesAreServedAndLinked(t *testing.T) {
	h := newTestHandler(t)
	home := httptest.NewRecorder()
	h.ServeHTTP(home, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, page := range []string{"/generate", "/httpvalidate"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, page, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", page, rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `hx-post="/api`+page+`"`) {
			t.Errorf("%s: no form posting to /api%s", page, page)
		}
		if !strings.Contains(body, `<a href="`+page+`" class="active">`) {
			t.Errorf("%s: its own navigation link is not marked active", page)
		}
		if !strings.Contains(home.Body.String(), `<a href="`+page+`" class="btn">`) {
			t.Errorf("home page has no card for %s", page)
		}
	}
}

// Every field a new page sends is one its handler reads.
func TestNewPageFieldsAreReadByTheirHandlers(t *testing.T) {
	for page, source := range map[string]string{"generate.html": "generate.go", "httpvalidate.html": "httpvalidate.go"} {
		content, err := os.ReadFile("../templates/" + page)
		if err != nil {
			t.Fatal(err)
		}
		code := readSource(t, source)
		found := 0
		for _, m := range formFieldName.FindAllSubmatch(content, -1) {
			name := string(m[1])
			if strings.HasPrefix(name, "spec") || name == "input_mode" {
				continue
			}
			found++
			if !strings.Contains(code, `FormValue("`+name+`")`) {
				t.Errorf("%s sends %q, which %s never reads", page, name, source)
			}
		}
		if found < 2 {
			t.Errorf("%s: found %d fields, the pattern no longer matches the template", page, found)
		}
	}
}

var formFieldName = regexp.MustCompile(`<(?:input|select|textarea)[^>]* name="([A-Za-z_]+)"`)
