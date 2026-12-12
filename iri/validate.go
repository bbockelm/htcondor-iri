package iri

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	"github.com/bbockelm/htcondor-iri/spec"
)

// validator checks requests against the pinned schema: parameter types,
// ranges, patterns and formats, and JSON request bodies. The generated
// server only parses; it does not enforce constraints.
type validator struct {
	router routers.Router
}

func newValidator() (*validator, error) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(spec.YAML())
	if err != nil {
		return nil, fmt.Errorf("load spec for validation: %w", err)
	}
	// Match on path alone, whatever host the client used.
	doc.Servers = nil
	allowEmptyStrings(doc)
	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		return nil, fmt.Errorf("build validation router: %w", err)
	}
	return &validator{router: router}, nil
}

func (v *validator) validate(r *http.Request, op operation) *Error {
	clampUnboundedIntegers(r)
	route, params, err := v.router.FindRoute(r)
	if err != nil {
		// The classifier found the operation, so this cannot happen;
		// leave the request to the operation rather than refuse it.
		return nil
	}
	opts := &openapi3filter.Options{
		AuthenticationFunc: openapi3filter.NoopAuthenticationFunc,
		MultiError:         true,
		// Leave the request as the client sent it; handlers apply defaults.
		SkipSettingDefaults: true,
	}
	if op.ID == string(OpUpload) {
		// Uploads are streamed to the backend, not buffered for validation.
		opts.ExcludeRequestBody = true
	}
	err = openapi3filter.ValidateRequest(r.Context(), &openapi3filter.RequestValidationInput{
		Request:    r,
		PathParams: params,
		Route:      route,
		Options:    opts,
	})
	if err == nil {
		return nil
	}
	return validationProblem(err)
}

// allowEmptyStrings marks query parameters that accept "" as allowing an
// empty value. kin-openapi refuses "?name=" unless allowEmptyValue is set,
// even when the schema is a plain string (or a list of them); the spec
// never sets it.
func allowEmptyStrings(doc *openapi3.T) {
	for _, item := range doc.Paths.Map() {
		for _, op := range item.Operations() {
			for _, ref := range op.Parameters {
				p := ref.Value
				if p == nil || p.In != openapi3.ParameterInQuery || p.Schema == nil || p.Schema.Value == nil {
					continue
				}
				s := p.Schema.Value
				if s.VisitJSON("") == nil || s.VisitJSON([]any{""}) == nil {
					p.AllowEmptyValue = true
				}
			}
		}
	}
}

// clampUnboundedIntegers rewrites an offset too large for an int to the
// largest int. The spec gives offset no maximum, so any decimal is valid;
// past the end of a list every value means the same empty page.
func clampUnboundedIntegers(r *http.Request) {
	q := r.URL.Query()
	changed := false
	for i, v := range q["offset"] {
		if v == "" || strings.Trim(v, "0123456789") != "" {
			continue
		}
		if _, err := strconv.Atoi(v); err != nil {
			q["offset"][i] = strconv.Itoa(math.MaxInt)
			changed = true
		}
	}
	if changed {
		r.URL.RawQuery = q.Encode()
	}
}

// validationProblem turns kin-openapi's errors into a 400 naming each
// offending parameter or body field.
func validationProblem(err error) *Error {
	var invalid []InvalidParam
	var collect func(error)
	collect = func(err error) {
		// MultiError.As matches any member, so take lists apart by type,
		// not with errors.As.
		if multi, ok := err.(openapi3.MultiError); ok {
			for _, e := range multi {
				collect(e)
			}
			return
		}
		if re, ok := err.(*openapi3filter.RequestError); ok {
			name := "body"
			if re.Parameter != nil {
				name = re.Parameter.Name
			}
			if inner, ok := re.Err.(openapi3.MultiError); ok {
				for _, e := range inner {
					invalid = append(invalid, InvalidParam{Name: name + schemaPath(e), Reason: reason(e, re.Reason)})
				}
				return
			}
			invalid = append(invalid, InvalidParam{Name: name + schemaPath(re.Err), Reason: reason(re.Err, re.Reason)})
			return
		}
		invalid = append(invalid, InvalidParam{Name: "request", Reason: firstLine(err.Error())})
	}
	collect(err)
	reasons := make([]string, 0, len(invalid))
	for _, p := range invalid {
		reasons = append(reasons, p.Name+": "+p.Reason)
	}
	return &Error{
		Status:        http.StatusBadRequest,
		Title:         "Invalid parameter",
		Detail:        strings.Join(reasons, "; "),
		InvalidParams: invalid,
	}
}

// schemaPath is ".a.b" for a schema error at /a/b, else "".
func schemaPath(err error) string {
	var se *openapi3.SchemaError
	if !errors.As(err, &se) {
		return ""
	}
	parts := se.JSONPointer()
	if len(parts) == 0 {
		return ""
	}
	return "." + strings.Join(parts, ".")
}

func reason(err error, fallback string) string {
	var se *openapi3.SchemaError
	if errors.As(err, &se) && se.Reason != "" {
		return se.Reason
	}
	if err != nil {
		return firstLine(err.Error())
	}
	return fallback
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}
