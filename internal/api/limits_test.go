package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/erraggy/oastools-web/internal/config"
	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/converter"
	"github.com/erraggy/oastools/generator"
	"github.com/erraggy/oastools/joiner"
	"github.com/erraggy/oastools/oaserrors"
	"github.com/erraggy/oastools/parser"
	"github.com/erraggy/oastools/walker"
)

// overListed is more entries than one list holds.
const overListed = maxListed + 25

// manyPaths returns a document with overListed paths, each with item as its path
// item, which may hold %[1]d for its number.
func manyPaths(item string) string {
	var b strings.Builder
	b.WriteString("openapi: 3.0.3\ninfo: {title: t, version: '1'}\npaths:\n")
	for i := range overListed {
		fmt.Fprintf(&b, "  /p%[1]d: "+item+"\n", i)
	}
	return b.String()
}

// send posts a form to a handler and returns the response with what it writes.
func send(t *testing.T, handle builder.HandlerFunc, spec string, fields map[string]string, html bool) (builder.Response, string) {
	t.Helper()
	req := createMultipartRequestWithFields(t, "/", map[string][]byte{"spec": []byte(spec)}, fields)
	if html {
		req.Header.Set("HX-Request", "true")
	}
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("parse form: %v", err)
	}
	resp := handle(context.Background(), createHandlerRequest(req))
	rec := httptest.NewRecorder()
	if err := resp.WriteTo(rec); err != nil {
		t.Fatalf("write response: %v", err)
	}
	return resp, rec.Body.String()
}

func fullHandler(t *testing.T) *Handler {
	t.Helper()
	h, err := NewHandler(config.Load(), "test")
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	t.Cleanup(h.rateLimiter.Stop)
	return h
}

// wantTexts requires each text on the page.
func wantTexts(t *testing.T, page string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if !strings.Contains(page, text) {
			t.Errorf("the page does not say %q", text)
		}
	}
}

