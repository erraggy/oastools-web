package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/converter"
	"github.com/erraggy/oastools/parser"
)

// ConvertResponse represents the conversion result.
type ConvertResponse struct {
	SourceVersion string            `json:"sourceVersion"`
	TargetVersion string            `json:"targetVersion"`
	Issues        []ConversionIssue `json:"issues"`
	// OmittedIssues counts the issues found and not listed.
	OmittedIssues int    `json:"omittedIssues,omitempty"`
	Result        string `json:"result"`
	Format        string `json:"format"`
}

// TotalIssues is how many issues were found, listed or not.
func (r ConvertResponse) TotalIssues() int { return len(r.Issues) + r.OmittedIssues }

// ConversionIssue represents a single conversion issue or warning.
type ConversionIssue struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (h *Handler) handleConvert(_ context.Context, req *builder.Request) builder.Response {
	r := req.HTTPRequest

	// Read input from any supported mode (file, paste, URL)
	input, errResp := h.readInput(r, "spec")
	if errResp != nil {
		return errResp
	}

	// Enrich metrics context
	format := detectFormat(input.Content)
	if ma := getMetricsAttrs(r.Context()); ma != nil {
		ma.enrich("convert", format, len(input.Content))
	}

	// Get target version
	targetVersion := r.FormValue("target")
	if err := validateTargetVersion(targetVersion); err != nil {
		return h.renderError(r, http.StatusBadRequest, "INVALID_TARGET", err.Error())
	}
	targetVersion = fullTargetVersion(targetVersion)

	// A checked box sends "on"; the hidden field after includeInfo sends "off"
	// when the box is unchecked, and a client that sends neither gets the default.
	strict := r.FormValue("strict") == "on"
	includeInfo := r.FormValue("includeInfo") != "off"

	// Read optional overlay files
	preOverlay, errResp := h.readOptionalOverlay(r, "preOverlay", "pre-conversion")
	if errResp != nil {
		return errResp
	}
	postOverlay, errResp := h.readOptionalOverlay(r, "postOverlay", "post-conversion")
	if errResp != nil {
		return errResp
	}

	// Parse using oastools
	parseStart := time.Now()
	parseResult, err := parser.ParseWithOptions(parser.WithBytes(input.Content))
	h.instruments.recordPackageDuration(r.Context(), "parser", parseStart)
	if err != nil {
		return h.renderError(r, http.StatusBadRequest, "PARSE_FAILED",
			fmt.Sprintf("failed to parse specification: %v", err))
	}

	// Record spec complexity
	stats := parser.GetDocumentStats(parseResult.Document)
	h.instruments.recordSpecComplexity(r.Context(), "converter", parseResult.Version,
		stats.PathCount, stats.OperationCount, stats.SchemaCount, len(input.Content))

	// Build conversion options
	opts := []converter.Option{
		converter.WithParsed(*parseResult),
		converter.WithTargetVersion(targetVersion),
		converter.WithStrictMode(strict),
		converter.WithIncludeInfo(includeInfo),
		converter.WithMaxIssues(maxListed),
		converter.WithMaxIssueBytes(maxListedBytes),
		converter.WithMaxOutputBytes(maxConvertedBytes),
	}
	if preOverlay != nil {
		opts = append(opts, converter.WithPreConversionOverlay(preOverlay))
	}
	if postOverlay != nil {
		opts = append(opts, converter.WithPostConversionOverlay(postOverlay))
	}

	// Convert using options pattern
	convertStart := time.Now()
	convertResult, err := converter.ConvertWithOptions(opts...)
	h.instruments.recordPackageDuration(r.Context(), "converter", convertStart)
	if err != nil {
		// A strict refusal comes with the result, whose issues say why.
		var details []ErrorDetail
		omitted := 0
		if convertResult != nil {
			details = refusalDetails(convertResult.Issues)
			omitted = convertResult.CriticalCount + convertResult.WarningCount - len(details)
		}
		return h.renderErrorDetails(r, http.StatusUnprocessableEntity, "CONVERSION_FAILED",
			refusalMessage("conversion failed", err, "convert"), details, omitted)
	}

	// Serialize result in preferred format
	output, err := serializeDocument(convertResult.Document, format)
	if err != nil {
		slog.Error("failed to serialize conversion result",
			"error", err,
			"format", format,
		)
		return h.renderError(r, http.StatusInternalServerError, "SERIALIZATION_FAILED",
			"failed to serialize converted specification")
	}

	// Build response
	result := h.buildConvertResponse(parseResult, targetVersion, convertResult, output, format)

	// Content negotiation
	if wantsHTML(r) {
		return h.renderHTML("convert-result.html", result)
	}

	return builder.JSON(http.StatusOK, result)
}

func (h *Handler) buildConvertResponse(parseResult *parser.ParseResult, targetVersion string, convResult *converter.ConversionResult, output, format string) ConvertResponse {
	issues := make([]ConversionIssue, 0, len(convResult.Issues))
	for _, issue := range convResult.Issues {
		issues = append(issues, ConversionIssue{
			Path:    issue.Path,
			Message: issue.Message,
		})
	}

	return ConvertResponse{
		SourceVersion: parseResult.Version,
		TargetVersion: targetVersion,
		Issues:        issues,
		OmittedIssues: convResult.OmittedIssues,
		Result:        output,
		Format:        format,
	}
}

// validateTargetVersion checks if the target version is valid.
func validateTargetVersion(version string) error {
	switch version {
	case "2.0", "3.0", "3.0.0", "3.0.1", "3.0.2", "3.0.3", "3.1", "3.1.0", "3.2", "3.2.0":
		return nil
	default:
		return fmt.Errorf("unsupported version: %s (valid: 2.0, 3.0, 3.1, 3.2)", version)
	}
}

// refusalDetails lists the issues that make strict mode refuse a conversion:
// every one but the informational notes, which refuse nothing.
func refusalDetails(issues []converter.ConversionIssue) []ErrorDetail {
	var details []ErrorDetail
	for _, issue := range issues {
		if issue.Severity == converter.SeverityInfo {
			continue
		}
		details = append(details, ErrorDetail{
			Code:    issue.Severity.String(),
			Message: issue.Path + ": " + issue.Message,
		})
	}
	return details
}

// fullTargetVersion gives a version chosen by its minor number the patch number
// the converter writes into the document: the openapi field is a full version
// number, so "3.0" on its own is not a value the field can hold.
func fullTargetVersion(version string) string {
	switch version {
	case "3.0":
		return "3.0.3"
	case "3.1":
		return "3.1.0"
	case "3.2":
		return "3.2.0"
	default:
		return version
	}
}

// detectFormat detects whether the content is JSON or YAML.
func detectFormat(content []byte) string {
	for _, b := range content {
		switch b {
		case ' ', '\t', '\n', '\r':
			continue
		case '{', '[':
			return "json"
		default:
			return "yaml"
		}
	}
	return "yaml"
}
