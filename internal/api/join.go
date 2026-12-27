package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/joiner"
	"github.com/erraggy/oastools/parser"
)

// JoinResponse represents the join result.
type JoinResponse struct {
	FileCount      int                 `json:"fileCount"`
	Version        string              `json:"version"`
	CollisionCount int                 `json:"collisionCount"`
	Warnings       []string            `json:"warnings"`
	Consolidations []ConsolidationInfo `json:"consolidations,omitempty"`
	Result         string              `json:"result"`
	Format         string              `json:"format"`
}

// ConsolidationInfo reports one group that semantic deduplication folded into a
// single surviving schema name. Populated only when the deduplication report is
// requested.
type ConsolidationInfo struct {
	Survivor          string       `json:"survivor"`
	SurvivorGenerated bool         `json:"survivorGenerated"`
	Folded            []FoldedInfo `json:"folded"`
}

// FoldedInfo is one name consolidated into a ConsolidationInfo's survivor.
type FoldedInfo struct {
	Name string `json:"name"`
	// Generated reports whether a collision rename produced this name rather
	// than a source document declaring it.
	Generated bool `json:"generated"`
	// Pointer reports whether the joined document still carries this name as a
	// $ref to the survivor, rather than having removed it outright.
	Pointer bool `json:"pointer"`
}

// maxJoinFileSize is the maximum size for each file in a join operation (1MB).
const maxJoinFileSize = 1024 * 1024

func (h *Handler) handleJoin(_ context.Context, req *builder.Request) builder.Response {
	r := req.HTTPRequest

	// Parse multipart form - allow up to 5 files at 1MB each (5MB total)
	const joinMaxSize = 5 * maxJoinFileSize
	if err := r.ParseMultipartForm(joinMaxSize); err != nil {
		return h.renderError(r, http.StatusBadRequest, "FORM_PARSE_FAILED",
			fmt.Sprintf("failed to parse form: %v", err))
	}

	// Read all spec inputs (file or paste mode)
	sources, errResp := h.readMultipleInputs(r, "specs", maxJoinFileSize, 2, 5)
	if errResp != nil {
		return errResp
	}

	// Parse all specifications
	parseResults := make([]parser.ParseResult, 0, len(sources))
	var firstFormat string
	var totalInputBytes int
	for i, src := range sources {
		totalInputBytes += len(src.Content)

		// Track format from first input
		if i == 0 {
			firstFormat = detectFormat(src.Content)
		}

		parseStart := time.Now()
		parseResult, err := parser.ParseWithOptions(
			parser.WithBytes(src.Content),
			parser.WithSourceName(src.Filename),
		)
		h.instruments.recordPackageDuration(r.Context(), "parser", parseStart)
		if err != nil {
			return h.renderError(r, http.StatusBadRequest, "PARSE_FAILED",
				fmt.Sprintf("failed to parse %s: %v", src.Filename, err))
		}
		parseResults = append(parseResults, *parseResult)
	}

	// Enrich metrics context
	if ma := getMetricsAttrs(r.Context()); ma != nil {
		ma.enrich("join", firstFormat, totalInputBytes)
	}

	// Record spec complexity from first spec
	if len(parseResults) > 0 {
		stats := parser.GetDocumentStats(parseResults[0].Document)
		h.instruments.recordSpecComplexity(r.Context(), "joiner", parseResults[0].Version,
			stats.PathCount, stats.OperationCount, stats.SchemaCount, totalInputBytes)
	}

	// Configure joiner with collision strategy
	config := joiner.DefaultConfig()
	config.DefaultStrategy = parseCollisionStrategy(r.FormValue("strategy"))

	// The joiner reads an empty strategy for schemas or for the other
	// components as "use DefaultStrategy". DefaultConfig fills both with
	// "keep the first", which would leave the form's main choice unused.
	// The joiner renames schemas only and refuses that strategy for any other
	// component, so under Rename those keep DefaultConfig's "keep the first".
	config.SchemaStrategy = ""
	if config.DefaultStrategy != joiner.StrategyRenameRight {
		config.ComponentStrategy = ""
	}

	// Paths keep DefaultConfig's refusal unless the path setting says otherwise:
	// a path cannot be renamed, so every other answer drops one document's
	// operations, and that is not done on the strength of a choice about names.
	if ps := r.FormValue("pathStrategy"); ps != "" {
		config.PathStrategy = parseCollisionStrategy(ps)
	}
	if ss := r.FormValue("schemaStrategy"); ss != "" {
		config.SchemaStrategy = parseSchemaStrategy(ss)
	}
	if em := r.FormValue("equivalenceMode"); em != "" {
		if !joiner.IsValidEquivalenceMode(em) {
			return h.renderError(r, http.StatusBadRequest, "INVALID_EQUIVALENCE_MODE",
				fmt.Sprintf("invalid equivalence mode: %s", em))
		}
		config.EquivalenceMode = em
	} else if strategyComparesSchemas(config.SchemaStrategy) {
		config.EquivalenceMode = string(joiner.EquivalenceModeDeep)
	}
	if ed := r.FormValue("equivalenceDocs"); ed != "" {
		if !joiner.IsValidEquivalenceDocs(ed) {
			return h.renderError(r, http.StatusBadRequest, "INVALID_EQUIVALENCE_DOCS",
				fmt.Sprintf("invalid equivalence docs mode: %s", ed))
		}
		config.EquivalenceDocs = ed
	}
	if r.FormValue("semanticDedup") == "on" {
		config.SemanticDeduplication = true
	}
	// Deduplication scope and mode refine what semantic deduplication does.
	// Both have a zero value that reproduces the pre-scope/pre-mode behavior,
	// so an unset form field deliberately leaves the config untouched.
	if ds := r.FormValue("dedupScope"); ds != "" {
		if !joiner.IsValidDeduplicationScope(ds) {
			return h.renderError(r, http.StatusBadRequest, "INVALID_DEDUP_SCOPE",
				fmt.Sprintf("invalid deduplication scope: %s", ds))
		}
		config.DeduplicationScope = joiner.DeduplicationScope(ds)
	}
	if dm := r.FormValue("dedupMode"); dm != "" {
		if !joiner.IsValidDeduplicationMode(dm) {
			return h.renderError(r, http.StatusBadRequest, "INVALID_DEDUP_MODE",
				fmt.Sprintf("invalid deduplication mode: %s", dm))
		}
		config.DeduplicationMode = joiner.DeduplicationMode(dm)
	}
	config.DeduplicationReport = r.FormValue("dedupReport") == "on"

	// Join using parse-once pattern
	j := joiner.New(config)
	joinStart := time.Now()
	joinResult, err := j.JoinParsed(parseResults)
	h.instruments.recordPackageDuration(r.Context(), "joiner", joinStart)
	if err != nil {
		slog.Warn("join operation failed", "error", err.Error())
		return h.renderError(r, http.StatusUnprocessableEntity, "JOIN_FAILED",
			formatJoinError(err))
	}

	// Serialize result in first file's format
	output, err := serializeDocument(joinResult.Document, firstFormat)
	if err != nil {
		slog.Error("failed to serialize join result",
			"error", err,
			"format", firstFormat,
		)
		return h.renderError(r, http.StatusInternalServerError, "SERIALIZATION_FAILED",
			"failed to serialize joined specification")
	}

	// Build response
	result := h.buildJoinResponse(parseResults, joinResult, output, firstFormat)

	// Content negotiation
	if wantsHTML(r) {
		return h.renderHTML("join-result.html", result)
	}

	return builder.JSON(http.StatusOK, result)
}

