package api

import (
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/erraggy/oastools/parser"
	"github.com/erraggy/oastools/walker"
)

// ComponentSchema is a schema the document names: an entry of
// components.schemas, or of definitions in OAS 2.0.
type ComponentSchema struct {
	Name string
	// Schema is nil for an entry written with no value.
	Schema *parser.Schema
}

// ComponentSchemas returns the document's named schemas in order of name. The
// walker's collector also counts every schema nested inside one (a property,
// an array's items) as a component schema, so the page reads the document.
func (a *ExploreAnalysis) ComponentSchemas() []ComponentSchema {
	if a == nil {
		return nil
	}
	return componentSchemas(a.ParseResult)
}

func componentSchemas(result *parser.ParseResult) []ComponentSchema {
	named := namedSchemas(result)
	schemas := make([]ComponentSchema, 0, len(named))
	for _, name := range slices.Sorted(maps.Keys(named)) {
		schemas = append(schemas, ComponentSchema{Name: name, Schema: named[name]})
	}
	return schemas
}

func namedSchemas(result *parser.ParseResult) map[string]*parser.Schema {
	if result == nil {
		return nil
	}
	if doc, ok := result.OAS3Document(); ok {
		if doc.Components == nil {
			return nil
		}
		return doc.Components.Schemas
	}
	if doc, ok := result.OAS2Document(); ok {
		return doc.Definitions
	}
	return nil
}

// refKind is a kind of reusable object a schema can be reached through.
type refKind uint8

const (
	refSchema refKind = iota
	refResponse
	refRequestBody
	refParameter
	refHeader
)

// refTarget names a reusable object of the document.
type refTarget struct {
	kind refKind
	name string
}

// refSite is a place in an operation, or among a path item's parameters, that
// holds references. Exactly one of response, body and param is set.
type refSite struct {
	// holder is the *parser.Operation, or the *parser.PathItem for one of
	// its own parameters.
	holder   any
	response string
	body     bool
	param    *parser.Parameter
}

// refGraph records which reusable objects each place in the document
// references, as written: nothing is followed while it is built.
//
// It reads a $ref on a schema, response, request body, parameter and header,
// to an object of that same kind under components (or the OAS 2.0 root). Not
// read, so a schema used only that way shows no usage for it: a discriminator
// mapping, a reference into paths, a media type under components (OAS 3.2),
// a path item's own $ref, $dynamicRef, and a schema nested deeper than the
// walker descends.
type refGraph struct {
	// pointers holds, per kind, where a local reference to that kind begins.
	pointers map[string]refKind

	schemas    map[string]*parser.Schema
	responses  map[string]*parser.Response
	bodies     map[string]*parser.RequestBody
	parameters map[string]*parser.Parameter
	headers    map[string]*parser.Header

	// componentOf names the reusable object a node is, by its address.
	componentOf map[any]refTarget

	// fromComponent and fromSite hold the references written inside each
	// reusable object and each site, in the order the walk met them.
	fromComponent map[refTarget][]refTarget
	fromSite      map[refSite][]refTarget

	// referencedBy is fromComponent the other way round: the reusable
	// objects that reference each one.
	referencedBy map[refTarget][]refTarget

	// itemOf is the path item an operation belongs to.
	itemOf map[*parser.Operation]*parser.PathItem
}

