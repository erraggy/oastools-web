package api

import (
	"context"
	"fmt"
	"go/token"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/generator"
	"github.com/erraggy/oastools/parser"
)

// maxShownBytes is how much generated code one result carries. A document of
// the largest size accepted can generate several megabytes of Go, more than a
// page can show, so a file is shown whole while the total stays within this,
// and one that does not fit is named with its size.
const maxShownBytes = 512 << 10

// maxGenerateSpecBytes is the largest document the page generates from.
// Generation costs far more memory than the other tools (about 270 MB for a
// 1.9 MB document), and several requests run at once.
const maxGenerateSpecBytes = 512 << 10

// maxPackageNameBytes bounds the package name, which is written into every
// generated file.
const maxPackageNameBytes = 64

// maxShownIssues is how many generator notes one result lists. The rest are
// counted.
const maxShownIssues = 100

// Values of the form's output field.
const (
	outputTypes  = "types"
	outputClient = "client"
	outputServer = "server"
	outputAll    = "all"
)

// GenerateResponse represents the generation result.
type GenerateResponse struct {
	Version     string          `json:"version"`
	PackageName string          `json:"packageName"`
	Output      string          `json:"output"`
	Files       []GeneratedFile `json:"files"`
	// OmittedFiles counts the files named in Files without their content.
	OmittedFiles int             `json:"omittedFiles,omitempty"`
	Issues       []GenerateIssue `json:"issues,omitempty"`
	// OmittedIssues counts the notes past the first maxShownIssues.
	OmittedIssues int `json:"omittedIssues,omitempty"`
	Types         int `json:"types"`
	// Operations is the generator's own count of operations. oastools
	// v1.75.0 counts them as it writes the client, so the figure is zero for
	// a server written alone.
	Operations int `json:"operations"`
}

// GeneratedFile is one file the generator wrote.
type GeneratedFile struct {
	Name    string `json:"name"`
	Content string `json:"content,omitempty"`
	Bytes   int    `json:"bytes"`
	Lines   int    `json:"lines"`
	// Omitted reports that Content was left out because the result was
	// already at its size limit. Bytes and Lines still describe the file.
	Omitted bool `json:"omitted,omitempty"`
}

// GenerateIssue is something the generator reported about the document.
type GenerateIssue struct {
	Severity string `json:"severity"`
	Path     string `json:"path"`
	Message  string `json:"message"`
}