func parseCollisionStrategy(s string) joiner.CollisionStrategy {
	switch s {
	case "first":
		return joiner.StrategyAcceptLeft
	case "error":
		return joiner.StrategyFailOnCollision
	case "rename":
		return joiner.StrategyRenameRight
	default:
		return joiner.StrategyRenameRight // Default: keep left, rename right
	}
}

// parseSchemaStrategy maps form values to joiner strategies for schemas.
// This extends parseCollisionStrategy with the two strategies that only apply
// to schemas, because only schemas can be compared for equivalence.
func parseSchemaStrategy(s string) joiner.CollisionStrategy {
	switch s {
	case "deduplicate":
		return joiner.StrategyDeduplicateEquivalent
	case "dedupOrRename":
		return joiner.StrategyDeduplicateOrRename
	default:
		return parseCollisionStrategy(s)
	}
}

// strategyComparesSchemas reports whether a schema strategy resolves collisions
// by comparing schemas, and therefore needs an equivalence mode other than the
// "none" that DefaultConfig supplies.
func strategyComparesSchemas(s joiner.CollisionStrategy) bool {
	return s == joiner.StrategyDeduplicateEquivalent || s == joiner.StrategyDeduplicateOrRename
}

// collisionAdvice says how the web UI resolves a collision of schema names.
const collisionAdvice = `Change the Collision Strategy to "First" (keep first occurrence) ` +
	`or "Rename" (append suffix to duplicates) to resolve.`