// newRefGraph reads every reference in the document once.
func newRefGraph(result *parser.ParseResult) *refGraph {
	g := &refGraph{
		componentOf:   make(map[any]refTarget),
		fromComponent: make(map[refTarget][]refTarget),
		fromSite:      make(map[refSite][]refTarget),
		referencedBy:  make(map[refTarget][]refTarget),
		itemOf:        make(map[*parser.Operation]*parser.PathItem),
	}
	if result == nil {
		return g
	}
	if doc, ok := result.OAS3Document(); ok {
		g.pointers = map[string]refKind{
			"#/components/schemas/":       refSchema,
			"#/components/responses/":     refResponse,
			"#/components/requestBodies/": refRequestBody,
			"#/components/parameters/":    refParameter,
			"#/components/headers/":       refHeader,
		}
		if doc.Components != nil {
			g.schemas = doc.Components.Schemas
			g.responses = doc.Components.Responses
			g.bodies = doc.Components.RequestBodies
			g.parameters = doc.Components.Parameters
			g.headers = doc.Components.Headers
		}
	} else if doc, ok := result.OAS2Document(); ok {
		g.pointers = map[string]refKind{
			"#/definitions/": refSchema,
			"#/responses/":   refResponse,
			"#/parameters/":  refParameter,
		}
		g.schemas = doc.Definitions
		g.responses = doc.Responses
		g.parameters = doc.Parameters
	}
	// A blank entry is a nil pointer, which names nothing.
	for name, node := range g.schemas {
		if node != nil {
			g.componentOf[node] = refTarget{refSchema, name}
		}
	}
	for name, node := range g.responses {
		if node != nil {
			g.componentOf[node] = refTarget{refResponse, name}
		}
	}
	for name, node := range g.bodies {
		if node != nil {
			g.componentOf[node] = refTarget{refRequestBody, name}
		}
	}
	for name, node := range g.parameters {
		if node != nil {
			g.componentOf[node] = refTarget{refParameter, name}
		}
	}
	for name, node := range g.headers {
		if node != nil {
			g.componentOf[node] = refTarget{refHeader, name}
		}
	}

	// The walk fails only for a document it cannot read, which has no
	// references to record either.
	_ = walker.Walk(result,
		walker.WithParentTracking(),
		walker.WithOperationHandler(func(wc *walker.WalkContext, op *parser.Operation) walker.Action {
			if item, ok := wc.ParentPathItem(); ok && op != nil {
				g.itemOf[op] = item
			}
			return walker.Continue
		}),
		walker.WithSchemaHandler(func(wc *walker.WalkContext, schema *parser.Schema) walker.Action {
			g.record(wc, schema, refSchema, schema.Ref)
			return walker.Continue
		}),
		walker.WithResponseHandler(func(wc *walker.WalkContext, response *parser.Response) walker.Action {
			g.record(wc, response, refResponse, response.Ref)
			return walker.Continue
		}),
		walker.WithRequestBodyHandler(func(wc *walker.WalkContext, body *parser.RequestBody) walker.Action {
			g.record(wc, body, refRequestBody, body.Ref)
			return walker.Continue
		}),
		walker.WithParameterHandler(func(wc *walker.WalkContext, param *parser.Parameter) walker.Action {
			g.record(wc, param, refParameter, param.Ref)
			return walker.Continue
		}),
		walker.WithHeaderHandler(func(wc *walker.WalkContext, header *parser.Header) walker.Action {
			g.record(wc, header, refHeader, header.Ref)
			return walker.Continue
		}),
	)

	for component, targets := range g.fromComponent {
		for _, target := range targets {
			g.referencedBy[target] = append(g.referencedBy[target], component)
		}
	}
	return g
}

// record files the reference written on node, which is of the given kind,
// under the place that holds it. A reference to another kind of object (a
// schema's $ref to a response) is not one the place can take, and is left out.
func (g *refGraph) record(wc *walker.WalkContext, node any, kind refKind, ref string) {
	// Most nodes hold no reference, and need no walk up their ancestors.
	if ref == "" {
		return
	}
	target, ok := g.target(ref)
	if !ok || target.kind != kind {
		return
	}

	// The node and its ancestors, nearest first.
	chain := []any{node}
	for _, ancestor := range wc.Ancestors() {
		chain = append(chain, ancestor.Node)
	}

	site := refSite{}
	for _, link := range chain {
		switch at := link.(type) {
		case *parser.Response:
			// The nearest operation's response; a callback inside it has
			// an operation of its own nearer than this one.
			site = refSite{response: wc.StatusCode}
		case *parser.RequestBody:
			site = refSite{body: true}
		case *parser.Parameter:
			site = refSite{param: at}
		case *parser.Operation:
			site.holder = at
			g.fromSite[site] = append(g.fromSite[site], target)
			return
		case *parser.PathItem:
			site.holder = at
			g.fromSite[site] = append(g.fromSite[site], target)
			return
		}
	}

	// No operation or path item holds it: the outermost node is a reusable
	// object, when it is one of the kinds a schema is reached through.
	if component, ok := g.componentOf[chain[len(chain)-1]]; ok {
		g.fromComponent[component] = append(g.fromComponent[component], target)
	}
}