func (h *Handler) handleGenerate(_ context.Context, req *builder.Request) builder.Response {
	r := req.HTTPRequest

	input, errResp := h.readInputWithLimit(r, "spec", maxGenerateSpecBytes)
	if errResp != nil {
		return errResp
	}

	sourceFormat := detectFormat(input.Content)
	if ma := getMetricsAttrs(r.Context()); ma != nil {
		ma.enrich("generate", sourceFormat, len(input.Content))
	}

	output := r.FormValue("output")
	if output == "" {
		output = outputClient
	}
	switch output {
	case outputTypes, outputClient, outputServer, outputAll:
	default:
		return h.renderError(r, http.StatusBadRequest, "INVALID_OUTPUT",
			fmt.Sprintf("unknown output %q: choose types, client, server or all", output))
	}

	// The generator writes the package name into each file as given, so a
	// name Go cannot use is refused here.
	packageName := strings.TrimSpace(r.FormValue("packageName"))
	if packageName == "" {
		packageName = "api"
	}
	if len(packageName) > maxPackageNameBytes || !isPackageName(packageName) {
		return h.renderError(r, http.StatusBadRequest, "INVALID_PACKAGE",
			fmt.Sprintf("%q cannot name a Go package: use at most %d lowercase letters, digits and underscores, starting with a letter, and no Go keyword", shortened(packageName), maxPackageNameBytes))
	}

	parseStart := time.Now()
	parseResult, err := parser.ParseWithOptions(parser.WithBytes(input.Content))
	h.instruments.recordPackageDuration(r.Context(), "parser", parseStart)
	if err != nil {
		return h.renderError(r, http.StatusBadRequest, "PARSE_FAILED",
			fmt.Sprintf("failed to parse specification: %v", err))
	}

	stats := parser.GetDocumentStats(parseResult.Document)
	h.instruments.recordSpecComplexity(r.Context(), "generator", parseResult.Version,
		stats.PathCount, stats.OperationCount, stats.SchemaCount, len(input.Content))

	// Generate from the parsed document. Types are always written, since the
	// client and the server are written in terms of them.
	genStart := time.Now()
	genResult, err := generator.GenerateWithOptions(
		generator.WithParsed(*parseResult),
		generator.WithPackageName(packageName),
		generator.WithTypes(true),
		generator.WithClient(output == outputClient || output == outputAll),
		generator.WithServer(output == outputServer || output == outputAll),
		generator.WithMaxOutputBytes(maxGeneratedBytes),
	)
	h.instruments.recordPackageDuration(r.Context(), "generator", genStart)
	if err != nil {
		// The generator refuses a document with parse errors by their count,
		// so name them.
		shown := parseErrorLines(parseResult.Errors)
		details := make([]ErrorDetail, 0, len(shown.lines))
		for _, line := range shown.lines {
			details = append(details, ErrorDetail{Code: "PARSE_ERROR", Message: line})
		}
		return h.renderErrorDetails(r, http.StatusUnprocessableEntity, "GENERATE_FAILED",
			refusalMessage("generation failed", err, "generate"), details, shown.omitted)
	}

	// Where no Go toolchain is installed, as on this site's server, the
	// generator cannot run its import and format pass: it warns once for each
	// file it builds and says nothing about the files written from templates.
	// The files are shown as the generator left them, and one note says what
	// was not done to any of them.
	_, lookErr := exec.LookPath("go")
	noToolchain := lookErr != nil

	files := make([]GeneratedFile, 0, len(genResult.Files))
	for _, f := range genResult.Files {
		content := string(f.Content)
		files = append(files, GeneratedFile{
			Name:    f.Name,
			Content: content,
			Bytes:   len(content),
			Lines:   strings.Count(content, "\n"),
		})
	}
	files, omitted := shownWithin(files, maxShownBytes)

	issues := make([]GenerateIssue, 0, min(len(genResult.Issues), maxShownIssues)+1)
	if noToolchain {
		issues = append(issues, GenerateIssue{Severity: "warning", Message: noToolchainNote})
	}
	listed, omittedIssues := 0, 0
	for _, issue := range genResult.Issues {
		if noToolchain && strings.Contains(issue.Message, goCommandMissing) {
			continue // the note above stands for these, one per file
		}
		if listed == maxShownIssues {
			omittedIssues++
			continue
		}
		listed++
		issues = append(issues, GenerateIssue{
			Severity: issue.Severity.String(),
			Path:     issue.Path,
			Message:  issue.Message,
		})
	}

	result := GenerateResponse{
		Version:       parseResult.Version,
		PackageName:   genResult.PackageName,
		Output:        output,
		Files:         files,
		OmittedFiles:  omitted,
		Issues:        issues,
		OmittedIssues: omittedIssues,
		Types:         genResult.GeneratedTypes,
		Operations:    genResult.GeneratedOperations,
	}

	if wantsHTML(r) {
		return h.renderHTML("generate-result.html", result)
	}
	return builder.JSON(http.StatusOK, result)
}

// goCommandMissing is how the generator's format warning reads when the go
// command is not installed.
const goCommandMissing = "go command required"

// noToolchainNote is the one note that stands for those warnings.
const noToolchainNote = "This server has no Go toolchain, so the generator's format and import pass did not run. A file may not be gofmt formatted, and an import may be missing or unused: run goimports on the files you download, which does both, or generate locally with the oastools CLI"

// shortened returns text cut to a length fit for an error message. The cut may
// split a character, so the result is written with %q.
func shortened(text string) string {
	const limit = 80
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "..."
}

// isPackageName reports whether name can follow the package keyword, written
// the way Go packages are: lowercase ASCII letters, digits and underscores.
func isPackageName(name string) bool {
	if !token.IsIdentifier(name) {
		return false
	}
	for i, c := range name {
		lower := c >= 'a' && c <= 'z'
		digit := c >= '0' && c <= '9'
		if !lower && (i == 0 || (!digit && c != '_')) {
			return false
		}
	}
	return true
}

// shownWithin returns files with the content of each one kept whole while the
// total stays within limit, and how many had theirs left out. A file is never
// cut short: one that does not fit is marked Omitted and keeps its name, size
// and line count, and a smaller file after it is still shown.
func shownWithin(files []GeneratedFile, limit int) ([]GeneratedFile, int) {
	out := make([]GeneratedFile, len(files))
	used, omitted := 0, 0
	for i, f := range files {
		if used+f.Bytes > limit {
			f.Content = ""
			f.Omitted = true
			omitted++
		} else {
			used += f.Bytes
		}
		out[i] = f
	}
	return out, omitted
}
