package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/parser"
	"github.com/erraggy/oastools/validator"
	"go.yaml.in/yaml/v4"
)

// ValidateResponse represents the validation result.
type ValidateResponse struct {
	Valid bool `json:"valid"`
	// StructureSkipped says the parser's structure check was switched off, so
	// Valid speaks for the remaining checks only.
	StructureSkipped bool              `json:"structureSkipped,omitempty"`
	Version          string            `json:"version"`
	Errors           []ValidationIssue `json:"errors"`
	Warnings         []ValidationIssue `json:"warnings"`
	// OmittedErrors and OmittedWarnings count what was found and not listed.
	// The figures in Statistics include them.
	OmittedErrors   int             `json:"omittedErrors,omitempty"`
	OmittedWarnings int             `json:"omittedWarnings,omitempty"`
	Statistics      ValidationStats `json:"statistics"`
}

// TotalErrors is how many errors were found, listed or not.
func (r ValidateResponse) TotalErrors() int { return len(r.Errors) + r.OmittedErrors }

// TotalWarnings is how many warnings were found, listed or not.
func (r ValidateResponse) TotalWarnings() int { return len(r.Warnings) + r.OmittedWarnings }

// ValidationIssue represents a single validation error or warning.
type ValidationIssue struct {
	Path             string `json:"path"`
	Message          string `json:"message"`
	Severity         string `json:"severity"`
	OperationContext string `json:"operationContext,omitempty"`
}

// ValidationStats contains document statistics.
type ValidationStats struct {
	Paths      int `json:"paths"`
	Operations int `json:"operations"`
	Schemas    int `json:"schemas"`
	Errors     int `json:"errors"`
	Warnings   int `json:"warnings"`
}

// ErrorResponse represents an API error.
type ErrorResponse struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail contains error information.
type ErrorDetail struct {
	Code    string        `json:"code"`
	Message string        `json:"message"`
	Details []ErrorDetail `json:"details,omitempty"`
	// OmittedDetails counts the reasons found and not listed in Details.
	OmittedDetails int `json:"omittedDetails,omitempty"`
}

func (h *Handler) handleValidate(_ context.Context, req *builder.Request) builder.Response {
	r := req.HTTPRequest

	// Read input from any supported mode (file, paste, URL)
	input, errResp := h.readInput(r, "spec")
	if errResp != nil {
		return errResp
	}

	// Enrich metrics context
	format := detectFormat(input.Content)
	if ma := getMetricsAttrs(r.Context()); ma != nil {
		ma.enrich("validate", format, len(input.Content))
	}

	// Parse options
	strict := r.FormValue("strict") == "on"
	includeWarnings := r.FormValue("includeWarnings") != "off" // Default to true (checked by default)
	validateStructure := r.FormValue("validateStructure") != "off"

	// Parse using oastools
	parseStart := time.Now()
	parseResult, err := parser.ParseWithOptions(
		parser.WithBytes(input.Content),
		parser.WithValidateStructure(validateStructure),
	)
	h.instruments.recordPackageDuration(r.Context(), "parser", parseStart)
	if err != nil {
		return h.renderError(r, http.StatusBadRequest, "PARSE_FAILED",
			fmt.Sprintf("failed to parse specification: %v", err))
	}

	// Record spec complexity
	stats := parser.GetDocumentStats(parseResult.Document)
	h.instruments.recordSpecComplexity(r.Context(), "validator", parseResult.Version,
		stats.PathCount, stats.OperationCount, stats.SchemaCount, len(input.Content))

	// Validate using parse-once pattern
	v := validator.New()
	v.StrictMode = strict
	v.IncludeWarnings = includeWarnings
	v.ValidateStructure = validateStructure
	v.MaxIssues = maxListed
	v.MaxIssueBytes = maxListedBytes
	validateStart := time.Now()
	validationResult, err := v.ValidateParsed(*parseResult)
	h.instruments.recordPackageDuration(r.Context(), "validator", validateStart)
	if err != nil {
		return h.renderError(r, http.StatusBadRequest, "VALIDATION_FAILED",
			fmt.Sprintf("validation error: %v", err))
	}

	// Build response
	result := h.buildValidateResponse(validationResult)
	result.StructureSkipped = !validateStructure

	// Content negotiation
	if wantsHTML(r) {
		return h.renderHTML("validation-result.html", result)
	}

	return builder.JSON(http.StatusOK, result)
}

func (h *Handler) buildValidateResponse(valResult *validator.ValidationResult) ValidateResponse {
	errors := make([]ValidationIssue, 0, len(valResult.Errors))
	for _, e := range valResult.Errors {
		issue := ValidationIssue{
			Path:     e.Path,
			Message:  e.Message,
			Severity: "error",
		}
		if e.OperationContext != nil && !e.OperationContext.IsEmpty() {
			issue.OperationContext = e.OperationContext.String()
		}
		errors = append(errors, issue)
	}

	warnings := make([]ValidationIssue, 0, len(valResult.Warnings))
	for _, w := range valResult.Warnings {
		issue := ValidationIssue{
			Path:     w.Path,
			Message:  w.Message,
			Severity: "warning",
		}
		if w.OperationContext != nil && !w.OperationContext.IsEmpty() {
			issue.OperationContext = w.OperationContext.String()
		}
		warnings = append(warnings, issue)
	}

	return ValidateResponse{
		Valid:           valResult.Valid,
		Version:         valResult.Version,
		Errors:          errors,
		Warnings:        warnings,
		OmittedErrors:   valResult.OmittedErrors,
		OmittedWarnings: valResult.OmittedWarnings,
		Statistics: ValidationStats{
			Paths:      valResult.Stats.PathCount,
			Operations: valResult.Stats.OperationCount,
			Schemas:    valResult.Stats.SchemaCount,
			Errors:     valResult.ErrorCount,
			Warnings:   valResult.WarningCount,
		},
	}
}

func (h *Handler) handleSpec(_ context.Context, req *builder.Request) builder.Response {
	accept := req.HTTPRequest.Header.Get("Accept")

	// Return JSON if explicitly requested
	if strings.Contains(accept, "application/json") {
		return builder.JSON(http.StatusOK, h.server.Spec)
	}

	// Default to YAML
	yamlBytes, err := yaml.Marshal(h.server.Spec)
	if err != nil {
		return builder.Error(http.StatusInternalServerError, "failed to serialize spec")
	}

	return builder.NewResponse(http.StatusOK).
		Binary("text/yaml; charset=utf-8", yamlBytes)
}
