package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/erraggy/oastools/builder"
	"github.com/erraggy/oastools/httpvalidator"
	"github.com/erraggy/oastools/parser"
)

// HTTPValidateResponse is the result of checking one request, and optionally
// its response, against a document.
type HTTPValidateResponse struct {
	Version string            `json:"version"`
	Request HTTPRequestResult `json:"request"`
	// Response is nil when no response status was given.
	Response *HTTPResponseResult `json:"response,omitempty"`
}

// HTTPRequestResult is what the document says about the request.
type HTTPRequestResult struct {
	Valid  bool   `json:"valid"`
	Method string `json:"method"`
	// MatchedPath is the path template the request matched, empty if none did.
	MatchedPath string      `json:"matchedPath"`
	Errors      []HTTPIssue `json:"errors"`
	Warnings    []HTTPIssue `json:"warnings"`
	// Params are the parameters the document declares, as read from the request.
	Params []HTTPParam `json:"params"`
}

// HTTPResponseResult is what the document says about the response.
type HTTPResponseResult struct {
	Valid       bool        `json:"valid"`
	StatusCode  int         `json:"statusCode"`
	ContentType string      `json:"contentType"`
	Errors      []HTTPIssue `json:"errors"`
	Warnings    []HTTPIssue `json:"warnings"`
}