func TestACutListShowsItsTotal(t *testing.T) {
	h := fullHandler(t)
	more := fmt.Sprintf("... and %d more, not listed", overListed-maxListed)

	t.Run("validate errors", func(t *testing.T) {
		spec := manyPaths("{get: {}}")
		resp, _ := send(t, h.handleValidate, spec, nil, false)
		got := resp.Body().(ValidateResponse)
		if len(got.Errors) != maxListed || got.TotalErrors() != overListed || got.Statistics.Errors != overListed {
			t.Errorf("listed %d of %d errors, statistics %d; want %d of %d", len(got.Errors), got.TotalErrors(), got.Statistics.Errors, maxListed, overListed)
		}
		_, page := send(t, h.handleValidate, spec, nil, true)
		wantTexts(t, page, fmt.Sprintf("Errors (%d)", overListed), more)
	})

	t.Run("validate warnings", func(t *testing.T) {
		spec := manyPaths("{get: {responses: {'200': {description: d}}}}")
		resp, _ := send(t, h.handleValidate, spec, nil, false)
		got := resp.Body().(ValidateResponse)
		if len(got.Warnings) != maxListed || got.OmittedWarnings == 0 || got.TotalWarnings() != got.Statistics.Warnings {
			t.Fatalf("listed %d warnings and omitted %d, statistics %d", len(got.Warnings), got.OmittedWarnings, got.Statistics.Warnings)
		}
		_, page := send(t, h.handleValidate, spec, nil, true)
		wantTexts(t, page, fmt.Sprintf("Warnings (%d)", got.TotalWarnings()), notListed(got.OmittedWarnings))
	})

	// OAS 2.0 has no trace operation, so each one is reported.
	lossy := manyPaths("{trace: {responses: {'200': {description: d}}}}")

	t.Run("convert", func(t *testing.T) {
		fields := map[string]string{"target": "2.0", "includeInfo": "off"}
		resp, _ := send(t, h.handleConvert, lossy, fields, false)
		got := resp.Body().(ConvertResponse)
		if len(got.Issues) != maxListed || got.TotalIssues() < overListed {
			t.Fatalf("listed %d of %d issues, want %d of at least %d", len(got.Issues), got.TotalIssues(), maxListed, overListed)
		}
		_, page := send(t, h.handleConvert, lossy, fields, true)
		wantTexts(t, page, fmt.Sprintf("Conversion Notes (%d)", got.TotalIssues()), notListed(got.OmittedIssues))
	})

	t.Run("convert, refused by strict mode", func(t *testing.T) {
		fields := map[string]string{"target": "2.0", "strict": "on"}
		resp, _ := send(t, h.handleConvert, lossy, fields, false)
		got := resp.Body().(ErrorResponse).Error
		if resp.StatusCode() != http.StatusUnprocessableEntity || len(got.Details) != maxListed || got.OmittedDetails == 0 {
			t.Fatalf("status %d, %d details and %d omitted", resp.StatusCode(), len(got.Details), got.OmittedDetails)
		}
		_, page := send(t, h.handleConvert, lossy, fields, true)
		wantTexts(t, page, notListed(got.OmittedDetails))
	})

	t.Run("fix", func(t *testing.T) {
		// Each path parameter is undeclared, which the fixer repairs, and no
		// operation has responses, which it does not.
		var b strings.Builder
		b.WriteString("openapi: 3.0.3\ninfo: {title: t, version: '1'}\npaths:\n")
		for i := range overListed {
			fmt.Fprintf(&b, "  /p%d/{id}: {get: {}}\n", i)
		}
		resp, _ := send(t, h.handleFix, b.String(), nil, false)
		got := resp.Body().(FixResponse)
		if len(got.Fixes) != maxListed || got.TotalFixes() != overListed {
			t.Errorf("listed %d of %d fixes, want %d of %d", len(got.Fixes), got.TotalFixes(), maxListed, overListed)
		}
		if len(got.SubmittedIssues) != maxListed || got.TotalSubmitted() != overListed {
			t.Errorf("listed %d of %d submitted issues, want %d of %d", len(got.SubmittedIssues), got.TotalSubmitted(), maxListed, overListed)
		}
		if len(got.RemainingIssues) != maxListed || got.TotalRemaining() != overListed {
			t.Errorf("listed %d of %d remaining issues, want %d of %d", len(got.RemainingIssues), got.TotalRemaining(), maxListed, overListed)
		}
		_, page := send(t, h.handleFix, b.String(), nil, true)
		wantTexts(t, page,
			fmt.Sprintf("%d fixes applied", overListed),
			fmt.Sprintf("Applied Fixes (%d)", overListed),
			fmt.Sprintf("Issues Detected After Fixing (%d)", overListed),
			fmt.Sprintf("Issues in the submitted document (%d)", overListed))
		if n := strings.Count(page, more); n != 3 {
			t.Errorf("the page has %d lines saying %q, want one for each of 3 lists", n, more)
		}
	})

	t.Run("generate, refused for parse errors", func(t *testing.T) {
		resp, _ := send(t, h.handleGenerate, manyPaths("{get: {}}"), nil, false)
		got := resp.Body().(ErrorResponse).Error
		if len(got.Details) != maxListed || got.OmittedDetails != overListed-maxListed {
			t.Errorf("%d details and %d omitted, want %d and %d", len(got.Details), got.OmittedDetails, maxListed, overListed-maxListed)
		}
	})
}

