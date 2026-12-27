package api

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/erraggy/oastools-web/internal/config"
)

// petstoreExample is the example the generate page offers first.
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
			// The count is the generator's own. For a server alone it
			// differs between library releases, so it is not held here.
			switch tt.output {
			case "types":
				if got.Operations != 0 {
					t.Errorf("operations %d, want 0 for types alone", got.Operations)
				}
			case "", "client", "all":
				if got.Operations != 4 {
					t.Errorf("operations %d, want the example's 4", got.Operations)
				}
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
		if msg := errorMessage(t, body); !strings.Contains(msg, `"`+name+`"`) || !strings.Contains(msg, "no Go keyword") {
			t.Errorf("package %q: message %q does not name it", name, msg)
		}
	}
	// The name is written into every file, so its length is bounded, and the
	// refusal does not carry the whole of a long one back.
	if status, _ := generateWith(t, h, petstoreExample(t), map[string]string{"packageName": strings.Repeat("a", maxPackageNameBytes)}); status != http.StatusOK {
		t.Errorf("a name of %d letters: status %d, want 200", maxPackageNameBytes, status)
	}
	status, body := generateWith(t, h, petstoreExample(t), map[string]string{"packageName": strings.Repeat("a", maxPackageNameBytes+1)})
	if status != http.StatusBadRequest {
		t.Fatalf("a name of %d letters: status %d, want 400", maxPackageNameBytes+1, status)
	}
	if msg := errorMessage(t, body); len(msg) > 300 || !strings.Contains(msg, "at most 64") {
		t.Errorf("message %q, want the limit named", msg)
	}
	status, body = generateWith(t, h, petstoreExample(t), map[string]string{"packageName": "a" + strings.Repeat("é", 5000)})
	if msg := errorMessage(t, body); status != http.StatusBadRequest || len(msg) > 300 || !utf8.ValidString(msg) {
		t.Errorf("status %d, message of %d bytes, want a short refusal in valid UTF-8", status, len(msg))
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

// The site's server has no Go toolchain, where the generator warns for each
// file it builds that the go command is required.
func TestGenerateSaysSoWhereNoGoCommandIs(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	h := newTestHandler(t)
	status, body := generateWith(t, h, petstoreExample(t), map[string]string{"output": "all"})
	got, ok := body.(GenerateResponse)
	if status != http.StatusOK || !ok {
		t.Fatalf("status %d, body %+v", status, body)
	}
	// The generated README states each file's line count, so the files are
	// shown as the generator wrote them.
	readme := ""
	for _, f := range got.Files {
		if f.Name == "README.md" {
			readme = f.Content
		}
	}
	for _, f := range got.Files {
		if strings.HasSuffix(f.Name, ".go") && !strings.Contains(readme, fmt.Sprintf("| %d |", f.Lines)) && !strings.Contains(readme, fmt.Sprintf("%d lines", f.Lines)) {
			t.Errorf("%s has %d lines, which the generated README does not state:\n%s", f.Name, f.Lines, readme)
		}
	}
	if len(got.Issues) != 1 || got.Issues[0] != (GenerateIssue{Severity: "warning", Message: noToolchainNote}) {
		t.Errorf("notes %+v, want the one note that the import pass did not run", got.Issues)
	}
}

// With a toolchain no note is added: the example has none of its own.
func TestGenerateAddsNoNoteWhereTheGoCommandIs(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command on PATH")
	}
	h := newTestHandler(t)
	_, body := generateWith(t, h, petstoreExample(t), map[string]string{"output": "all"})
	got, _ := body.(GenerateResponse)
	if len(got.Issues) != 0 {
		t.Errorf("notes %+v, want none for the example", got.Issues)
	}
}

func TestGenerateListsTheFirstHundredNotes(t *testing.T) {
	var doc strings.Builder
	doc.WriteString("openapi: \"3.0.3\"\ninfo:\n  title: Unions\n  version: \"1\"\npaths: {}\ncomponents:\n  schemas:\n")
	for i := range 130 {
		fmt.Fprintf(&doc, "    U%03d:\n      oneOf:\n        - type: string\n        - type: integer\n", i)
	}
	h := newTestHandler(t)
	status, body := generateWith(t, h, doc.String(), map[string]string{"output": "types"})
	got, ok := body.(GenerateResponse)
	if status != http.StatusOK || !ok {
		t.Fatalf("status %d, body %+v", status, body)
	}
	if len(got.Issues) != maxShownIssues || got.OmittedIssues != 30 {
		t.Errorf("listed %d notes and counted %d more, want %d and 30", len(got.Issues), got.OmittedIssues, maxShownIssues)
	}
	if got.Issues[0].Path != "components.schemas.U000" {
		t.Errorf("first note is at %q, want the first schema", got.Issues[0].Path)
	}

	// The toolchain note comes first and takes none of the hundred places,
	// and the generator's warning for each file it stands for takes none.
	t.Setenv("PATH", t.TempDir())
	_, body = generateWith(t, h, doc.String(), map[string]string{"output": "all"})
	got, _ = body.(GenerateResponse)
	if len(got.Issues) != maxShownIssues+1 || got.OmittedIssues != 30 || got.Issues[0].Message != noToolchainNote || got.Issues[1].Path != "components.schemas.U000" {
		t.Errorf("without a toolchain: listed %d notes, counted %d more, first %+v", len(got.Issues), got.OmittedIssues, got.Issues[0])
	}
	for _, issue := range got.Issues {
		if strings.Contains(issue.Message, goCommandMissing) {
			t.Errorf("the generator's per-file warning is listed beside the note that stands for it: %+v", issue)
		}
	}
	page := h.renderHTML("generate-result.html", got)
	if html, _ := page.Body().(string); !strings.Contains(html, "30 more notes are not shown") || !strings.Contains(html, "101+ notes") {
		t.Error("the page does not say that 30 notes are not shown")
	}
}

func TestGenerateRefusesADocumentOverItsLimit(t *testing.T) {
	h := newTestHandler(t)
	big := petstoreExample(t) + "x-padding: " + strings.Repeat("a", maxGenerateSpecBytes) + "\n"
	if status, _ := generateWith(t, h, big, nil); status != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d, want 413 for a document over %d bytes", status, maxGenerateSpecBytes)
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
	for _, want := range []string{"types.go", "client.go", "package api", "language-go", "4 operations", "3 types"} {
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

func TestGeneratePageIsServedAndLinked(t *testing.T) {
	h := newTestHandler(t)
	home := httptest.NewRecorder()
	h.ServeHTTP(home, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, page := range []string{"/generate"} {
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

// Every field the page sends is one its handler reads.
func TestGeneratePageFieldsAreReadByItsHandler(t *testing.T) {
	for page, source := range map[string]string{"generate.html": "generate.go"} {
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