// componentCollisionAdvice says how the web UI resolves a collision of any
// other component, which the joiner cannot rename.
const componentCollisionAdvice = `Change the Collision Strategy to "First" (keep first occurrence) ` +
	`to resolve. Only schemas can be renamed.`

// pathCollisionAdvice says how the web UI resolves a collision of paths, which
// have a setting of their own and cannot be renamed.
const pathCollisionAdvice = `To keep the first document's version of each, open Advanced Options ` +
	`and set the Path Collision Strategy to "First".`

// adviceFor returns the advice for a collision in the given section.
func adviceFor(section string) string {
	switch section {
	case "paths", "webhooks":
		return pathCollisionAdvice
	case "components.schemas", "definitions":
		return collisionAdvice
	default:
		return componentCollisionAdvice
	}
}

// formatJoinError rewrites joiner errors into user-friendly messages.
// For collision errors, the joiner library produces CLI-oriented messages
// (e.g., "set --path-strategy to 'accept-left'") that reference flags and internal
// strategy names. This translates them for the web UI. Other error types pass
// through with a generic prefix.
func formatJoinError(err error) string {
	var all *joiner.CollisionsError
	if errors.As(err, &all) && len(all.Collisions) > 0 {
		return formatCollisions(all.Collisions)
	}
	var ce *joiner.CollisionError
	if !errors.As(err, &ce) {
		return fmt.Sprintf("join operation failed: %v", err)
	}

	msg := fmt.Sprintf("Collision in %s: '%s' is defined in both %s and %s. Current strategy: %s. %s",
		ce.Section, ce.Key, ce.FirstFile, ce.SecondFile, collisionStrategyLabel(ce.Strategy), adviceFor(ce.Section))
	if ce.Note != "" {
		msg += " The two are served at different URLs, so keeping one side drops an operation the other document serves."
	}
	return msg
}

// formatCollisions names every collision the joiner refused in one message.
func formatCollisions(collisions []*joiner.CollisionError) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d collisions in %s: ", len(collisions), collisions[0].Section)
	apart := false
	for i, ce := range collisions {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "'%s' (%s and %s", ce.Key, ce.FirstFile, ce.SecondFile)
		if ce.Note != "" {
			apart = true
			b.WriteString(", served at different URLs")
		}
		b.WriteString(")")
	}
	fmt.Fprintf(&b, ". Current strategy: %s. %s", collisionStrategyLabel(collisions[0].Strategy), adviceFor(collisions[0].Section))
	if apart {
		b.WriteString(" Where the two are served at different URLs, keeping one side drops an operation the other document serves.")
	}
	return b.String()
}

// collisionStrategyLabel maps an internal strategy name to its UI label.
func collisionStrategyLabel(strategy joiner.CollisionStrategy) string {
	switch strategy {
	case joiner.StrategyAcceptLeft:
		return "First"
	case joiner.StrategyRenameRight:
		return "Rename"
	case joiner.StrategyDeduplicateEquivalent:
		return "Deduplicate"
	case joiner.StrategyDeduplicateOrRename:
		return "Deduplicate or Rename"
	default:
		return "Error"
	}
}

func (h *Handler) buildJoinResponse(parseResults []parser.ParseResult, joinResult *joiner.JoinResult, output, format string) JoinResponse {
	// Use the resulting spec version
	version := versionUnknown
	if len(parseResults) > 0 {
		version = parseResults[0].Version
	}

	return JoinResponse{
		FileCount:      len(parseResults),
		Version:        version,
		CollisionCount: joinResult.CollisionCount,
		Warnings:       joinResult.Warnings,
		Consolidations: buildConsolidations(joinResult.Consolidations),
		Result:         output,
		Format:         format,
	}
}

// buildConsolidations converts the joiner's deduplication report into the
// response shape. It returns nil when nothing was consolidated, so the field
// stays out of the JSON response entirely.
func buildConsolidations(consolidations []joiner.Consolidation) []ConsolidationInfo {
	if len(consolidations) == 0 {
		return nil
	}

	out := make([]ConsolidationInfo, 0, len(consolidations))
	for _, c := range consolidations {
		folded := make([]FoldedInfo, 0, len(c.Folded))
		for _, f := range c.Folded {
			folded = append(folded, FoldedInfo{
				Name:      f.Name,
				Generated: f.Generated,
				Pointer:   f.Pointer,
			})
		}
		out = append(out, ConsolidationInfo{
			Survivor:          c.Survivor,
			SurvivorGenerated: c.SurvivorGenerated,
			Folded:            folded,
		})
	}
	return out
}
