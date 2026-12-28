package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/joiner"
	"github.com/erraggy/oastools/parser"
)

// JoinResponse represents the join result.
type JoinResponse struct {
	FileCount      int      `json:"fileCount"`
	Version        string   `json:"version"`
	CollisionCount int      `json:"collisionCount"`
	Warnings       []string `json:"warnings"`
	// OmittedWarnings counts the warnings given and not listed.
	OmittedWarnings int                 `json:"omittedWarnings,omitempty"`
	Consolidations  []ConsolidationInfo `json:"consolidations,omitempty"`
	Result          string              `json:"result"`
	Format          string              `json:"format"`
}

// TotalWarnings is how many warnings were given, listed or not.
func (r JoinResponse) TotalWarnings() int { return len(r.Warnings) + r.OmittedWarnings }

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
	config.MaxWarnings = maxListed
	config.MaxWarningBytes = maxListedBytes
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

	// Read the optional overlays
	preOverlay, errResp := h.readOptionalOverlay(r, "preOverlay", "pre-join")
	if errResp != nil {
		return errResp
	}
	postOverlay, errResp := h.readOptionalOverlay(r, "postOverlay", "post-join")
	if errResp != nil {
		return errResp
	}

	// Join using parse-once pattern
	opts := []joiner.Option{
		joiner.WithParsed(parseResults...),
		joiner.WithConfig(config),
	}
	if preOverlay != nil {
		opts = append(opts, joiner.WithPreJoinOverlay(preOverlay))
	}
	if postOverlay != nil {
		opts = append(opts, joiner.WithPostJoinOverlay(postOverlay))
	}
	joinStart := time.Now()
	joinResult, err := joiner.JoinWithOptions(opts...)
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
	// A pre-join overlay can add or remove a component before the join, so the
	// names read from the uploaded documents would not be the ones that met.
	switch {
	case preOverlay == nil:
		// One list on the page, so one limit for both sources of it.
		shown := shownLines{omitted: result.OmittedWarnings}
		for _, warning := range result.Warnings {
			shown.lines = append(shown.lines, warning)
			shown.bytes += len(warning)
		}
		for warning := range keptFirstComponents(parseResults, postOverlay != nil) {
			shown.add(warning)
		}
		result.Warnings, result.OmittedWarnings = shown.lines, shown.omitted
	case joinResult.CollisionCount > 0:
		result.Warnings = append(result.Warnings, preOverlayCollisionNote)
	}

	// Content negotiation
	if wantsHTML(r) {
		return h.renderHTML("join-result.html", result)
	}

	return builder.JSON(http.StatusOK, result)
}

// keptFirstKinds are the sections of components, in the order reported, of
// which the join keeps the first entry of a name: every kind the joiner merges
// except schemas, which have strategies of their own. A section the joiner
// does not know is left out of the joined document, so it is not listed.
var keptFirstKinds = []string{
	"callbacks", "examples", "headers", "links", "mediaTypes", "parameters",
	"pathItems", "requestBodies", "responses", "securitySchemes",
}

// preOverlayCollisionNote stands in for the names when a pre-join overlay ran:
// it can add or remove a component, so the names in the uploaded documents are
// not the ones that met.
const preOverlayCollisionNote = "A pre-join overlay ran, so components other than schemas that share a name are not listed here: where two documents declare a response, parameter or other component that is not a schema under one name, the first one is kept and references from the other documents point at it"

// keptFirstComponents names each component, other than a schema, that more
// than one document declares. The joiner keeps the first of them and counts a
// collision, but reports nothing (oastools #797), so the second document's
// references silently land on the first one's definition. It is only called
// for a join that succeeded, where the strategy for these components was to
// keep the first.
func keptFirstComponents(docs []parser.ParseResult, postOverlay bool) iter.Seq[string] {
	type key struct{ section, name string }
	declaredIn := make(map[key][]string)
	var order []key
	record := func(section string, entries any, source string) {
		m, ok := entries.(map[string]any)
		if !ok {
			return
		}
		for _, name := range slices.Sorted(maps.Keys(m)) {
			k := key{section, name}
			if _, seen := declaredIn[k]; !seen {
				order = append(order, k)
			}
			declaredIn[k] = append(declaredIn[k], source)
		}
	}
	for _, doc := range docs {
		if components, ok := doc.Data["components"].(map[string]any); ok {
			for _, kind := range keptFirstKinds {
				record("components."+kind, components[kind], doc.SourcePath)
			}
		}
		if _, isOAS2 := doc.Data["swagger"]; isOAS2 {
			for _, kind := range []string{"parameters", "responses", "securityDefinitions"} {
				record(kind, doc.Data[kind], doc.SourcePath)
			}
		}
	}
	slices.SortFunc(order, func(a, b key) int {
		return cmp.Or(cmp.Compare(a.section, b.section), cmp.Compare(a.name, b.name))
	})
	return func(yield func(string) bool) {
		for _, k := range order {
			sources := declaredIn[k]
			if len(sources) < 2 {
				continue
			}
			warning := fmt.Sprintf(
				"%s '%s' is declared in %s: the join kept the one from %s and pointed references from the other documents at it",
				k.section, k.name, strings.Join(sources, ", "), sources[0])
			if postOverlay {
				// The overlay may have changed or removed it since.
				warning += ", before the post-join overlay ran"
			}
			if !yield(warning) {
				return
			}
		}
	}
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
		FileCount:       len(parseResults),
		Version:         version,
		CollisionCount:  joinResult.CollisionCount,
		Warnings:        joinResult.Warnings,
		OmittedWarnings: joinResult.OmittedWarnings,
		Consolidations:  buildConsolidations(joinResult.Consolidations),
		Result:          output,
		Format:          format,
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
