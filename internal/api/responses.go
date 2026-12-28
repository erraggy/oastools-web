package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/erraggy/oastools/builder"
	"go.yaml.in/yaml/v4"
)

// htmlResponse implements builder.Response for HTML content.
type htmlResponse struct {
	status int
	html   string
}

func (r *htmlResponse) StatusCode() int      { return r.status }
func (r *htmlResponse) Headers() http.Header { return nil }
func (r *htmlResponse) Body() any            { return r.html }
func (r *htmlResponse) WriteTo(w http.ResponseWriter) error {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(r.status)
	_, err := w.Write([]byte(r.html))
	return err
}

// cacheExpiredResponse implements builder.Response for cache expiry with HX-Trigger.
type cacheExpiredResponse struct{}

func (r *cacheExpiredResponse) StatusCode() int      { return http.StatusGone }
func (r *cacheExpiredResponse) Headers() http.Header { return nil }
func (r *cacheExpiredResponse) Body() any            { return nil }
func (r *cacheExpiredResponse) WriteTo(w http.ResponseWriter) error {
	w.Header().Set("HX-Trigger", "cacheExpired")
	w.WriteHeader(http.StatusGone)
	return nil
}

// renderHTML renders a partial template to an HTML response.
func (h *Handler) renderHTML(templateName string, data any) builder.Response {
	var buf bytes.Buffer
	if err := h.partials.ExecuteTemplate(&buf, templateName, data); err != nil {
		slog.Error("template execution failed",
			"template", templateName,
			"error", err,
		)
		return builder.Error(http.StatusInternalServerError, "template error")
	}
	return &htmlResponse{status: http.StatusOK, html: buf.String()}
}

// errorTemplateData holds data for rendering the error template.
type errorTemplateData struct {
	Message string
	Details string
}

// renderError returns an error response with content negotiation.
// For HTMX requests, renders the error template; otherwise returns JSON.
// All errors are logged server-side for monitoring and debugging.
func (h *Handler) renderError(r *http.Request, status int, code, message string) builder.Response {
	return h.renderErrorDetails(r, status, code, message, nil, 0)
}

// renderErrorDetails is renderError with the reasons behind the message, one
// per line on the page and as error.details in JSON. omitted is how many more
// reasons there are than details lists.
func (h *Handler) renderErrorDetails(r *http.Request, status int, code, message string, details []ErrorDetail, omitted int) builder.Response {
	// Log all errors server-side for monitoring and debugging
	attrs := []any{
		"status", status,
		"code", code,
		"message", message,
		"path", r.URL.Path,
		"method", r.Method,
	}
	if status >= 500 {
		slog.Error("request error", attrs...)
	} else {
		slog.Warn("request error", attrs...)
	}

	if wantsHTML(r) {
		var buf bytes.Buffer
		lines := make([]string, 0, len(details)+1)
		for _, d := range details {
			lines = append(lines, d.Message)
		}
		if omitted > 0 {
			lines = append(lines, notListed(omitted))
		}
		if err := h.partials.ExecuteTemplate(&buf, "error", errorTemplateData{
			Message: message,
			Details: strings.Join(lines, "\n"),
		}); err != nil {
			slog.Error("error template execution failed", "error", err)
			return builder.Error(status, message)
		}
		return &htmlResponse{status: status, html: buf.String()}
	}
	return builder.JSON(status, ErrorResponse{
		Error: ErrorDetail{
			Code:           code,
			Message:        message,
			Details:        details,
			OmittedDetails: omitted,
		},
	})
}

// wantsHTML returns true if the request prefers HTML response (HTMX requests).
func wantsHTML(r *http.Request) bool {
	return r.Header.Get("HX-Request") == "true"
}

// serializeDocument serializes a document to JSON or YAML based on the format.
// Returns the serialized output and any error that occurred.
func serializeDocument(doc any, format string) (string, error) {
	var output []byte
	var err error
	if format == "json" {
		output, err = json.MarshalIndent(doc, "", "  ")
	} else {
		output, err = yaml.Marshal(doc)
	}
	if err != nil {
		return "", err
	}
	return string(output), nil
}
