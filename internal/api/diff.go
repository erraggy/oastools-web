package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/differ"
	"github.com/erraggy/oastools/parser"
)

// DiffResponse represents the diff result.
type DiffResponse struct {
	Mode        string       `json:"mode"`
	InfoHidden  bool         `json:"infoHidden"`
	BaseVersion string       `json:"baseVersion"`
	HeadVersion string       `json:"headVersion"`
	Summary     DiffSummary  `json:"summary"`
	Changes     []DiffChange `json:"changes"`
}

// The values of the diff form's mode field, and of DiffResponse.Mode.
const (
	diffModeSimple   = "simple"
	diffModeBreaking = "breaking"
)

// DiffSummary contains summary statistics of the diff.
type DiffSummary struct {
	Total    int `json:"total"`
	Breaking int `json:"breaking"`
	Warnings int `json:"warnings"`
	Info     int `json:"info"`
}

// DiffChange represents a single change in the diff.
type DiffChange struct {
	Path     string `json:"path"`
	Type     string `json:"type"`
	Category string `json:"category"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

func (h *Handler) handleDiff(_ context.Context, req *builder.Request) builder.Response {
	r := req.HTTPRequest

	// Read base input from any supported mode
	baseInput, errResp := h.readInput(r, "base")
	if errResp != nil {
		return errResp
	}

	// Read head input from any supported mode
	headInput, errResp := h.readInput(r, "head")
	if errResp != nil {
		return errResp
	}

	// Enrich metrics context
	totalInputBytes := len(baseInput.Content) + len(headInput.Content)
	format := detectFormat(baseInput.Content)
	if ma := getMetricsAttrs(r.Context()); ma != nil {
		ma.enrich("diff", format, totalInputBytes)
	}

	// Parse options
	modeStr := r.FormValue("mode")
	mode := differ.ModeBreaking
	if modeStr == diffModeSimple {
		mode = differ.ModeSimple
	}
	includeInfo := r.FormValue("includeInfo") != "off"

	// Parse both specifications
	baseParseStart := time.Now()
	baseResult, err := parser.ParseWithOptions(parser.WithBytes(baseInput.Content))
	h.instruments.recordPackageDuration(r.Context(), "parser", baseParseStart)
	if err != nil {
		return h.renderError(r, http.StatusBadRequest, "PARSE_FAILED",
			fmt.Sprintf("failed to parse base specification: %v", err))
	}

	headParseStart := time.Now()
	headResult, err := parser.ParseWithOptions(parser.WithBytes(headInput.Content))
	h.instruments.recordPackageDuration(r.Context(), "parser", headParseStart)
	if err != nil {
		return h.renderError(r, http.StatusBadRequest, "PARSE_FAILED",
			fmt.Sprintf("failed to parse head specification: %v", err))
	}

	// Record spec complexity from base spec
	stats := parser.GetDocumentStats(baseResult.Document)
	h.instruments.recordSpecComplexity(r.Context(), "differ", baseResult.Version,
		stats.PathCount, stats.OperationCount, stats.SchemaCount, totalInputBytes)

	// Diff using parse-once pattern
	d := differ.New()
	d.Mode = mode
	d.IncludeInfo = includeInfo
	diffStart := time.Now()
	diffResult, err := d.DiffParsed(*baseResult, *headResult)
	h.instruments.recordPackageDuration(r.Context(), "differ", diffStart)
	if err != nil {
		return h.renderError(r, http.StatusUnprocessableEntity, "DIFF_FAILED",
			fmt.Sprintf("diff operation failed: %v", err))
	}

	// Build response
	result := h.buildDiffResponse(baseResult, headResult, diffResult, mode, includeInfo)

	// Content negotiation
	if wantsHTML(r) {
		return h.renderHTML("diff-result.html", result)
	}

	return builder.JSON(http.StatusOK, result)
}

// buildDiffResponse reports severities only in breaking mode. Simple mode
// judges none: the differ leaves each change's severity at its zero value,
// which reads as "error", so passing it on would call every difference breaking.
func (h *Handler) buildDiffResponse(baseResult, headResult *parser.ParseResult, diffResult *differ.DiffResult, mode differ.DiffMode, includeInfo bool) DiffResponse {
	changes := make([]DiffChange, 0, len(diffResult.Changes))
	judged := mode == differ.ModeBreaking

	for _, change := range diffResult.Changes {
		c := DiffChange{
			Path:     change.Path,
			Type:     string(change.Type),
			Category: string(change.Category),
			Message:  change.Message,
		}
		if judged {
			c.Severity = change.Severity.String()
		}
		changes = append(changes, c)
	}

	resp := DiffResponse{
		Mode:        diffModeSimple,
		InfoHidden:  !includeInfo,
		BaseVersion: baseResult.Version,
		HeadVersion: headResult.Version,
		Summary:     DiffSummary{Total: len(diffResult.Changes)},
		Changes:     changes,
	}
	if judged {
		resp.Mode = diffModeBreaking
		resp.Summary.Breaking = diffResult.BreakingCount
		resp.Summary.Warnings = diffResult.WarningCount
		resp.Summary.Info = diffResult.InfoCount
	}
	return resp
}
