package api

import (
	"context"
	"fmt"
	"go/token"
	"net/http"
	"strings"
	"time"

	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/generator"
	"github.com/erraggy/oastools/parser"
)

// maxShownBytes is how much generated code one result carries. A document of
// the largest size accepted can generate several megabytes of Go, more than a
// page can show, so files are shown whole until this much is used and the rest
// are named with their size.
const maxShownBytes = 512 << 10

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
	Types        int             `json:"types"`
	// ClientMethods counts the operations the client has a method for. It is
	// zero when no client was asked for.
	ClientMethods int `json:"clientMethods"`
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

	input, errResp := h.readInput(r, "spec")
	if errResp != nil {
		return errResp
	}

	format := detectFormat(input.Content)
	if ma := getMetricsAttrs(r.Context()); ma != nil {
		ma.enrich("generate", format, len(input.Content))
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
	if !isPackageName(packageName) {
		return h.renderError(r, http.StatusBadRequest, "INVALID_PACKAGE",
			fmt.Sprintf("%q cannot name a Go package: use lowercase letters, digits and underscores, starting with a letter", packageName))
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
	)
	h.instruments.recordPackageDuration(r.Context(), "generator", genStart)
	if err != nil {
		// The generator refuses a document with parse errors by their count,
		// so name them.
		details := make([]ErrorDetail, 0, len(parseResult.Errors))
		for _, parseErr := range parseResult.Errors {
			details = append(details, ErrorDetail{Code: "PARSE_ERROR", Message: parseErr.Error()})
		}
		return h.renderErrorDetails(r, http.StatusUnprocessableEntity, "GENERATE_FAILED",
			fmt.Sprintf("generation failed: %v", err), details)
	}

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

	issues := make([]GenerateIssue, 0, len(genResult.Issues))
	for _, issue := range genResult.Issues {
		issues = append(issues, GenerateIssue{
			Severity: issue.Severity.String(),
			Path:     issue.Path,
			Message:  issue.Message,
		})
	}

	result := GenerateResponse{
		Version:      parseResult.Version,
		PackageName:  genResult.PackageName,
		Output:       output,
		Files:        files,
		OmittedFiles: omitted,
		Issues:       issues,
		Types:        genResult.GeneratedTypes,
		// The generator counts operations as it writes the client: the
		// figure is zero for types or a server written alone.
		ClientMethods: genResult.GeneratedOperations,
	}

	if wantsHTML(r) {
		return h.renderHTML("generate-result.html", result)
	}
	return builder.JSON(http.StatusOK, result)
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
