package api

import (
	"maps"
	"net/url"
	"slices"
	"strings"
	"unsafe"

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

// refTarget is a reusable object of the document, as its number in
// refGraph.named. A name is of any length and many references can share one
// by a YAML alias, so everything worked out for a request goes by the number.
type refTarget int

// namedTarget is what a refTarget numbers.
type namedTarget struct {
	kind refKind
	name string
}

// textAt is where a string's bytes are, which says two strings are one text
// without reading them. A YAML alias gives every place that uses it the same
// bytes, so a long text repeated that way is read once.
type textAt struct {
	data *byte
	size int
}

func placeOf(text string) textAt {
	// The address is only compared with other addresses. Nothing is read
	// or written through it.
	return textAt{unsafe.StringData(text), len(text)} //nolint:gosec // G103: see above
}

// texts numbers each distinct text it is asked about.
type texts struct {
	seen   map[textAt]int
	number map[string]int
}

func newTexts() *texts {
	return &texts{seen: make(map[textAt]int), number: make(map[string]int)}
}

func (t *texts) of(text string) int {
	where := placeOf(text)
	if number, ok := t.seen[where]; ok {
		return number
	}
	number, ok := t.number[text]
	if !ok {
		number = len(t.number)
		t.number[text] = number
	}
	t.seen[where] = number
	return number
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

	// named holds every reusable object, nodes the value of each (a nil
	// pointer for a blank entry), and targetOf its number. Within a kind the numbers
	// are in order of name.
	named    []namedTarget
	nodes    []any
	targetOf map[namedTarget]refTarget

	// read holds what each reference text met while the graph was built
	// leads to, so that a request reads none again.
	read     map[textAt]readRef
	building bool

	// componentOf names the reusable object a node is, by its address.
	componentOf map[any]refTarget

	// fromComponent and fromSite hold the references written inside each
	// reusable object and each site, in the order the walk met them.
	fromComponent map[refTarget][]refTarget
	fromSite      map[refSite][]refTarget

	// referencedBy is fromComponent the other way round: the reusable
	// objects that reference each one.
	referencedBy map[refTarget][]refTarget

	// sharedParameter is the parameter each shared parameter stands for:
	// itself, or the one its chain of references ends at, and nil when the
	// chain ends nowhere.
	sharedParameter map[refTarget]*parser.Parameter

	// itemOf is the path item an operation belongs to.
	itemOf map[*parser.Operation]*parser.PathItem
}

// readRef is what a reference text leads to, and whether to anything.
type readRef struct {
	target refTarget
	ok     bool
}

// newRefGraph reads every reference in the document once.
func newRefGraph(result *parser.ParseResult) *refGraph {
	g := &refGraph{
		componentOf:   make(map[any]refTarget),
		fromComponent: make(map[refTarget][]refTarget),
		fromSite:      make(map[refSite][]refTarget),
		referencedBy:  make(map[refTarget][]refTarget),
		itemOf:        make(map[*parser.Operation]*parser.PathItem),
		targetOf:      make(map[namedTarget]refTarget),
		read:          make(map[textAt]readRef),
	}
	if result == nil {
		return g
	}
	g.building = true
	defer func() { g.building = false }()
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
	g.numberComponents()

	// The walk fails only for a document it cannot read, which has no
	// references to record either.
	_ = walker.Walk(result,
		walker.WithLazyPaths(), // no handler here reads a path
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
	g.resolveSharedParameters()
	return g
}

// numberComponents gives every reusable object its number, in order of kind
// and name, and files each one that has a value under its address. A blank
// entry is a nil pointer: it has a name, and is no node.
func (g *refGraph) numberComponents() {
	number := func(kind refKind, name string, node any, blank bool) {
		named := namedTarget{kind, name}
		g.targetOf[named] = refTarget(len(g.named))
		if !blank {
			g.componentOf[node] = g.targetOf[named]
		}
		g.named = append(g.named, named)
		g.nodes = append(g.nodes, node)
	}
	for _, name := range slices.Sorted(maps.Keys(g.schemas)) {
		number(refSchema, name, g.schemas[name], g.schemas[name] == nil)
	}
	for _, name := range slices.Sorted(maps.Keys(g.responses)) {
		number(refResponse, name, g.responses[name], g.responses[name] == nil)
	}
	for _, name := range slices.Sorted(maps.Keys(g.bodies)) {
		number(refRequestBody, name, g.bodies[name], g.bodies[name] == nil)
	}
	for _, name := range slices.Sorted(maps.Keys(g.parameters)) {
		number(refParameter, name, g.parameters[name], g.parameters[name] == nil)
	}
	for _, name := range slices.Sorted(maps.Keys(g.headers)) {
		number(refHeader, name, g.headers[name], g.headers[name] == nil)
	}
}

// resolveSharedParameters follows each chain of shared parameters once, and
// files every parameter on it under where it ends.
func (g *refGraph) resolveSharedParameters() {
	g.sharedParameter = make(map[refTarget]*parser.Parameter, len(g.parameters))
	for start, named := range g.named {
		if named.kind != refParameter {
			continue
		}
		var chain []refTarget
		onChain := make(map[refTarget]bool)
		var end *parser.Parameter
		for at := refTarget(start); ; {
			if resolved, done := g.sharedParameter[at]; done {
				end = resolved
				break
			}
			if onChain[at] {
				break // a circle ends nowhere
			}
			onChain[at] = true
			chain = append(chain, at)
			param, _ := g.nodes[at].(*parser.Parameter)
			if param == nil {
				break
			}
			if param.Ref == "" {
				end = param
				break
			}
			target, ok := g.target(param.Ref)
			if !ok || g.named[target].kind != refParameter {
				break
			}
			at = target
		}
		for _, at := range chain {
			g.sharedParameter[at] = end
		}
	}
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
	if !ok || g.named[target].kind != kind {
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
	where := placeOf(ref)
	if found, ok := g.read[where]; ok {
		return found.target, found.ok
	}
	target, ok := g.targetAsWritten(ref)
	if !ok {
		if decoded, err := url.PathUnescape(ref); err == nil && decoded != ref {
			target, ok = g.targetAsWritten(decoded)
		}
	}
	// A request only reads the graph, which requests share.
	if g.building {
		g.read[where] = readRef{target, ok}
	}
	return target, ok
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
		target, ok := g.targetOf[namedTarget{kind, name}]
		return target, ok
	}
	return 0, false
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
			if g.named[by].kind != refSchema && mark(by) {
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
	through map[refTarget]refTarget
}

// reachOf works out the reach of the named schema by following references
// backwards from it, each reference once per pass.
func (g *refGraph) reachOf(schemaName string) reach {
	r := reach{direct: make(map[refTarget]bool), through: make(map[refTarget]refTarget)}
	schema, ok := g.targetOf[namedTarget{refSchema, schemaName}]
	if !ok {
		return r
	}
	r.direct[schema] = true
	g.sharedLeadingTo(schema, func(shared refTarget) bool {
		if r.direct[shared] {
			return false
		}
		r.direct[shared] = true
		return true
	})

	// Every schema from which a chain of references reaches this one.
	var leading []refTarget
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
			if g.named[by].kind == refSchema {
				leading = append(leading, by)
			}
		}
	}

	// In order of name, so that an object leading to several is filed under
	// the first of them.
	slices.Sort(leading)
	for _, from := range leading {
		r.through[from] = from
		g.sharedLeadingTo(from, func(shared refTarget) bool {
			if _, filed := r.through[shared]; filed {
				return false
			}
			r.through[shared] = from
			return true
		})
	}
	return r
}

// parameter returns the parameter an entry of a parameters list stands for:
// the entry, or the shared parameter its reference leads to. It is nil for a
// reference that leads to none.
func (g *refGraph) parameter(entry *parser.Parameter) *parser.Parameter {
	if entry == nil || entry.Ref == "" {
		return entry
	}
	target, ok := g.target(entry.Ref)
	if !ok || g.named[target].kind != refParameter {
		return nil
	}
	return g.sharedParameter[target]
}

// use is what one place means for the schema asked about.
type use struct {
	used bool
	// through is the first schema on the way, or itself where the place
	// references the schema asked about.
	through refTarget
}

// itself is the use.through of a reference to the schema asked about.
const itself refTarget = -1

// better reports whether u is the use to show when a place has both: a
// reference to the schema itself, then the first schema on the way by name.
func (u use) better(other use) bool {
	if !u.used || !other.used {
		return u.used
	}
	// A reference to the schema itself sorts first, then schemas in order
	// of name, which is the order of their numbers.
	return u.through < other.through
}

// useOf works out what the references of one place mean.
func (r reach) useOf(targets []refTarget) use {
	best := use{}
	for _, target := range targets {
		found := use{}
		if r.direct[target] {
			found = use{used: true, through: itself}
		} else if schema, ok := r.through[target]; ok {
			found = use{used: true, through: schema}
		}
		if found.better(best) {
			best = found
		}
	}
	return best
}

// parameterKeys numbers each name and location a parameter has, which is
// what an operation's parameter replaces a path item's by.
type parameterKeys struct {
	texts  *texts
	number map[[2]int]int
}

func newParameterKeys() *parameterKeys {
	return &parameterKeys{texts: newTexts(), number: make(map[[2]int]int)}
}

func (k *parameterKeys) of(param *parser.Parameter) int {
	named := [2]int{k.texts.of(param.Name), k.texts.of(param.In)}
	key, ok := k.number[named]
	if !ok {
		key = len(k.number)
		k.number[named] = key
	}
	return key
}

// parameterUse is a parameter that uses the schema asked about.
type parameterUse struct {
	param *parser.Parameter
	key   int
	use   use
}

// itemUses is what a path item's own parameters mean for the schema asked
// about, worked out once for all the operations under the path item. Only the
// first parameter of each name and location counts, and only those that use
// the schema are kept.
type itemUses struct {
	// params are the parameters outside the body, in list order.
	params []parameterUse
	// bodies are the body parameters, the best use first.
	bodies []parameterUse
	// keys holds the key of every entry of params.
	keys map[int]bool
}

func (g *refGraph) itemUses(item *parser.PathItem, r reach, keys *parameterKeys) *itemUses {
	uses := &itemUses{keys: make(map[int]bool)}
	seen := make(map[int]bool)
	for _, entry := range item.Parameters {
		param := g.parameter(entry)
		if param == nil {
			continue
		}
		key := keys.of(param)
		if seen[key] {
			continue
		}
		seen[key] = true
		found := r.useOf(g.fromSite[refSite{holder: item, param: entry}])
		switch {
		case !found.used:
		case param.In == parser.ParamInBody:
			uses.bodies = append(uses.bodies, parameterUse{param, key, found})
		default:
			uses.params = append(uses.params, parameterUse{param, key, found})
			uses.keys[key] = true
		}
	}
	slices.SortStableFunc(uses.bodies, func(a, b parameterUse) int {
		switch {
		case a.use.better(b.use):
			return -1
		case b.use.better(a.use):
			return 1
		}
		return 0
	})
	return uses
}

// maxShownNameRunes is how much of a method, a path, a parameter's name or
// location, a status code or a schema name a usage shows. Each is repeated on
// every row it appears in.
const maxShownNameRunes = 120

// shownName shortens a name to maxShownNameRunes, and marks that it did.
func shownName(name string) string {
	at := 0
	for i := range name {
		if at == maxShownNameRunes {
			return name[:i] + "…"
		}
		at++
	}
	return name
}

// usages finds where the operations use the named schema: for each
// operation the request body, each parameter (its own, then those of its
// path item that it does not replace by one of the same name and location),
// each response by status code, then the default response. A response's
// headers are part of the response. It returns at most limit usages, and how
// many more there are.
//
// The work is bounded by the size of the document and the limit: a path
// item's parameters are worked out once, and past the limit they are counted
// without being visited.
func (g *refGraph) usages(operations []*walker.OperationInfo, schemaName string, limit int) (listed []SchemaUsage, omitted int) {
	r := g.reachOf(schemaName)
	items := make(map[*parser.PathItem]*itemUses)
	keys := newParameterKeys()

	for _, info := range operations {
		op := info.Operation
		list := func(usageContext string, found use) {
			switch {
			case !found.used:
			case len(listed) == limit:
				omitted++
			default:
				through := ""
				if found.through != itself {
					through = shownName(g.named[found.through].name)
				}
				listed = append(listed, SchemaUsage{
					Method:       shownName(info.Method),
					PathTemplate: shownName(info.PathTemplate),
					Context:      usageContext,
					Through:      through,
				})
			}
		}
		parameterLabel := func(param *parser.Parameter) string {
			return strings.TrimSpace(shownName(param.In) + " parameter " + shownName(param.Name))
		}

		// The operation's own parameters. A body parameter (OAS 2.0) is
		// part of the request body.
		body := r.useOf(g.fromSite[refSite{holder: op, body: true}])
		var own []parameterUse
		stated := make(map[int]bool, len(op.Parameters))
		for _, entry := range op.Parameters {
			param := g.parameter(entry)
			if param == nil {
				continue
			}
			key := keys.of(param)
			stated[key] = true
			found := r.useOf(g.fromSite[refSite{holder: op, param: entry}])
			if param.In != parser.ParamInBody {
				own = append(own, parameterUse{param, key, found})
			} else if found.better(body) {
				body = found
			}
		}

		var inherited *itemUses
		if item := g.itemOf[op]; item != nil {
			if inherited = items[item]; inherited == nil {
				inherited = g.itemUses(item, r, keys)
				items[item] = inherited
			}
		}
		if inherited != nil {
			// The best body parameter the operation does not replace.
			for _, param := range inherited.bodies {
				if !stated[param.key] {
					if param.use.better(body) {
						body = param.use
					}
					break
				}
			}
		}

		list("request body", body)
		for _, param := range own {
			list(parameterLabel(param.param), param.use)
		}
		if inherited != nil {
			// How many of the path item's parameters the operation
			// keeps, so that those past the limit need no visit.
			kept := len(inherited.params)
			for key := range stated {
				if inherited.keys[key] {
					kept--
				}
			}
			for _, param := range inherited.params {
				if len(listed) == limit {
					break
				}
				if !stated[param.key] {
					list(parameterLabel(param.param), param.use)
					kept--
				}
			}
			omitted += kept
		}

		if op.Responses == nil {
			continue
		}
		for _, status := range slices.Sorted(maps.Keys(op.Responses.Codes)) {
			list("response "+shownName(status), r.useOf(g.fromSite[refSite{holder: op, response: status}]))
		}
		if op.Responses.Default != nil {
			list("response default", r.useOf(g.fromSite[refSite{holder: op, response: "default"}]))
		}
	}
	return listed, omitted
}
