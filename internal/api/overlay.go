package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/overlay"
	"github.com/erraggy/oastools/parser"
)

// OverlayResponse represents the overlay application result.
type OverlayResponse struct {
	Version        string          `json:"version"`
	ActionsApplied int             `json:"actionsApplied"`
	ActionsSkipped int             `json:"actionsSkipped"`
	Changes        []OverlayChange `json:"changes"`
	Result         string          `json:"result"`
	Format         string          `json:"format"`
	// KeysSorted reports that Result is too large to be put in document
	// order, so each object's keys are in alphabetical order.
	KeysSorted bool `json:"keysSorted,omitempty"`
}

// maxReorderBytes is the largest overlay result put in document order.
const maxReorderBytes = 512 << 10

// OverlayChange represents a single overlay change that was applied.
type OverlayChange struct {
	Target     string `json:"target"`
	Operation  string `json:"operation"`
	MatchCount int    `json:"matchCount"`
}

// maxOverlaySize is the maximum size for overlay files (500KB).
const maxOverlaySize = 500 * 1024

// readOptionalOverlay reads the overlay uploaded in the given file field. It
// returns nil when the field is absent or the file is empty; label names the
// overlay in an error ("pre-join", "post-conversion").
func (h *Handler) readOptionalOverlay(r *http.Request, field, label string) (*overlay.Overlay, builder.Response) {
	file, _, err := r.FormFile(field)
	if err != nil {
		return nil, nil
	}
	defer func() { _ = file.Close() }()

	content, err := io.ReadAll(io.LimitReader(file, maxOverlaySize+1))
	if err != nil {
		return nil, h.renderError(r, http.StatusBadRequest, "READ_FAILED",
			fmt.Sprintf("failed to read %s overlay: %v", label, err))
	}
	if len(content) > maxOverlaySize {
		return nil, h.renderError(r, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE",
			fmt.Sprintf("%s overlay exceeds maximum size of %d bytes", label, maxOverlaySize))
	}
	if len(content) == 0 {
		return nil, nil
	}
	parsed, err := overlay.ParseOverlay(content)
	if err != nil {
		return nil, h.renderError(r, http.StatusBadRequest, "INVALID_OVERLAY",
			fmt.Sprintf("failed to parse %s overlay: %v", label, err))
	}
	return parsed, nil
}

func (h *Handler) handleOverlay(_ context.Context, req *builder.Request) builder.Response {
	r := req.HTTPRequest

	// Read spec input from any supported mode
	specInput, errResp := h.readInput(r, "spec")
	if errResp != nil {
		return errResp
	}

	// Read overlay input with 500KB limit (stricter than default for overlays)
	overlayInput, errResp := h.readInputWithLimit(r, "overlay", maxOverlaySize)
	if errResp != nil {
		return errResp
	}

	// Enrich metrics context
	totalInputBytes := len(specInput.Content) + len(overlayInput.Content)
	format := detectFormat(specInput.Content)
	if ma := getMetricsAttrs(r.Context()); ma != nil {
		ma.enrich("overlay", format, totalInputBytes)
	}

	// Parse spec using oastools
	parseStart := time.Now()
	parseResult, err := parser.ParseWithOptions(parser.WithBytes(specInput.Content))
	h.instruments.recordPackageDuration(r.Context(), "parser", parseStart)
	if err != nil {
		return h.renderError(r, http.StatusBadRequest, "PARSE_FAILED",
			fmt.Sprintf("failed to parse specification: %v", err))
	}

	// Record spec complexity
	stats := parser.GetDocumentStats(parseResult.Document)
	h.instruments.recordSpecComplexity(r.Context(), "overlay", parseResult.Version,
		stats.PathCount, stats.OperationCount, stats.SchemaCount, totalInputBytes)

	// Parse overlay document
	overlayParseStart := time.Now()
	overlayDoc, err := overlay.ParseOverlay(overlayInput.Content)
	h.instruments.recordPackageDuration(r.Context(), "overlay", overlayParseStart)
	if err != nil {
		return h.renderError(r, http.StatusBadRequest, "OVERLAY_PARSE_FAILED",
			fmt.Sprintf("failed to parse overlay document: %v", err))
	}

	// Apply overlay using parse-once pattern
	applier := overlay.NewApplier()
	applyStart := time.Now()
	applyResult, err := applier.ApplyParsed(parseResult, overlayDoc)
	h.instruments.recordPackageDuration(r.Context(), "overlay", applyStart)
	if err != nil {
		return h.renderError(r, http.StatusUnprocessableEntity, "OVERLAY_FAILED",
			fmt.Sprintf("overlay application failed: %v", err))
	}

	// Serialize result in original format
	output, err := serializeDocument(applyResult.Document, format)
	if err != nil {
		slog.Error("failed to serialize overlay result",
			"error", err,
			"format", format,
		)
		return h.renderError(r, http.StatusInternalServerError, "SERIALIZATION_FAILED",
			"failed to serialize overlay result")
	}

	// Reordering reads and writes the result several times over, so a large
	// one keeps the sorted keys it came with, and the page says so.
	keysSorted := len(output) > maxReorderBytes
	if !keysSorted {
		output = inDocumentOrder(output, format)
	}

	// Build response
	result := h.buildOverlayResponse(parseResult, applyResult, output, format)
	result.KeysSorted = keysSorted

	// Content negotiation
	if wantsHTML(r) {
		return h.renderHTML("overlay-result.html", result)
	}

	return builder.JSON(http.StatusOK, result)
}

// inDocumentOrder rewrites a serialized overlay result with its fields in the
// order the other tools write them (openapi, info, paths, components). The
// overlay package returns a generic map, which is written with its keys
// sorted, so the result began with `components`.
//
// Only keys move. The text is read as a document and written again to learn
// the order, and the values stay those of the text given: a document type
// leaves out an empty string or list, false and null, and rounds a large
// integer in a number field, all of which an overlay may have just written.
// Text that cannot be read as a document is returned as it came.
func inDocumentOrder(serialized, format string) string {
	parsed, err := parser.ParseWithOptions(
		parser.WithBytes([]byte(serialized)),
		parser.WithValidateStructure(false),
	)
	if err != nil {
		return serialized
	}
	// The order is read from the YAML form: the JSON form of a document that
	// holds extensions is written from a map, with its keys sorted.
	reference, err := serializeDocument(parsed.Document, "yaml")
	if err != nil {
		return serialized
	}
	ordered, ok := reorderKeys(serialized, reference, format)
	if !ok {
		return serialized
	}
	return ordered
}

func (h *Handler) buildOverlayResponse(parseResult *parser.ParseResult, applyResult *overlay.ApplyResult, output, format string) OverlayResponse {
	changes := make([]OverlayChange, 0, len(applyResult.Changes))
	for _, change := range applyResult.Changes {
		changes = append(changes, OverlayChange{
			Target:     change.Target,
			Operation:  change.Operation,
			MatchCount: change.MatchCount,
		})
	}

	return OverlayResponse{
		Version:        parseResult.Version,
		ActionsApplied: applyResult.ActionsApplied,
		ActionsSkipped: applyResult.ActionsSkipped,
		Changes:        changes,
		Result:         output,
		Format:         format,
	}
}