// target reads a local reference to a reusable object the document holds. A
// pointer past the object (#/components/schemas/Order/properties/id) is a
// reference to the object. The name is tried as written first, then
// percent-decoded, since a name may itself hold percent text.
func (g *refGraph) target(ref string) (refTarget, bool) {
	if target, ok := g.targetAsWritten(ref); ok {
		return target, true
	}
	decoded, err := url.PathUnescape(ref)
	if err != nil || decoded == ref {
		return refTarget{}, false
	}
	return g.targetAsWritten(decoded)
}

func (g *refGraph) targetAsWritten(ref string) (refTarget, bool) {
	for pointer, kind := range g.pointers {
		rest, ok := strings.CutPrefix(ref, pointer)
		if !ok {
			continue
		}
		token, _, _ := strings.Cut(rest, "/")
		// RFC 6901: ~1 is a slash and ~0 a tilde, replaced in that order.
		name := strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		target := refTarget{kind, name}
		return target, g.holds(target)
	}
	return refTarget{}, false
}

func (g *refGraph) holds(target refTarget) bool {
	var ok bool
	switch target.kind {
	case refSchema:
		_, ok = g.schemas[target.name]
	case refResponse:
		_, ok = g.responses[target.name]
	case refRequestBody:
		_, ok = g.bodies[target.name]
	case refParameter:
		_, ok = g.parameters[target.name]
	case refHeader:
		_, ok = g.headers[target.name]
	}
	return ok
}

// sharedLeadingTo visits the shared objects (not schemas) from which
// references reach the given object without a schema between. mark is called
// for each one and says whether to go on from it, which it refuses for an
// object it has seen.
func (g *refGraph) sharedLeadingTo(to refTarget, mark func(refTarget) bool) {
	queue := []refTarget{to}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		for _, by := range g.referencedBy[at] {
			if by.kind != refSchema && mark(by) {
				queue = append(queue, by)
			}
		}
	}
}

// reach says, for one schema, what a reference to each reusable object means.
type reach struct {
	// direct holds the schema itself and the shared objects that lead to it
	// without another schema between.
	direct map[refTarget]bool
	// through holds the objects that lead to it by way of another schema,
	// each with the schema the way goes through first: the first in order of
	// name, where an object leads to several. An object in direct may be
	// here too, and direct is asked first.
	through map[refTarget]string
}

// reachOf works out the reach of the named schema by following references
// backwards from it, each reference once per pass.
func (g *refGraph) reachOf(schemaName string) reach {
	schema := refTarget{refSchema, schemaName}
	r := reach{direct: map[refTarget]bool{schema: true}, through: make(map[refTarget]string)}
	g.sharedLeadingTo(schema, func(shared refTarget) bool {
		if r.direct[shared] {
			return false
		}
		r.direct[shared] = true
		return true
	})

	// Every schema from which a chain of references reaches this one.
	var leading []string
	seen := make(map[refTarget]bool)
	queue := []refTarget{schema}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		for _, by := range g.referencedBy[at] {
			if seen[by] {
				continue
			}
			seen[by] = true
			queue = append(queue, by)
			if by.kind == refSchema {
				leading = append(leading, by.name)
			}
		}
	}

	// In order of name, so that an object leading to several is filed under
	// the first of them.
	slices.Sort(leading)
	for _, name := range leading {
		from := refTarget{refSchema, name}
		r.through[from] = name
		g.sharedLeadingTo(from, func(shared refTarget) bool {
			if _, filed := r.through[shared]; filed {
				return false
			}
			r.through[shared] = name
			return true
		})
	}
	return r
}

