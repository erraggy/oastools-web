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
type refGraph struct {
	// pointers holds, per kind, where a local reference to that kind begins.
	pointers map[string]refKind

	schemas    map[string]*parser.Schema
	responses  map[string]*parser.Response
	bodies     map[string]*parser.RequestBody
	parameters map[string]*parser.Parameter

	// componentOf names the reusable object a node is, by its address.
	componentOf map[any]refTarget

	// fromComponent and fromSite hold the references written inside each
	// reusable object and each site, in the order the walk met them.
	fromComponent map[refTarget][]refTarget
	fromSite      map[refSite][]refTarget

	// itemOf is the path item an operation belongs to.
	itemOf map[*parser.Operation]*parser.PathItem
}

// newRefGraph reads every reference in the document once.
func newRefGraph(result *parser.ParseResult) *refGraph {
	g := &refGraph{
		componentOf:   make(map[any]refTarget),
		fromComponent: make(map[refTarget][]refTarget),
		fromSite:      make(map[refSite][]refTarget),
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
		}
		if doc.Components != nil {
			g.schemas = doc.Components.Schemas
			g.responses = doc.Components.Responses
			g.bodies = doc.Components.RequestBodies
			g.parameters = doc.Components.Parameters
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
			g.record(wc, schema, schema.Ref)
			return walker.Continue
		}),
		walker.WithResponseHandler(func(wc *walker.WalkContext, response *parser.Response) walker.Action {
			g.record(wc, response, response.Ref)
			return walker.Continue
		}),
		walker.WithRequestBodyHandler(func(wc *walker.WalkContext, body *parser.RequestBody) walker.Action {
			g.record(wc, body, body.Ref)
			return walker.Continue
		}),
		walker.WithParameterHandler(func(wc *walker.WalkContext, param *parser.Parameter) walker.Action {
			g.record(wc, param, param.Ref)
			return walker.Continue
		}),
	)
	return g
}

// record files the reference written on node under the place that holds it.
func (g *refGraph) record(wc *walker.WalkContext, node any, ref string) {
	// Most nodes hold no reference, and need no walk up their ancestors.
	if ref == "" {
		return
	}
	target, ok := g.target(ref)
	if !ok {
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
	}
	return ok
}

// firstSchemas returns the named schemas the given references lead to
// without passing through another schema: a shared response, request body or
// parameter is followed, a schema is where it stops.
func (g *refGraph) firstSchemas(targets []refTarget) map[string]bool {
	schemas := make(map[string]bool)
	seen := make(map[refTarget]bool)
	var follow func(targets []refTarget)
	follow = func(targets []refTarget) {
		for _, target := range targets {
			if seen[target] {
				continue
			}
			seen[target] = true
			if target.kind == refSchema {
				schemas[target.name] = true
				continue
			}
			follow(g.fromComponent[target])
		}
	}
	follow(targets)
	return schemas
}

// leadingTo returns the named schemas from which a chain of references
// reaches the given schema, the schema itself not among them unless it
// reaches itself.
func (g *refGraph) leadingTo(schemaName string) map[string]bool {
	// Which schemas reference each schema, shared objects followed.
	referencedBy := make(map[string][]string)
	for component := range g.fromComponent {
		if component.kind != refSchema {
			continue
		}
		for name := range g.firstSchemas(g.fromComponent[component]) {
			referencedBy[name] = append(referencedBy[name], component.name)
		}
	}

	leading := make(map[string]bool)
	queue := []string{schemaName}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		for _, from := range referencedBy[name] {
			if !leading[from] {
				leading[from] = true
				queue = append(queue, from)
			}
		}
	}
	return leading
}

// parameter returns the parameter an entry of a parameters list stands for:
// the entry, or the shared parameter it references.
func (g *refGraph) parameter(entry *parser.Parameter) *parser.Parameter {
	if entry == nil || entry.Ref == "" {
		return entry
	}
	target, ok := g.target(entry.Ref)
	if !ok || target.kind != refParameter {
		return nil
	}
	return g.parameters[target.name]
}

// usageSite is one place of an operation a schema can be used in.
type usageSite struct {
	context string
	targets []refTarget
}

// sites returns the places of an operation that hold references: the request
// body, each parameter, each response by status code, then the default
// response. A path item's parameter counts for the operation unless the
// operation states one of the same name and location.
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
			params = append(params, usageSite{context: "parameter " + param.Name, targets: targets})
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

// usages finds where the operations use the named schema.
func (g *refGraph) usages(operations []*walker.OperationInfo, schemaName string) []SchemaUsage {
	leading := g.leadingTo(schemaName)

	var usages []SchemaUsage
	for _, info := range operations {
		for _, site := range g.sites(info.Operation) {
			first := g.firstSchemas(site.targets)
			usage := SchemaUsage{Method: info.Method, PathTemplate: info.PathTemplate, Context: site.context}
			if !first[schemaName] {
				// Reached through another schema: name the first of
				// those the site references, in order of name.
				through := slices.Sorted(maps.Keys(first))
				at := slices.IndexFunc(through, func(name string) bool { return leading[name] })
				if at < 0 {
					continue
				}
				usage.Through = through[at]
			}
			usages = append(usages, usage)
		}
	}
	return usages
}