// Join lists the joiner's warnings and this site's own in one list.
func TestJoinCutsItsWarningsTogether(t *testing.T) {
	h := fullHandler(t)
	var b strings.Builder
	b.WriteString("openapi: 3.0.3\ninfo: {title: t, version: '1'}\npaths: {}\ncomponents:\n  parameters:\n")
	for i := range overListed {
		fmt.Fprintf(&b, "    p%d: {name: p, in: query, schema: {type: string}}\n", i)
	}
	run := func(html bool) (JoinResponse, string) {
		req := joinRequest(t, []string{b.String(), b.String()}, nil, nil)
		if html {
			req.Header.Set("HX-Request", "true")
		}
		resp := h.handleJoin(context.Background(), createHandlerRequest(req))
		rec := httptest.NewRecorder()
		if err := resp.WriteTo(rec); err != nil {
			t.Fatalf("write response: %v", err)
		}
		body, _ := resp.Body().(JoinResponse)
		return body, rec.Body.String()
	}
	got, _ := run(false)
	if len(got.Warnings) != maxListed || got.TotalWarnings() < overListed {
		t.Fatalf("listed %d of %d warnings, want %d of at least %d", len(got.Warnings), got.TotalWarnings(), maxListed, overListed)
	}
	_, page := run(true)
	wantTexts(t, page, fmt.Sprintf("Warnings (%d)", got.TotalWarnings()), notListed(got.OmittedWarnings))

	// What the joiner itself left out is carried over.
	if r := h.buildJoinResponse(nil, &joiner.JoinResult{Warnings: []string{"w"}, OmittedWarnings: 7}, "", ""); r.TotalWarnings() != 8 {
		t.Errorf("total %d, want 8", r.TotalWarnings())
	}
}

func TestParseErrorLinesCountWhatTheParserLeftOut(t *testing.T) {
	shown := parseErrorLines([]error{errors.New("a"), errors.New("b"), &parser.OmittedStructureErrors{Total: 40}})
	if len(shown.lines) != 2 || shown.omitted != 40 {
		t.Errorf("%d lines and %d omitted, want 2 and 40", len(shown.lines), shown.omitted)
	}
	// One more than fits is listed: here the parser's count of the values of
	// the wrong type it left out.
	var b strings.Builder
	b.WriteString("openapi: 3.0.3\ninfo: {title: t, version: '1'}\npaths: {}\ncomponents:\n  schemas:\n")
	for i := range overListed {
		fmt.Fprintf(&b, "    s%d: {title: [1]}\n", i)
	}
	parsed, err := parser.ParseWithOptions(parser.WithBytes([]byte(b.String())))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	shown = parseErrorLines(parsed.Errors)
	if last := shown.lines[len(shown.lines)-1]; shown.omitted != 0 || !strings.Contains(last, fmt.Sprintf("%d more values", overListed-maxListed)) {
		t.Errorf("%d omitted, and the last line is %q", shown.omitted, last)
	}
	// The size limit ends a list too: the line that reaches it is kept.
	long := errors.New(strings.Repeat("x", maxListedBytes))
	shown = parseErrorLines([]error{long, errors.New("b"), errors.New("c")})
	if len(shown.lines) != 1 || shown.omitted != 2 {
		t.Errorf("%d lines and %d omitted, want 1 and 2", len(shown.lines), shown.omitted)
	}
}

// A page visitor cannot set an option of a Go program, so a refusal names none.
func TestALimitRefusalIsWordedForAVisitor(t *testing.T) {
	limit := &oaserrors.ResourceLimitError{Message: "raise it with WithMaxPathBytes"}
	got := refusalMessage("generation failed", fmt.Errorf("generator: %w", limit), "generate")
	if want := `This document is too large for this demo. For large documents, run "oastools generate" locally with the oastools CLI`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := refusalMessage("generation failed", errors.New("boom"), "generate"); got != "generation failed: boom" {
		t.Errorf("another error lost its words: %q", got)
	}

	// The refusals the library itself writes, with a limit any document passes.
	parsed, err := parser.ParseWithOptions(parser.WithBytes([]byte(convertSource30)))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, walkErr := walker.CollectOperations(parsed, walker.WithMaxPathBytes(1))
	_, convertErr := converter.ConvertWithOptions(converter.WithParsed(*parsed), converter.WithTargetVersion("3.1.0"), converter.WithMaxOutputBytes(1))
	_, generateErr := generator.GenerateWithOptions(generator.WithParsed(*parsed), generator.WithMaxOutputBytes(1))
	for command, err := range map[string]error{"walk": walkErr, "convert": convertErr, "generate": generateErr} {
		got := refusalMessage("failed", err, command)
		if !strings.Contains(got, "too large for this demo") || !strings.Contains(got, "oastools "+command) || strings.Contains(got, "Max") {
			t.Errorf("%s: error %v is shown as %q", command, err, got)
		}
	}
}