// parameter returns the parameter an entry of a parameters list stands for:
// the entry, or the shared parameter its reference leads to, which may be a
// reference in turn. It is nil for a reference that leads to none.
func (g *refGraph) parameter(entry *parser.Parameter) *parser.Parameter {
	seen := make(map[string]bool)
	for entry != nil && entry.Ref != "" {
		target, ok := g.target(entry.Ref)
		if !ok || target.kind != refParameter || seen[target.name] {
			return nil
		}
		seen[target.name] = true
		entry = g.parameters[target.name]
	}
	return entry
}

// usageSite is one place of an operation a schema can be used in.
type usageSite struct {
	context string
	targets []refTarget
}

// sites returns the places of an operation that hold references: the request
// body, each parameter, each response by status code, then the default
// response. A path item's parameter counts for the operation unless the
// operation states one of the same name and location. A response's headers
// are part of the response.
func (g *refGraph) sites(op *parser.Operation) []usageSite {
	body := usageSite{context: "request body"}
	body.targets = append(body.targets, g.fromSite[refSite{holder: op, body: true}]...)

	var params []usageSite
	stated := make(map[[2]string]bool)
	addParameters := func(holder any, entries []*parser.Parameter) {
		for _, entry := range entries {
			param := g.parameter(entry)
			if param == nil {
				continue
			}
			key := [2]string{param.Name, param.In}
			if _, isItem := holder.(*parser.PathItem); isItem && stated[key] {
				continue
			}
			stated[key] = true
			targets := g.fromSite[refSite{holder: holder, param: entry}]
			if param.In == parser.ParamInBody {
				body.targets = append(body.targets, targets...)
				continue
			}
			label := strings.TrimSpace(param.In + " parameter " + param.Name)
			params = append(params, usageSite{context: label, targets: targets})
		}
	}
	addParameters(op, op.Parameters)
	if item := g.itemOf[op]; item != nil {
		addParameters(item, item.Parameters)
	}

	sites := append([]usageSite{body}, params...)
	if op.Responses == nil {
		return sites
	}
	for _, status := range slices.Sorted(maps.Keys(op.Responses.Codes)) {
		sites = append(sites, usageSite{
			context: "response " + status,
			targets: g.fromSite[refSite{holder: op, response: status}],
		})
	}
	if op.Responses.Default != nil {
		sites = append(sites, usageSite{
			context: "response default",
			targets: g.fromSite[refSite{holder: op, response: "default"}],
		})
	}
	return sites
}

// usages finds where the operations use the named schema. It returns at
// most limit of them, and how many more there are.
func (g *refGraph) usages(operations []*walker.OperationInfo, schemaName string, limit int) (listed []SchemaUsage, omitted int) {
	r := g.reachOf(schemaName)

	for _, info := range operations {
		for _, site := range g.sites(info.Operation) {
			through, used := "", false
			for _, target := range site.targets {
				if r.direct[target] {
					through, used = "", true
					break
				}
				// Reached through another schema: name the first of
				// those the site leads to, in order of name.
				if name, ok := r.through[target]; ok && (!used || name < through) {
					through, used = name, true
				}
			}
			switch {
			case !used:
			case len(listed) == limit:
				omitted++
			default:
				listed = append(listed, SchemaUsage{
					Method:       info.Method,
					PathTemplate: info.PathTemplate,
					Context:      site.context,
					Through:      through,
				})
			}
		}
	}
	return listed, omitted
}