// HTTPIssue is one finding about the request or the response.
type HTTPIssue struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// HTTPParam is one declared parameter and the value read for it.
type HTTPParam struct {
	In    string `json:"in"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

func (h *Handler) handleHTTPValidate(_ context.Context, req *builder.Request) builder.Response {
	r := req.HTTPRequest

	input, errResp := h.readInput(r, "spec")
	if errResp != nil {
		return errResp
	}

	format := detectFormat(input.Content)
	if ma := getMetricsAttrs(r.Context()); ma != nil {
		ma.enrich("httpvalidate", format, len(input.Content))
	}

	// The request to check, built from the form.
	sent, errResp := h.requestFromForm(r)
	if errResp != nil {
		return errResp
	}

	// The response to check, when a status was given.
	statusText := strings.TrimSpace(r.FormValue("status"))
	responseBody := r.FormValue("responseBody")
	var status int
	var responseHeaders http.Header
	if statusText == "" {
		if strings.TrimSpace(responseBody) != "" || strings.TrimSpace(r.FormValue("responseHeaders")) != "" {
			return h.renderError(r, http.StatusBadRequest, "INVALID_STATUS",
				"give a response status to have the response checked, or clear the response headers and body")
		}
	} else {
		var err error
		status, err = strconv.Atoi(statusText)
		if err != nil || status < 100 || status > 599 {
			return h.renderError(r, http.StatusBadRequest, "INVALID_STATUS",
				fmt.Sprintf("response status %q is not a status code from 100 to 599", statusText))
		}
		responseHeaders, err = parseHeaderLines(r.FormValue("responseHeaders"))
		if err != nil {
			return h.renderError(r, http.StatusBadRequest, "INVALID_HEADER",
				fmt.Sprintf("response headers: %v", err))
		}
	}

	// Parse with references resolved: the validator checks a body against the
	// schema it finds, and does not follow a $ref left in place.
	parseStart := time.Now()
	parseResult, err := parser.ParseWithOptions(
		parser.WithBytes(input.Content),
		parser.WithResolveRefs(true),
	)
	h.instruments.recordPackageDuration(r.Context(), "parser", parseStart)
	if err != nil {
		return h.renderError(r, http.StatusBadRequest, "PARSE_FAILED",
			fmt.Sprintf("failed to parse specification: %v", err))
	}

	// Validate the request, and the response if there is one.
	validateStart := time.Now()
	v, err := httpvalidator.New(parseResult)
	if err != nil {
		return h.renderError(r, http.StatusUnprocessableEntity, "VALIDATION_FAILED",
			fmt.Sprintf("the document cannot be validated against: %v", err))
	}
	v.StrictMode = r.FormValue("strict") == "on"

	requestResult, err := v.ValidateRequest(sent)
	if err != nil {
		return h.renderError(r, http.StatusUnprocessableEntity, "VALIDATION_FAILED",
			fmt.Sprintf("request validation failed: %v", err))
	}
	result := HTTPValidateResponse{
		Version: parseResult.Version,
		Request: HTTPRequestResult{
			Valid:       requestResult.Valid,
			Method:      sent.Method,
			MatchedPath: requestResult.MatchedPath,
			Errors:      httpIssues(requestResult.Errors),
			Warnings:    httpIssues(requestResult.Warnings),
			Params:      httpParams(requestResult),
		},
	}

	if statusText != "" {
		responseResult, err := v.ValidateResponseData(sent, status, responseHeaders, []byte(responseBody))
		if err != nil {
			return h.renderError(r, http.StatusUnprocessableEntity, "VALIDATION_FAILED",
				fmt.Sprintf("response validation failed: %v", err))
		}
		result.Response = &HTTPResponseResult{
			Valid:       responseResult.Valid,
			StatusCode:  responseResult.StatusCode,
			ContentType: responseResult.ContentType,
			Errors:      httpIssues(responseResult.Errors),
			Warnings:    httpIssues(responseResult.Warnings),
		}
	}
	h.instruments.recordPackageDuration(r.Context(), "httpvalidator", validateStart)

	if wantsHTML(r) {
		return h.renderHTML("httpvalidate-result.html", result)
	}
	return builder.JSON(http.StatusOK, result)
}

// requestFromForm builds the request the form describes: a method, a path with
// its query, header lines and a body.
func (h *Handler) requestFromForm(r *http.Request) (*http.Request, builder.Response) {
	method := r.FormValue("method")
	if method == "" {
		method = http.MethodGet
	}

	target := strings.TrimSpace(r.FormValue("target"))
	if !strings.HasPrefix(target, "/") {
		return nil, h.renderError(r, http.StatusBadRequest, "INVALID_TARGET",
			fmt.Sprintf("request path %q must start with a slash, as in /pets?limit=10", target))
	}
	parsed, err := url.ParseRequestURI(target)
	if err == nil {
		_, err = url.ParseQuery(parsed.RawQuery)
	}
	if err != nil {
		return nil, h.renderError(r, http.StatusBadRequest, "INVALID_TARGET",
			fmt.Sprintf("request path %q cannot be read: %v", target, err))
	}

	headers, err := parseHeaderLines(r.FormValue("headers"))
	if err != nil {
		return nil, h.renderError(r, http.StatusBadRequest, "INVALID_HEADER",
			fmt.Sprintf("request headers: %v", err))
	}

	var body io.Reader
	if text := r.FormValue("body"); text != "" {
		body = strings.NewReader(text)
	}
	// The host is never read: paths are matched as the document writes them.
	sent, err := http.NewRequestWithContext(r.Context(), method, "http://api.invalid"+target, body)
	if err != nil {
		return nil, h.renderError(r, http.StatusBadRequest, "INVALID_METHOD",
			fmt.Sprintf("request method %q cannot be sent: %v", method, err))
	}
	sent.Header = headers
	return sent, nil
}

// parseHeaderLines reads header lines written "Name: value", one to a line.
// Blank lines are skipped, a name may repeat, and an error names the line.
func parseHeaderLines(text string) (http.Header, error) {
	headers := http.Header{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, value, found := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		if !found || !isHeaderName(name) {
			return nil, fmt.Errorf("line %d is not a header written as \"Name: value\"", i+1)
		}
		headers.Add(name, strings.TrimSpace(value))
	}
	return headers, nil
}

// isHeaderName reports whether name is an HTTP token (RFC 9110, section 5.6.2).
func isHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range name {
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		digit := c >= '0' && c <= '9'
		if !letter && !digit && !strings.ContainsRune("!#$%&'*+-.^_`|~", c) {
			return false
		}
	}
	return true
}

func httpIssues(found []httpvalidator.ValidationError) []HTTPIssue {
	out := make([]HTTPIssue, 0, len(found))
	for _, issue := range found {
		out = append(out, HTTPIssue{Path: issue.Path, Message: issue.Message})
	}
	return out
}

// httpParams lists the parameters read from the request: path, query, header,
// then cookie, each by name.
func httpParams(result *httpvalidator.RequestValidationResult) []HTTPParam {
	out := []HTTPParam{}
	for _, group := range []struct {
		in     string
		values map[string]any
	}{
		{"path", result.PathParams},
		{"query", result.QueryParams},
		{"header", result.HeaderParams},
		{"cookie", result.CookieParams},
	} {
		names := make([]string, 0, len(group.values))
		for name := range group.values {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			out = append(out, HTTPParam{In: group.in, Name: name, Value: paramText(group.values[name])})
		}
	}
	return out
}

// paramText writes a parameter value for display: a string as it is, anything
// else as JSON.
func paramText(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(encoded)
}
