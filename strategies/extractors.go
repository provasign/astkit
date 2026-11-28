package strategies

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/rust"

	"github.com/provasign/astkit"
	"github.com/provasign/astkit/internalast"
	"github.com/provasign/astkit/textmask"
)

// ─── Go ───────────────────────────────────────────────────────────────────────

// extractGoNodes walks the top-level children of a Go source_file node.
// Only package-level declarations are extracted; symbols inside function
// bodies (local vars, closures) are intentionally skipped.
func extractGoNodes(root *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	for i := 0; i < int(root.ChildCount()); i++ {
		n := root.Child(i)
		if n == nil {
			continue
		}
		switch n.Type() {
		case "function_declaration":
			if sym := goFuncSym(n, filePath, blobSHA, src, imports); sym != nil {
				out = append(out, *sym)
			}
		case "method_declaration":
			if sym := goMethodSym(n, filePath, blobSHA, src, imports); sym != nil {
				out = append(out, *sym)
			}
		case "type_declaration":
			out = append(out, goTypeDecl(n, filePath, blobSHA, src, imports)...)
		case "const_declaration":
			out = append(out, goConstDecl(n, filePath, blobSHA, src, imports)...)
		case "var_declaration":
			out = append(out, goVarDecl(n, filePath, blobSHA, src, imports)...)
		}
	}
	return out
}

func goFuncSym(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string) *astkit.Symbol {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	body := n.ChildByFieldName("body")
	return &astkit.Symbol{
		Kind:           astkit.KindFunction,
		Name:           name,
		QualifiedName:  name,
		Signature:      funcSig(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       internalast.IsCapitalized(name),
		Body:           raw,
		TypeParameters: goTypeParameters(n, src),
		CallSites:      goCallSites(body, src),
	}
}

func goMethodSym(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string) *astkit.Symbol {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(src)
	receiver := goReceiverTypeName(n, src)
	raw := n.Content(src)
	body := n.ChildByFieldName("body")
	return &astkit.Symbol{
		Kind:           astkit.KindMethod,
		Name:           name,
		QualifiedName:  name,
		Signature:      funcSig(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       internalast.IsCapitalized(name),
		Body:           raw,
		ParentName:     receiver,
		TypeParameters: goTypeParameters(n, src),
		CallSites:      goCallSites(body, src),
	}
}

// goReceiverTypeName extracts the bare type name from a method receiver.
// For `func (s *Service) Login(...)` it returns "Service".
func goReceiverTypeName(method *sitter.Node, src []byte) string {
	recv := method.ChildByFieldName("receiver")
	if recv == nil {
		return ""
	}
	for i := 0; i < int(recv.ChildCount()); i++ {
		param := recv.Child(i)
		if param == nil || param.Type() != "parameter_declaration" {
			continue
		}
		typeNode := param.ChildByFieldName("type")
		if typeNode == nil {
			continue
		}
		if name := goReceiverNamedType(typeNode, src); name != "" {
			return name
		}
	}
	return ""
}

// goReceiverNamedType unwraps pointer and generic receiver types. The Go
// grammar nests Task[T] under generic_type (and *Task[T] under pointer_type),
// so looking only at the receiver type's direct children loses the method's
// parent entirely.
func goReceiverNamedType(n *sitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	if n.Type() == "type_identifier" {
		return n.Content(src)
	}
	for i := 0; i < int(n.ChildCount()); i++ {
		if name := goReceiverNamedType(n.Child(i), src); name != "" {
			return name
		}
	}
	return ""
}

// goTypeDecl handles `type X struct{}`, `type X interface{}`, `type X Y`,
// aliases (`type ID = string`, a type_alias node rather than a type_spec) and
// grouped `type (X ...; Y ...)` declarations.
func goTypeDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	for i := 0; i < int(n.ChildCount()); i++ {
		spec := n.Child(i)
		if spec == nil || (spec.Type() != "type_spec" && spec.Type() != "type_alias") {
			continue
		}
		nameNode := spec.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		name := nameNode.Content(src)
		kind := astkit.KindType
		typeNode := spec.ChildByFieldName("type")
		if typeNode != nil {
			switch typeNode.Type() {
			case "struct_type":
				kind = astkit.KindStruct
			case "interface_type":
				kind = astkit.KindInterface
			}
		}
		raw := goStandaloneDecl("type", spec.Content(src))
		out = append(out, astkit.Symbol{
			Kind:           kind,
			Name:           name,
			QualifiedName:  name,
			Signature:      goStandaloneDecl("type", internalast.FirstLineSig(spec, src, nil)),
			Span:           internalast.NodeSpan(spec),
			Exported:       internalast.IsCapitalized(name),
			Body:           raw,
			TypeParameters: goTypeParameters(spec, src),
		})
		if kind == astkit.KindStruct {
			out = append(out, goStructFields(typeNode, name, src)...)
		}
		if kind == astkit.KindInterface {
			out = append(out, goInterfaceMethods(typeNode, name, goTypeParameters(spec, src), src)...)
		}
	}
	return out
}

// goInterfaceMethods emits one KindMethod per method element of an interface
// type, parented to the interface: `lookup Reader.Read` otherwise fell back to
// the whole interface. Embedded interfaces and type-set elements (`io.Closer`,
// `~int | string`) declare no method name of their own and are skipped.
// Methods of a generic interface (`type Store[T any] interface`) carry the
// interface's type parameters, as a Go method has none of its own: T in
// `Get(k string) T` is then a wildcard, and consumers can tell the contract
// is generic from the member alone.
func goInterfaceMethods(ifaceType *sitter.Node, parent string, typeParams []string, src []byte) []astkit.Symbol {
	var out []astkit.Symbol
	for i := 0; i < int(ifaceType.NamedChildCount()); i++ {
		elem := ifaceType.NamedChild(i)
		if elem == nil || elem.Type() != "method_elem" {
			continue
		}
		nameNode := elem.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		name := nameNode.Content(src)
		raw := elem.Content(src)
		out = append(out, astkit.Symbol{
			Kind:           astkit.KindMethod,
			Name:           name,
			QualifiedName:  name,
			ParentName:     parent,
			Signature:      internalast.FirstLineSig(elem, src, internalast.IsAttributeSection),
			Span:           internalast.NodeSpan(elem),
			Exported:       internalast.IsCapitalized(name),
			Body:           raw,
			TypeParameters: typeParams,
			// A contract, not an implementation: "declaration" keeps it out of
			// call-target resolution, the same as TS interface members. As a
			// callable target it drew calls away from the concrete methods
			// the go-ssa-vta oracle records (gin recall 0.9452 -> 0.9346 in
			// grove's Edge accuracy CI, v0.59.0).
			Annotations: []string{"declaration"},
		})
	}
	return out
}

// goStructFields emits one KindField per named field of a struct type, parented
// to the struct. Go was the only field-bearing language with none indexed, so
// `lookup Context.Errors` (a gin field) fell through to errorMsgs.Errors, another
// type's method (2026-09-25). One symbol per name in `A, B int`. Embedded fields
// have no name of their own and are skipped: naming them after their type would
// put a second symbol under every embedded type's name. The signature is
// "Name Type" without the struct tag, so tag text never reaches type matching.
func goStructFields(structType *sitter.Node, parent string, src []byte) []astkit.Symbol {
	list := internalast.FindChildByType(structType, "field_declaration_list")
	if list == nil {
		return nil
	}
	var out []astkit.Symbol
	for i := 0; i < int(list.NamedChildCount()); i++ {
		fd := list.NamedChild(i)
		if fd == nil || fd.Type() != "field_declaration" {
			continue
		}
		typeNode := fd.ChildByFieldName("type")
		if typeNode == nil {
			continue
		}
		typ := typeNode.Content(src)
		for j := 0; j < int(fd.NamedChildCount()); j++ {
			nameNode := fd.NamedChild(j)
			if nameNode == nil || nameNode.Type() != "field_identifier" {
				continue
			}
			name := nameNode.Content(src)
			out = append(out, astkit.Symbol{
				Kind:          astkit.KindField,
				Name:          name,
				QualifiedName: name,
				ParentName:    parent,
				Signature:     name + " " + typ,
				Span:          internalast.NodeSpan(fd),
				Exported:      internalast.IsCapitalized(name),
				Body:          fd.Content(src),
			})
		}
	}
	return out
}

// goConstDecl handles `const X = ...` and grouped `const (X = ...; Y = ...)`.
func goConstDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	for i := 0; i < int(n.ChildCount()); i++ {
		spec := n.Child(i)
		if spec == nil || spec.Type() != "const_spec" {
			continue
		}
		raw := goStandaloneDecl("const", spec.Content(src))
		for _, name := range goSpecNames(spec, src) {
			out = append(out, astkit.Symbol{
				Kind:          astkit.KindConst,
				Name:          name,
				QualifiedName: name,
				Signature:     strings.TrimSpace(raw),
				Span:          internalast.NodeSpan(spec),
				Exported:      internalast.IsCapitalized(name),
				Body:          raw,
			})
		}
	}
	return out
}

// goVarDecl handles `var X = ...`, `var X, Y = 1, 2` and grouped
// `var (X = ...; Y = ...)`. The grammar wraps a grouped block's specs in a
// var_spec_list (unlike const_spec), so a grouped block was indexed as nothing
// at all — gin's `var ( ErrX = errors.New(...) )` sentinels among them.
// Only package-level var declarations reach this function (called from the root walk).
func goVarDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	for i := 0; i < int(n.ChildCount()); i++ {
		spec := n.Child(i)
		if spec != nil && spec.Type() == "var_spec_list" {
			out = append(out, goVarDecl(spec, filePath, blobSHA, src, imports)...)
			continue
		}
		if spec == nil || spec.Type() != "var_spec" {
			continue
		}
		raw := goStandaloneDecl("var", spec.Content(src))
		for _, name := range goSpecNames(spec, src) {
			out = append(out, astkit.Symbol{
				Kind:          astkit.KindVariable,
				Name:          name,
				QualifiedName: name,
				Signature:     goStandaloneDecl("var", internalast.FirstLineSig(spec, src, nil)),
				Span:          internalast.NodeSpan(spec),
				Exported:      internalast.IsCapitalized(name),
				Body:          raw,
			})
		}
	}
	return out
}

func goStandaloneDecl(keyword, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, keyword+" ") || strings.HasPrefix(trimmed, keyword+"(") {
		return raw
	}
	return keyword + " " + raw
}

// goSpecNames returns every name a var_spec or const_spec declares. The
// grammar repeats the "name" field once per identifier (`var C, D = 1, 2`),
// so ChildByFieldName("name") alone kept only C.
func goSpecNames(spec *sitter.Node, src []byte) []string {
	var names []string
	for i := 0; i < int(spec.ChildCount()); i++ {
		if spec.FieldNameForChild(i) != "name" {
			continue
		}
		if c := spec.Child(i); c != nil {
			names = append(names, goIdentifierNames(c, src)...)
		}
	}
	return names
}

// goIdentifierNames extracts one or more identifier names from a node that may
// be a bare "identifier" or a comma-separated list.
func goIdentifierNames(n *sitter.Node, src []byte) []string {
	if n.Type() == "identifier" {
		return []string{n.Content(src)}
	}
	var names []string
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c != nil && c.Type() == "identifier" {
			names = append(names, c.Content(src))
		}
	}
	return names
}

// ─── TypeScript / JavaScript (including TSX and JSX) ─────────────────────────
//
// JS/TS export detection: the `exported` parameter is set to true when the
// symbol is a direct child of an `export_statement` node. This correctly marks
// lowercase symbols like `export function login()` as exported.

func extractJSNodes(root *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	jsVisit(root, filePath, blobSHA, language, src, imports, "", false, &out)
	jsLocalFunctions(root, filePath, blobSHA, language, src, imports, &out)
	out = jsDedupeThisFields(out)
	for name := range jsNamedExports(root, src) {
		for i := range out {
			if out[i].ParentName == "" && out[i].Name == name {
				out[i].Exported = true
			}
		}
	}
	return out
}

// jsNamedExports collects the local binding in `export { local as public }`.
// These clauses are separate statements, often after the declaration, so the
// declaration visitor cannot learn export status while constructing a symbol.
func jsNamedExports(root *sitter.Node, src []byte) map[string]bool {
	out := map[string]bool{}
	if root == nil {
		return out
	}
	for i := 0; i < int(root.NamedChildCount()); i++ {
		stmt := root.NamedChild(i)
		if stmt == nil || stmt.Type() != "export_statement" || stmt.ChildByFieldName("source") != nil {
			continue
		}
		for j := 0; j < int(stmt.NamedChildCount()); j++ {
			clause := stmt.NamedChild(j)
			if clause == nil || clause.Type() != "export_clause" {
				continue
			}
			for k := 0; k < int(clause.NamedChildCount()); k++ {
				spec := clause.NamedChild(k)
				if spec == nil || spec.Type() != "export_specifier" {
					continue
				}
				if name := spec.ChildByFieldName("name"); name != nil {
					out[name.Content(src)] = true
				}
			}
		}
	}
	return out
}

func jsVisit(node *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, exported bool, out *[]astkit.Symbol) {
	for i := 0; i < int(node.ChildCount()); i++ {
		jsVisitChild(node.Child(i), filePath, blobSHA, language, src, imports, parentClass, exported, out)
	}
}

func jsVisitChild(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, exported bool, out *[]astkit.Symbol) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "function_declaration", "generator_function_declaration":
		if sym := jsNamedSym(n, "name", filePath, blobSHA, language, src, imports, astkit.KindFunction, parentClass, exported); sym != nil {
			*out = append(*out, *sym)
		}
	case "class_declaration", "abstract_class_declaration":
		jsClassDecl(n, filePath, blobSHA, language, src, imports, parentClass, exported, out)
	case "interface_declaration": // TypeScript / TSX
		if sym := jsNamedSym(n, "name", filePath, blobSHA, language, src, imports, astkit.KindInterface, parentClass, exported); sym != nil {
			*out = append(*out, *sym)
			jsInterfaceMembers(n, filePath, blobSHA, language, src, imports, sym.QualifiedName, out)
		}
	case "type_alias_declaration": // TypeScript / TSX
		if sym := jsNamedSym(n, "name", filePath, blobSHA, language, src, imports, astkit.KindType, parentClass, exported); sym != nil {
			*out = append(*out, *sym)
		}
	case "enum_declaration": // TypeScript / TSX
		if sym := jsNamedSym(n, "name", filePath, blobSHA, language, src, imports, astkit.KindEnum, parentClass, exported); sym != nil {
			*out = append(*out, *sym)
			jsEnumMembers(n, sym.QualifiedName, exported, src, out)
		}
	case "internal_module", "module": // TS `namespace Foo {}` / `module Foo {}`
		if sym := jsNamedSym(n, "name", filePath, blobSHA, language, src, imports, astkit.KindNamespace, parentClass, exported); sym != nil {
			*out = append(*out, *sym)
			body := n.ChildByFieldName("body")
			if body != nil {
				jsVisit(body, filePath, blobSHA, language, src, imports, sym.QualifiedName, false, out)
			}
		}
	case "method_definition", "abstract_method_signature":
		// Class methods are never themselves exported even if the class is.
		// Abstract method signatures are real declarations: they're the
		// dispatch point subclass implementations override, so graph
		// consumers need them as symbols.
		jsMethodDef(n, filePath, blobSHA, language, src, imports, parentClass, out)
	case "public_field_definition", "field_definition":
		jsFieldDef(n, filePath, blobSHA, language, src, imports, parentClass, out)
	case "export_statement":
		// Unwrap export_statement and mark children as exported.
		jsUnwrapExport(n, filePath, blobSHA, language, src, imports, parentClass, out)
	case "lexical_declaration", "variable_declaration":
		// const Foo = () => ... / const Foo = function() { ... }
		jsArrowDecl(n, filePath, blobSHA, language, src, imports, parentClass, exported, out)
	case "ambient_declaration": // TS `declare module "x" {}` / `declare global {}` / `declare function f()`
		jsVisitAmbient(n, filePath, blobSHA, language, src, imports, parentClass, exported, out)
	case "expression_statement":
		// A non-exported top-level `namespace X {}` parses as an expression
		// statement wrapping internal_module.
		if inner := n.NamedChild(0); inner != nil && inner.Type() == "internal_module" {
			jsVisitChild(inner, filePath, blobSHA, language, src, imports, parentClass, exported, out)
			return
		}
		// app.listen = function listen() {} / exports.render = () => {} —
		// the assignment-style declarations CommonJS codebases are built on.
		jsAssignFunc(n, filePath, blobSHA, language, src, imports, parentClass, out)
		jsDefinePropertyCall(n, src, out)
	}
}

// jsAssignFunc extracts `obj.prop = function...` / `obj.prop = (...) => ...`
// assignments as function symbols named by the property. The receiver chain's
// last identifier becomes ParentName ("app.listen = ..." → parent "app"),
// except module-export forms (exports/module.exports/prototype chains keep
// the prototype's class name). Chained targets (`a.x = a.y = function(){}`)
// each name the value; CommonJS exports also bind classes, object literals
// and plain values (jsAssignTarget).
func jsAssignFunc(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	for i := 0; i < int(n.ChildCount()); i++ {
		assign := n.Child(i)
		if assign == nil || assign.Type() != "assignment_expression" {
			continue
		}
		var targets []*sitter.Node
		value := assign
		for value != nil && value.Type() == "assignment_expression" {
			if left := value.ChildByFieldName("left"); left != nil && left.Type() == "member_expression" {
				targets = append(targets, left)
			}
			value = value.ChildByFieldName("right")
		}
		if value == nil {
			continue
		}
		for _, left := range targets {
			jsAssignTarget(assign, left, value, filePath, blobSHA, language, src, imports, parentClass, out)
		}
	}
}

// jsAssignParent is the owner a `<obj>.<prop> = ...` assignment declares a
// member of: the receiver identifier, X for X.prototype.m, none for exports.
func jsAssignParent(left *sitter.Node, parentClass string, src []byte) string {
	parent := parentClass
	if obj := left.ChildByFieldName("object"); obj != nil && parent == "" {
		switch obj.Type() {
		case "identifier":
			if o := obj.Content(src); o != "exports" && o != "module" {
				parent = o
			}
		case "member_expression":
			// X.prototype.method = ... → parent X
			if inner := obj.ChildByFieldName("property"); inner != nil && inner.Content(src) == "prototype" {
				if base := obj.ChildByFieldName("object"); base != nil && base.Type() == "identifier" {
					parent = base.Content(src)
				}
			}
		}
	}
	return parent
}

func jsAssignTarget(assign, left, value *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	prop := left.ChildByFieldName("property")
	if prop == nil {
		return
	}
	name := prop.Content(src)
	parent := jsAssignParent(left, parentClass, src)
	raw := assign.Content(src)
	target := left.Content(src)
	moduleExports := target == "module.exports"
	exported := strings.HasPrefix(target, "exports.") || strings.HasPrefix(target, "module.exports.")
	switch value.Type() {
	case "arrow_function", "function", "function_expression":
		if moduleExports {
			// module.exports = function build() {} declares build; an
			// anonymous one keeps the historical name "exports".
			if fn := value.ChildByFieldName("name"); fn != nil {
				name = fn.Content(src)
			}
			exported = true
		}
		k := astkit.KindFunction
		if parent != "" {
			k = astkit.KindMethod
		}
		body := value.ChildByFieldName("body")
		*out = append(*out, astkit.Symbol{
			Kind:          k,
			Name:          name,
			QualifiedName: name,
			Signature:     internalast.FirstLineSig(assign, src, internalast.IsAttributeSection),
			Span:          internalast.NodeSpan(assign),
			Exported:      exported,
			Body:          raw,
			ParentName:    parent,
			CallSites:     jsCallSites(body, src),
		})
		if parent != "" && value.Type() != "arrow_function" {
			// app.init = function () { this.settings = {} } — express-style
			// prototype objects declare their state inside such methods.
			jsThisFields(body, parent, src, out)
		}
	case "class":
		if moduleExports {
			fn := value.ChildByFieldName("name")
			if fn == nil {
				return // anonymous `module.exports = class {}` has no name to index
			}
			name = fn.Content(src)
		}
		if moduleExports || exported {
			jsClassSym(value, name, filePath, blobSHA, language, src, imports, "", true, out)
		} else {
			jsClassSym(value, name, filePath, blobSHA, language, src, imports, parent, false, out)
		}
	case "object":
		if moduleExports {
			jsObjectMembers(value, "", true, true, 0, filePath, blobSHA, language, src, imports, out)
		} else if exported {
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindVariable, Name: name, QualifiedName: name,
				Signature: internalast.FirstLineSig(assign, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(assign),
				Exported: true, Body: raw, Modifiers: []string{"module-value"},
			})
			jsObjectMembers(value, name, false, false, 1, filePath, blobSHA, language, src, imports, out)
		}
	default:
		if exported && jsIsDeclaredValue(value, src) {
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindVariable, Name: name, QualifiedName: name,
				Signature: internalast.FirstLineSig(assign, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(assign),
				Exported: true, Body: raw, Modifiers: []string{"module-value"},
			})
		}
	}
}

// jsIsDeclaredValue reports values that declare something of their own, as
// opposed to aliases and re-exports (`exports.Router = Router`,
// `exports.json = parser.json`, `exports.x = require('x')`), which would only
// shadow the real declaration under a second symbol.
func jsIsDeclaredValue(v *sitter.Node, src []byte) bool {
	switch v.Type() {
	case "identifier", "member_expression", "subscript_expression", "undefined", "null", "this":
		return false
	case "call_expression", "await_expression":
		return !jsIsRequire(v, src)
	}
	return true
}

// jsObjectMembers indexes an object literal's function members as methods of
// parent (functions when parent is ""), as `const api = { get() {} }` always
// has. values also indexes non-function members (module.exports = { C: 5 }).
// At depth 0 a nested object with function members (Vue's `methods: {...}`)
// becomes a variable whose functions are indexed one level down.
func jsObjectMembers(obj *sitter.Node, parent string, exported, values bool, depth int, filePath, blobSHA, language string, src []byte, imports []string, out *[]astkit.Symbol) {
	for j := 0; j < int(obj.NamedChildCount()); j++ {
		member := obj.NamedChild(j)
		if member == nil {
			continue
		}
		if member.Type() == "method_definition" {
			if parent != "" {
				jsMethodDef(member, filePath, blobSHA, language, src, imports, parent, out)
			} else if sym := jsNamedSym(member, "name", filePath, blobSHA, language, src, imports, astkit.KindFunction, "", exported); sym != nil {
				*out = append(*out, *sym)
			}
			continue
		}
		if member.Type() != "pair" {
			continue
		}
		key, value := member.ChildByFieldName("key"), member.ChildByFieldName("value")
		if key == nil || value == nil {
			continue
		}
		memberName := strings.Trim(key.Content(src), `"'`)
		switch value.Type() {
		case "arrow_function", "function", "function_expression":
			k := astkit.KindMethod
			if parent == "" {
				k = astkit.KindFunction
			}
			*out = append(*out, astkit.Symbol{
				Kind: k, Name: memberName,
				QualifiedName: qualJoin(parent, memberName),
				Signature:     internalast.FirstLineSig(member, src, internalast.IsAttributeSection),
				Span:          internalast.NodeSpan(member), Body: member.Content(src),
				Exported:   parent == "" && exported,
				ParentName: qualLast(parent),
				CallSites:  jsCallSites(value.ChildByFieldName("body"), src),
			})
		case "object":
			if depth > 0 || !jsObjectHasFunctions(value) {
				continue
			}
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindVariable, Name: memberName, QualifiedName: qualJoin(parent, memberName),
				Signature: internalast.FirstLineSig(member, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(member),
				Body: member.Content(src), ParentName: qualLast(parent),
				Modifiers: []string{"member-value"},
			})
			jsObjectMembers(value, qualJoin(parent, memberName), false, false, depth+1, filePath, blobSHA, language, src, imports, out)
		default:
			if !values || !jsIsDeclaredValue(value, src) {
				continue
			}
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindVariable, Name: memberName, QualifiedName: qualJoin(parent, memberName),
				Signature: internalast.FirstLineSig(member, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(member),
				Exported: parent == "" && exported, Body: member.Content(src), ParentName: qualLast(parent),
				Modifiers: []string{"module-value"},
			})
		}
	}
}

func jsObjectHasFunctions(obj *sitter.Node) bool {
	for j := 0; j < int(obj.NamedChildCount()); j++ {
		member := obj.NamedChild(j)
		if member == nil {
			continue
		}
		if member.Type() == "method_definition" {
			return true
		}
		if member.Type() == "pair" {
			if v := member.ChildByFieldName("value"); v != nil {
				switch v.Type() {
				case "arrow_function", "function", "function_expression":
					return true
				}
			}
		}
	}
	return false
}

// jsDefinePropertyCall indexes accessor definitions made by call:
// Object.defineProperty(obj, 'name', { get() {} }) and helpers named
// define<Upper>... (express's defineGetter(req, 'protocol', function () {})),
// as methods of obj. Other (obj, 'string', fn) calls — fs.readFile(path,
// 'utf8', cb) — are not declarations and are left alone.
func jsDefinePropertyCall(n *sitter.Node, src []byte, out *[]astkit.Symbol) {
	call := n.NamedChild(0)
	if call == nil || call.Type() != "call_expression" {
		return
	}
	fn, args := call.ChildByFieldName("function"), call.ChildByFieldName("arguments")
	if fn == nil || args == nil || args.NamedChildCount() < 3 {
		return
	}
	callee := fn.Content(src)
	if i := strings.LastIndexByte(callee, '.'); i >= 0 {
		callee = callee[i+1:]
	}
	objArg, nameArg, valueArg := args.NamedChild(0), args.NamedChild(1), args.NamedChild(2)
	if nameArg == nil || nameArg.Type() != "string" || valueArg == nil {
		return
	}
	parent := ""
	switch objArg.Type() {
	case "identifier":
		parent = objArg.Content(src)
	case "member_expression":
		if p := objArg.ChildByFieldName("property"); p != nil && p.Content(src) == "prototype" {
			if base := objArg.ChildByFieldName("object"); base != nil && base.Type() == "identifier" {
				parent = base.Content(src)
			}
		}
	}
	if parent == "" {
		return
	}
	var accessor *sitter.Node // the function node whose body defines the member
	switch {
	case callee == "defineProperty":
		if valueArg.Type() != "object" {
			return
		}
		for j := 0; j < int(valueArg.NamedChildCount()) && accessor == nil; j++ {
			m := valueArg.NamedChild(j)
			if m == nil {
				continue
			}
			var key, v *sitter.Node
			if m.Type() == "method_definition" {
				key, v = m.ChildByFieldName("name"), m
			} else if m.Type() == "pair" {
				key, v = m.ChildByFieldName("key"), m.ChildByFieldName("value")
			}
			if key == nil || v == nil {
				continue
			}
			switch key.Content(src) {
			case "get", "set", "value":
			default:
				continue
			}
			switch v.Type() {
			case "method_definition", "arrow_function", "function", "function_expression":
				accessor = v
			}
		}
	case len(callee) > len("define") && strings.HasPrefix(callee, "define") && callee[len("define")] >= 'A' && callee[len("define")] <= 'Z':
		switch valueArg.Type() {
		case "arrow_function", "function", "function_expression":
			accessor = valueArg
		}
	}
	if accessor == nil {
		return
	}
	name := strings.Trim(nameArg.Content(src), "\"'`")
	raw := n.Content(src)
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindMethod, Name: name, QualifiedName: name, ParentName: parent,
		Signature: internalast.FirstLineSig(n, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(n), Body: raw,
		CallSites: jsCallSites(accessor.ChildByFieldName("body"), src),
	})
}

// jsThisFields indexes `this.x = ...` assignments in a constructor (or in a
// function assigned to <obj>.<fn>) as fields of owner. Nested non-arrow
// functions and classes rebind `this` and are skipped. Tagged "this-assigned"
// so jsDedupeThisFields can drop the ones already declared some other way.
func jsThisFields(body *sitter.Node, owner string, src []byte, out *[]astkit.Symbol) {
	if body == nil || owner == "" {
		return
	}
	var walk func(n *sitter.Node)
	walk = func(n *sitter.Node) {
		for i := 0; i < int(n.NamedChildCount()); i++ {
			c := n.NamedChild(i)
			if c == nil {
				continue
			}
			switch c.Type() {
			case "function_expression", "function", "function_declaration", "generator_function",
				"generator_function_declaration", "class", "class_declaration", "method_definition":
				continue
			case "assignment_expression":
				if left := c.ChildByFieldName("left"); left != nil && left.Type() == "member_expression" {
					obj, prop := left.ChildByFieldName("object"), left.ChildByFieldName("property")
					if obj != nil && obj.Type() == "this" && prop != nil &&
						(prop.Type() == "property_identifier" || prop.Type() == "private_property_identifier") {
						name := prop.Content(src)
						raw := c.Content(src)
						*out = append(*out, astkit.Symbol{
							Kind: astkit.KindField, Name: name, QualifiedName: qualJoin(owner, name),
							Signature: internalast.FirstLineSig(c, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(c),
							Body: raw, ParentName: qualLast(owner),
							Modifiers: []string{"member-value", "this-assigned"},
						})
					}
				}
			}
			walk(c)
		}
	}
	walk(body)
}

// jsDedupeThisFields keeps the first `this.x` assignment per owner and drops
// any whose owner already declares x (a class field, method, or accessor).
func jsDedupeThisFields(syms []astkit.Symbol) []astkit.Symbol {
	key := func(s astkit.Symbol) string {
		if s.QualifiedName == s.Name && s.ParentName != "" {
			return s.ParentName + "." + s.Name
		}
		return s.QualifiedName
	}
	declared := map[string]bool{}
	for _, s := range syms {
		if !jsHasModifier(s.Modifiers, "this-assigned") {
			declared[key(s)] = true
		}
	}
	seen := map[string]bool{}
	out := syms[:0]
	for _, s := range syms {
		if jsHasModifier(s.Modifiers, "this-assigned") {
			k := key(s)
			if declared[k] || seen[k] {
				continue
			}
			seen[k] = true
		}
		out = append(out, s)
	}
	return out
}

func jsHasModifier(mods []string, want string) bool {
	for _, m := range mods {
		if m == want {
			return true
		}
	}
	return false
}

// jsParamProperties indexes TS constructor parameter properties
// (`constructor(private readonly db: Db)`) as fields of the class.
func jsParamProperties(ctor *sitter.Node, parentClass string, src []byte, out *[]astkit.Symbol) {
	params := ctor.ChildByFieldName("parameters")
	if params == nil {
		return
	}
	for i := 0; i < int(params.NamedChildCount()); i++ {
		p := params.NamedChild(i)
		if p == nil || (p.Type() != "required_parameter" && p.Type() != "optional_parameter") {
			continue
		}
		mods := jsModifiers(p, src)
		isProperty := false
		for _, m := range mods {
			switch m {
			case "public", "private", "protected", "readonly", "override":
				isProperty = true
			}
		}
		pattern := p.ChildByFieldName("pattern")
		if !isProperty || pattern == nil || pattern.Type() != "identifier" {
			continue
		}
		name := pattern.Content(src)
		raw := p.Content(src)
		*out = append(*out, astkit.Symbol{
			Kind: astkit.KindField, Name: name, QualifiedName: qualJoin(parentClass, name),
			Signature: internalast.FirstLineSig(p, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(p), Body: raw,
			ParentName: qualLast(parentClass), Modifiers: append(mods, "member-value"),
			Annotations: jsDecorators(p, src),
		})
	}
}

// jsEnumMembers indexes TS enum members (`enum Mode { Fast, Slow = 2 }`) as
// constants of the enum, like Java/Swift/Kotlin enum constants.
func jsEnumMembers(n *sitter.Node, enumQual string, exported bool, src []byte, out *[]astkit.Symbol) {
	body := n.ChildByFieldName("body")
	if body == nil {
		return
	}
	for i := 0; i < int(body.NamedChildCount()); i++ {
		m := body.NamedChild(i)
		if m == nil {
			continue
		}
		nameNode := m
		if m.Type() == "enum_assignment" {
			nameNode = m.ChildByFieldName("name")
		}
		if nameNode == nil {
			continue
		}
		switch nameNode.Type() {
		case "property_identifier", "string":
		default:
			continue
		}
		name := strings.Trim(nameNode.Content(src), "\"'`")
		raw := m.Content(src)
		*out = append(*out, astkit.Symbol{
			Kind: astkit.KindConst, Name: name, QualifiedName: qualJoin(enumQual, name),
			Signature: internalast.FirstLineSig(m, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(m), Body: raw,
			Exported: exported, ParentName: qualLast(enumQual), Modifiers: []string{"member-value"},
		})
	}
}

// jsInterfaceMembers indexes an interface's property signatures as fields
// and its method signatures as methods (Options.timeout, Getter.get).
func jsInterfaceMembers(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, ifaceQual string, out *[]astkit.Symbol) {
	body := n.ChildByFieldName("body")
	if body == nil {
		return
	}
	for i := 0; i < int(body.NamedChildCount()); i++ {
		m := body.NamedChild(i)
		if m == nil {
			continue
		}
		switch m.Type() {
		case "method_signature":
			if sym := jsNamedSym(m, "name", filePath, blobSHA, language, src, imports, astkit.KindMethod, ifaceQual, false); sym != nil {
				// A signature is never a call target: calls through an
				// interface-typed receiver keep dispatching to implementations.
				sym.Annotations = append(sym.Annotations, "declaration")
				*out = append(*out, *sym)
			}
		case "property_signature":
			nameNode := m.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			name := strings.Trim(nameNode.Content(src), "\"'`")
			raw := m.Content(src)
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindField, Name: name, QualifiedName: qualJoin(ifaceQual, name),
				Signature: internalast.FirstLineSig(m, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(m), Body: raw,
				ParentName: qualLast(ifaceQual), Modifiers: append(jsModifiers(m, src), "member-value"),
				// Like method signatures, a function-typed property
				// (`onSave: (x) => void`) declares no body to call into.
				Annotations: []string{"declaration"},
			})
		}
	}
}

// jsVisitAmbient walks a TS ambient declaration: `declare module "x" {}`
// (members stay unqualified: they augment module x), `declare global {}`,
// `declare namespace N {}`, and body-less `declare function`/`declare const`.
// Function signatures are indexed only here — outside ambient context they
// are overload heads whose implementation is already the symbol.
func jsVisitAmbient(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, exported bool, out *[]astkit.Symbol) {
	for i := 0; i < int(n.NamedChildCount()); i++ {
		c := n.NamedChild(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "function_signature":
			if sym := jsNamedSym(c, "name", filePath, blobSHA, language, src, imports, astkit.KindFunction, parentClass, exported); sym != nil {
				sym.Annotations = append(sym.Annotations, "declaration") // body-less: not a call target
				*out = append(*out, *sym)
			}
		case "statement_block":
			jsVisitAmbient(c, filePath, blobSHA, language, src, imports, parentClass, false, out)
		case "module", "internal_module":
			nameNode, body := c.ChildByFieldName("name"), c.ChildByFieldName("body")
			if nameNode == nil {
				continue
			}
			if nameNode.Type() == "string" {
				if body != nil {
					jsVisitAmbient(body, filePath, blobSHA, language, src, imports, parentClass, false, out)
				}
				continue
			}
			sym := jsNamedSym(c, "name", filePath, blobSHA, language, src, imports, astkit.KindNamespace, parentClass, exported)
			*out = append(*out, *sym)
			if body != nil {
				jsVisitAmbient(body, filePath, blobSHA, language, src, imports, sym.QualifiedName, false, out)
			}
		case "export_statement":
			if d := c.ChildByFieldName("declaration"); d != nil && (d.Type() == "function_signature" || d.Type() == "lexical_declaration" || d.Type() == "variable_declaration") {
				jsVisitAmbient(c, filePath, blobSHA, language, src, imports, parentClass, true, out)
				continue
			}
			jsVisitChild(c, filePath, blobSHA, language, src, imports, parentClass, exported, out)
		case "lexical_declaration", "variable_declaration":
			jsArrowDecl(c, filePath, blobSHA, language, src, imports, parentClass, exported, out)
			for j := 0; j < int(c.NamedChildCount()); j++ {
				d := c.NamedChild(j)
				if d != nil && d.Type() == "variable_declarator" && d.ChildByFieldName("value") == nil {
					if nameNode := d.ChildByFieldName("name"); nameNode != nil {
						jsValueSym(d, nameNode, parentClass, exported, src, out)
					}
				}
			}
		default:
			jsVisitChild(c, filePath, blobSHA, language, src, imports, parentClass, exported, out)
		}
	}
}

func jsClassDecl(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, exported bool, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	jsClassSym(n, nameNode.Content(src), filePath, blobSHA, language, src, imports, parentClass, exported, out)
}

// jsClassSym indexes a class declaration or class expression under className
// (a class expression takes the name it is bound to: const Anon = class {}).
func jsClassSym(n *sitter.Node, className, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, exported bool, out *[]astkit.Symbol) {
	raw := n.Content(src)
	var decoratorCalls []astkit.CallSite
	for i := 0; i < int(n.NamedChildCount()); i++ {
		child := n.NamedChild(i)
		if child != nil && child.Type() == "decorator" {
			decoratorCalls = append(decoratorCalls, jsCallSites(child, src)...)
		}
	}
	*out = append(*out, astkit.Symbol{
		Kind:           astkit.KindClass,
		Name:           className,
		QualifiedName:  qualJoin(parentClass, className),
		Signature:      internalast.SignatureBeforeBody(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       exported,
		Body:           raw,
		ParentName:     qualLast(parentClass),
		Modifiers:      jsModifiers(n, src),
		TypeParameters: jsTypeParameters(n, src),
		Annotations:    jsDecorators(n, src),
		CallSites:      decoratorCalls,
	})
	// Visit class body for methods. Methods are never directly exported.
	body := n.ChildByFieldName("body")
	if body != nil {
		jsVisit(body, filePath, blobSHA, language, src, imports, qualJoin(parentClass, className), false, out)
	}
}

func jsMethodDef(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	kind := astkit.KindMethod
	if name == "constructor" {
		kind = astkit.KindConstructor
	}
	body := n.ChildByFieldName("body")
	*out = append(*out, astkit.Symbol{
		Kind:           kind,
		Name:           name,
		QualifiedName:  qualJoin(parentClass, name),
		Signature:      funcSig(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       false, // methods are accessed via their class, not exported directly
		Body:           raw,
		ParentName:     qualLast(parentClass),
		Modifiers:      jsModifiers(n, src),
		TypeParameters: jsTypeParameters(n, src),
		Annotations:    jsDecorators(n, src),
		CallSites:      jsCallSites(body, src),
	})
	if kind == astkit.KindConstructor && parentClass != "" {
		jsParamProperties(n, parentClass, src, out)
		jsThisFields(body, parentClass, src, out)
	}
}

// jsFieldDef emits a Field symbol for a TypeScript/JS class field.
func jsFieldDef(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		nameNode = n.ChildByFieldName("property")
	}
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	var callSites []astkit.CallSite
	if value := n.ChildByFieldName("value"); value != nil {
		switch value.Type() {
		case "arrow_function", "function", "function_expression":
			callSites = jsCallSites(value.ChildByFieldName("body"), src)
		}
	}
	*out = append(*out, astkit.Symbol{
		Kind:          astkit.KindField,
		Name:          name,
		QualifiedName: qualJoin(parentClass, name),
		Signature:     internalast.FirstLineSig(n, src, internalast.IsAttributeSection),
		Span:          internalast.NodeSpan(n),
		Exported:      false,
		Body:          raw,
		ParentName:    qualLast(parentClass),
		Modifiers:     jsModifiers(n, src),
		Annotations:   jsDecorators(n, src),
		CallSites:     callSites,
	})
}

func jsNamedSym(n *sitter.Node, field, filePath, blobSHA, language string, src []byte, imports []string, kind astkit.SymbolKind, parentClass string, exported bool) *astkit.Symbol {
	nameNode := n.ChildByFieldName(field)
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	k := kind
	if parentClass != "" && kind == astkit.KindFunction {
		k = astkit.KindMethod
	}
	body := n.ChildByFieldName("body")
	var callSites []astkit.CallSite
	if k == astkit.KindFunction || k == astkit.KindMethod {
		callSites = jsCallSites(body, src)
	}
	return &astkit.Symbol{
		Kind:           k,
		Name:           name,
		QualifiedName:  qualJoin(parentClass, name),
		Signature:      funcSig(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       exported,
		Body:           raw,
		ParentName:     qualLast(parentClass),
		Modifiers:      jsModifiers(n, src),
		TypeParameters: jsTypeParameters(n, src),
		Annotations:    jsDecorators(n, src),
		CallSites:      callSites,
	}
}

// jsUnwrapExport unwraps an export_statement and visits its children with
// exported=true, so that `export function login()` correctly sets Exports=true.
func jsUnwrapExport(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	decl := n.ChildByFieldName("declaration")
	if decl != nil {
		jsVisitChild(decl, filePath, blobSHA, language, src, imports, parentClass, true, out)
		return
	}
	// export default { data() {}, methods: {...} } — a Vue-style component
	// object; its functions are the module's declarations.
	if v := n.ChildByFieldName("value"); v != nil && v.Type() == "object" {
		jsObjectMembers(v, parentClass, true, false, 0, filePath, blobSHA, language, src, imports, out)
		return
	}
	// export default <expr> — iterate direct children for known declaration types
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "function_declaration", "class_declaration",
			"abstract_class_declaration",
			"interface_declaration", "type_alias_declaration",
			"lexical_declaration", "variable_declaration",
			"enum_declaration", "generator_function_declaration":
			jsVisitChild(c, filePath, blobSHA, language, src, imports, parentClass, true, out)
		}
	}
}

func jsArrowDecl(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string, exported bool, out *[]astkit.Symbol) {
	for i := 0; i < int(n.ChildCount()); i++ {
		decl := n.Child(i)
		if decl == nil || decl.Type() != "variable_declarator" {
			continue
		}
		nameNode := decl.ChildByFieldName("name")
		valueNode := decl.ChildByFieldName("value")
		if nameNode == nil || valueNode == nil {
			continue
		}
		switch valueNode.Type() {
		case "arrow_function", "function", "function_expression":
			name := nameNode.Content(src)
			raw := decl.Content(src)
			k := astkit.KindFunction
			if parentClass != "" {
				k = astkit.KindMethod
			}
			body := valueNode.ChildByFieldName("body")
			*out = append(*out, astkit.Symbol{
				Kind:           k,
				Name:           name,
				QualifiedName:  qualJoin(parentClass, name),
				Signature:      internalast.FirstLineSig(decl, src, internalast.IsAttributeSection),
				Span:           internalast.NodeSpan(decl),
				Exported:       exported,
				Body:           raw,
				ParentName:     qualLast(parentClass),
				TypeParameters: jsTypeParameters(valueNode, src),
				CallSites:      jsCallSites(body, src),
			})
		case "call_expression", "await_expression":
			if jsIsRequire(valueNode, src) {
				continue // an import, not a module value
			}
			jsValueSym(decl, nameNode, parentClass, exported, src, out)
		default:
			jsValueSym(decl, nameNode, parentClass, exported, src, out)
		case "class":
			jsClassSym(valueNode, nameNode.Content(src), filePath, blobSHA, language, src, imports, parentClass, exported, out)
		case "object":
			objectName := nameNode.Content(src)
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindVariable, Name: objectName,
				QualifiedName: qualJoin(parentClass, objectName),
				Signature:     internalast.FirstLineSig(decl, src, internalast.IsAttributeSection),
				Span:          internalast.NodeSpan(decl), Exported: exported,
				Body: decl.Content(src), ParentName: qualLast(parentClass),
			})
			jsObjectMembers(valueNode, qualJoin(parentClass, objectName), false, false, 1, filePath, blobSHA, language, src, imports, out)
		}
	}
}

// jsValueSym indexes a module- or namespace-scope `const/let/var NAME = value`
// whose value is not a function or object literal. JS/TS/TSX indexed none of
// these (`export const LIMIT = 10` was unfindable; declaration-coverage test,
// 2026-09-26). Destructuring patterns bind several names and are skipped.
func jsValueSym(decl, nameNode *sitter.Node, parentClass string, exported bool, src []byte, out *[]astkit.Symbol) {
	if nameNode.Type() != "identifier" {
		return
	}
	name := nameNode.Content(src)
	raw := decl.Content(src)
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindVariable, Name: name, QualifiedName: qualJoin(parentClass, name),
		Signature: internalast.FirstLineSig(decl, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(decl),
		Exported: exported, Body: raw, ParentName: qualLast(parentClass),
		// Lets graph builders tell these apart from the object-literal
		// variables indexed before 2026-09-26.
		Modifiers: []string{"module-value"},
	})
}

// jsIsRequire reports `require("x")` and `await import("x")` values.
func jsIsRequire(v *sitter.Node, src []byte) bool {
	if v.Type() == "await_expression" && v.NamedChildCount() > 0 {
		v = v.NamedChild(0)
	}
	if v == nil || v.Type() != "call_expression" {
		return false
	}
	fn := v.ChildByFieldName("function")
	return fn != nil && (fn.Content(src) == "require" || fn.Type() == "import")
}

// ─── Python ──────────────────────────────────────────────────────────────────

func extractPythonNodes(root *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	pythonVisit(root, filePath, blobSHA, src, imports, "", "", false, &out)
	out = append(out, pythonModuleAssignments(root, src, out)...)
	if top := pythonTopLevelSymbol(root, src); top != nil {
		out = append(out, *top)
	}
	return out
}

func pythonVisit(node *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass, qualifier string, inFunction bool, out *[]astkit.Symbol) {
	for i := 0; i < int(node.ChildCount()); i++ {
		n := node.Child(i)
		if n == nil {
			continue
		}
		pythonVisitDefinition(n, filePath, blobSHA, src, imports, parentClass, qualifier, inFunction, nil, out)
	}
}

func pythonVisitDefinition(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass, qualifier string, inFunction bool, decorators []string, out *[]astkit.Symbol) {
	switch n.Type() {
	case "function_definition":
		nameNode := n.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		name := nameNode.Content(src)
		kind := astkit.KindFunction
		if parentClass != "" && !inFunction {
			kind = astkit.KindMethod
			if name == "__init__" {
				kind = astkit.KindConstructor
			}
		}
		raw := n.Content(src)
		body := n.ChildByFieldName("body")
		qualified := qualJoin(qualifier, name)
		*out = append(*out, astkit.Symbol{
			Kind:          kind,
			Name:          name,
			QualifiedName: qualified,
			Signature:     pythonDefSig(n, src),
			Span:          internalast.NodeSpan(n),
			Exported:      !strings.HasPrefix(name, "_"),
			Body:          raw,
			ParentName:    qualLast(qualifier),
			Modifiers:     pythonModifiers(name),
			Annotations:   decorators,
			CallSites:     pythonCallSites(body, src),
			AttrSites:     pythonAttrSites(body, src),
		})
		pythonVisit(body, filePath, blobSHA, src, imports, parentClass, qualified, true, out)
	case "class_definition":
		nameNode := n.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		className := nameNode.Content(src)
		raw := n.Content(src)
		sig := internalast.SignatureBeforeBody(n, src)
		kind := astkit.KindClass
		if open, close := strings.IndexByte(sig, '('), strings.LastIndexByte(sig, ')'); open >= 0 && close > open {
			for _, base := range strings.Split(sig[open+1:close], ",") {
				base = strings.TrimSpace(base)
				if i := strings.IndexByte(base, '['); i >= 0 {
					base = base[:i]
				}
				if i := strings.LastIndexByte(base, '.'); i >= 0 {
					base = base[i+1:]
				}
				if strings.TrimSpace(base) == "Protocol" {
					kind = astkit.KindInterface
					break
				}
			}
		}
		*out = append(*out, astkit.Symbol{
			Kind:          kind,
			Name:          className,
			QualifiedName: qualJoin(qualifier, className),
			Signature:     sig,
			Span:          internalast.NodeSpan(n),
			Exported:      !strings.HasPrefix(className, "_"),
			Body:          raw,
			ParentName:    qualLast(qualifier),
			Modifiers:     pythonModifiers(className),
			Annotations:   decorators,
			// The class body runs once, when the class is created: its own
			// statements and its methods' decorators are calls the class
			// makes (a dynamic trace attributes `@setupmethod` on a method
			// to the class). Method bodies stay with their methods.
			CallSites: pythonCallSites(n.ChildByFieldName("body"), src),
		})
		body := n.ChildByFieldName("body")
		if body != nil {
			classQualified := qualJoin(qualifier, className)
			start := len(*out)
			pythonVisit(body, filePath, blobSHA, src, imports, classQualified, classQualified, false, out)
			*out = append(*out, pythonInstanceAttributes(body, classQualified, src, (*out)[start:])...)
		}
	case "decorated_definition":
		decos := pythonDecorators(n, src)
		for j := 0; j < int(n.ChildCount()); j++ {
			inner := n.Child(j)
			if inner != nil && (inner.Type() == "function_definition" || inner.Type() == "class_definition") {
				pythonVisitDefinition(inner, filePath, blobSHA, src, imports, parentClass, qualifier, inFunction, decos, out)
				return
			}
		}
	case "if_statement", "try_statement", "with_statement",
		"while_statement", "for_statement", "match_statement":
		// Conditionally-defined symbols still exist: a class under
		// `if TYPE_CHECKING:` (Flask's LocalProxy stub classes), a
		// def in a try/except import fallback, or a platform-specific
		// class in an `if sys.platform ...` branch. Recurse into every
		// nested block so these are indexed rather than silently dropped.
		pythonVisitBlocks(n, filePath, blobSHA, src, imports, parentClass, qualifier, inFunction, out)
	case "expression_statement":
		if inFunction {
			return // function locals are not declarations in the repository graph
		}
		// Module scope: annotated assignment ("g: _AppCtxGlobalsProxy = ...")
		// becomes a KindVariable — module globals are otherwise invisible,
		// blocking call resolution through proxy globals (Flask's `g`).
		//
		// Class body: EVERY attribute becomes a KindField (measured
		// 2026-08-30: Python classes previously indexed ZERO attributes of
		// any shape — plain `x = 5`, annotated `x: int = 5`, bare
		// `x: int` dataclass/pydantic fields, SQLAlchemy
		// `x: Mapped[str] = mapped_column(...)` — making field-level
		// change-impact impossible for Python and leaving the Jinja
		// template-binding edges with no field targets). The earlier
		// rationale ("grove's class-attr inference recovers the types")
		// conflated type inference with symbol existence: inference feeds
		// call RESOLUTION, but a symbol that is never indexed cannot be
		// queried, searched, or bound to. Function-local annotations remain
		// unindexed — pythonVisit only descends class bodies, not function
		// bodies, so locals never reach here.
		for j := 0; j < int(n.ChildCount()); j++ {
			a := n.Child(j)
			if a == nil || a.Type() != "assignment" {
				continue
			}
			left := a.ChildByFieldName("left")
			typeNode := a.ChildByFieldName("type")
			if left == nil || left.Type() != "identifier" {
				continue
			}
			if parentClass == "" && typeNode == nil {
				// Module scope keeps its original contract: only ANNOTATED
				// globals are indexed (a plain `x = 5` at module scope is
				// config/constant noise at scale).
				continue
			}
			name := left.Content(src)
			raw := n.Content(src)
			sig := name
			if typeNode != nil {
				sig = name + ": " + typeNode.Content(src)
			} else if right := a.ChildByFieldName("right"); right != nil {
				sig = internalast.FirstLineSig(n, src, internalast.IsAttributeSection)
			}
			kind := astkit.KindVariable
			qn := name
			if parentClass != "" {
				kind = astkit.KindField
				qn = qualJoin(parentClass, name)
			}
			*out = append(*out, astkit.Symbol{
				Kind:          kind,
				Name:          name,
				QualifiedName: qn,
				Signature:     sig,
				Span:          internalast.NodeSpan(n),
				Exported:      !strings.HasPrefix(name, "_"),
				Body:          raw,
				ParentName:    qualLast(parentClass),
				Modifiers:     pythonModifiers(name),
			})
		}
	}
}

// pythonVisitBlocks recurses through the block/clause children of a compound
// statement (if/for/while/try/with/match), running pythonVisitDefinition on
// each contained statement so conditionally-defined classes, functions, and
// module-level annotated variables are still indexed. Condition and iterable
// expressions are skipped — only block-bearing children are descended.
// pythonDefSig is a def's header: its first line, or, when the parameter
// list wraps (`def build(\n    size,\n) -> Gadget:`), the whole header up to
// the colon, whitespace collapsed. Comments are cut either way.
func pythonDefSig(n *sitter.Node, src []byte) string {
	var colon *sitter.Node
	for i := int(n.ChildCount()) - 1; i >= 0; i-- {
		if c := n.Child(i); c != nil && c.Type() == ":" {
			colon = c
			break
		}
	}
	if colon == nil || colon.StartPoint().Row == n.StartPoint().Row {
		return internalast.FirstLineSig(n, src, nil)
	}
	return strings.Join(strings.Fields(internalast.HeaderText(n, src, n.StartByte(), colon.EndByte(), nil)), " ")
}

func pythonVisitBlocks(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass, qualifier string, inFunction bool, out *[]astkit.Symbol) {
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c == nil {
			continue
		}
		switch {
		case c.Type() == "block":
			for j := 0; j < int(c.ChildCount()); j++ {
				if inner := c.Child(j); inner != nil {
					pythonVisitDefinition(inner, filePath, blobSHA, src, imports, parentClass, qualifier, inFunction, nil, out)
				}
			}
		case strings.HasSuffix(c.Type(), "_clause"):
			// elif/else/except/finally/case clauses each wrap a block.
			pythonVisitBlocks(c, filePath, blobSHA, src, imports, parentClass, qualifier, inFunction, out)
		}
	}
}

// pythonModuleAssignments indexes plain module-level assignments
// (`MAX_RETRIES = 3`, `Alias = dict[str, int]`, `a, b = 1, 2`,
// `_default_text_stdout = _make_cached_stream_func(...)`), including those
// under module-level if/try/with/for/while/match blocks, as KindVariable; a
// name bound to a lambda is a KindFunction. Only annotated globals were indexed
// before, on the theory that plain `x = 5` is config noise at scale — but an
// agent looking up a click module global got nothing (2026-09-26).
//
// It runs after the definition walk and appends, so it never shifts the ID of
// an existing symbol. The first binding of a name wins; a name also defined by
// a module-level def/class/annotated assignment keeps that symbol alone
// (`f = wraps(f)` rebinding is not a second declaration), and a name bound by
// an import (`except ImportError: json = None`) is not a declaration here.
// The symbols carry the "module-value" modifier: they add no uses-type edges.
func pythonModuleAssignments(root *sitter.Node, src []byte, existing []astkit.Symbol) []astkit.Symbol {
	taken := map[string]bool{}
	for _, s := range existing {
		if s.ParentName == "" {
			taken[s.QualifiedName] = true
		}
	}
	for name := range pythonImportBindings(root, src) {
		taken[name] = true
	}
	var out []astkit.Symbol
	var visit func(*sitter.Node)
	visit = func(block *sitter.Node) {
		for i := 0; i < int(block.ChildCount()); i++ {
			n := block.Child(i)
			if n == nil {
				continue
			}
			switch n.Type() {
			case "if_statement", "try_statement", "with_statement",
				"while_statement", "for_statement", "match_statement":
				pythonEachBlock(n, visit)
			case "expression_statement":
				for j := 0; j < int(n.ChildCount()); j++ {
					a := n.Child(j)
					if a == nil || a.Type() != "assignment" || a.ChildByFieldName("type") != nil {
						continue
					}
					for _, bound := range pythonAssignedNames(a) {
						if bound.name.Type() != "identifier" {
							continue
						}
						name := bound.name.Content(src)
						if taken[name] {
							continue
						}
						taken[name] = true
						kind := astkit.KindVariable
						if bound.value != nil && bound.value.Type() == "lambda" {
							kind = astkit.KindFunction
						}
						raw := n.Content(src)
						out = append(out, astkit.Symbol{
							Kind:          kind,
							Name:          name,
							QualifiedName: name,
							Signature:     internalast.FirstLineSig(n, src, internalast.IsAttributeSection),
							Span:          internalast.NodeSpan(n),
							Exported:      !strings.HasPrefix(name, "_"),
							Body:          raw,
							Modifiers:     append(pythonModifiers(name), "module-value"),
						})
					}
				}
			}
		}
	}
	visit(root)
	return out
}

// pythonEachBlock calls fn on every block of a compound statement, including
// the blocks of its elif/else/except/finally/case clauses.
func pythonEachBlock(n *sitter.Node, fn func(*sitter.Node)) {
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c == nil {
			continue
		}
		switch {
		case c.Type() == "block":
			fn(c)
		case strings.HasSuffix(c.Type(), "_clause"):
			pythonEachBlock(c, fn)
		}
	}
}

type pythonBinding struct {
	name  *sitter.Node // identifier, or attribute for self.x targets
	value *sitter.Node // the right-hand side when the target is a lone name
}

// pythonAssignedNames returns the targets an assignment binds: `a = 1`,
// `a, b = 1, 2`, `[a, b] = ...`, and each link of `a = b = 1`. Subscript and
// starred targets bind no new name and are skipped; attribute targets are
// returned as attribute nodes for the caller to filter.
func pythonAssignedNames(a *sitter.Node) []pythonBinding {
	var out []pythonBinding
	for a != nil && a.Type() == "assignment" {
		left, right := a.ChildByFieldName("left"), a.ChildByFieldName("right")
		if left == nil {
			break
		}
		switch left.Type() {
		case "identifier", "attribute":
			value := right
			if value != nil && value.Type() == "assignment" {
				value = nil
			}
			out = append(out, pythonBinding{name: left, value: value})
		case "pattern_list", "tuple_pattern", "list_pattern":
			for k := 0; k < int(left.NamedChildCount()); k++ {
				if el := left.NamedChild(k); el != nil && (el.Type() == "identifier" || el.Type() == "attribute") {
					out = append(out, pythonBinding{name: el})
				}
			}
		}
		a = right
	}
	return out
}

// pythonImportBindings returns the module-scope names bound by import
// statements, including imports nested in module-level try/if blocks.
func pythonImportBindings(root *sitter.Node, src []byte) map[string]bool {
	out := map[string]bool{}
	var visit func(*sitter.Node)
	visit = func(block *sitter.Node) {
		for i := 0; i < int(block.ChildCount()); i++ {
			n := block.Child(i)
			if n == nil {
				continue
			}
			switch n.Type() {
			case "if_statement", "try_statement", "with_statement",
				"while_statement", "for_statement", "match_statement":
				pythonEachBlock(n, visit)
			case "import_statement", "import_from_statement":
				for j := 0; j < int(n.ChildCount()); j++ {
					if n.FieldNameForChild(j) != "name" {
						continue
					}
					c := n.Child(j)
					if c == nil {
						continue
					}
					if c.Type() == "aliased_import" {
						if alias := c.ChildByFieldName("alias"); alias != nil {
							out[alias.Content(src)] = true
						}
						continue
					}
					// `import os.path` binds os; `from m import a` binds a.
					name := c.Content(src)
					if n.Type() == "import_statement" {
						name, _, _ = strings.Cut(name, ".")
					}
					out[strings.TrimSpace(name)] = true
				}
			}
		}
	}
	visit(root)
	return out
}

// pythonInstanceAttributes indexes the instance attributes a class's
// __init__ assigns through its receiver (`self.db = db`, `self.a, self.b =
// ...`, `self.x: int = 0`, including under if/try/with blocks) as KindField
// parented to the class. Only __init__ is read: it is where Python classes
// declare their instance state, and other methods' assignments are mostly
// updates of it. The first assignment wins, and a name the class body already
// declares (a class attribute, dataclass field or method) keeps that symbol.
// Nested defs, lambdas and classes are not descended: their `self` is not
// this instance. The fields carry the "instance-attr" modifier and add no
// uses-type edges.
func pythonInstanceAttributes(classBody *sitter.Node, classQualified string, src []byte, members []astkit.Symbol) []astkit.Symbol {
	var init *sitter.Node
	for i := 0; i < int(classBody.ChildCount()) && init == nil; i++ {
		c := classBody.Child(i)
		if c != nil && c.Type() == "decorated_definition" {
			c = c.ChildByFieldName("definition")
		}
		if c == nil || c.Type() != "function_definition" {
			continue
		}
		if nm := c.ChildByFieldName("name"); nm != nil && nm.Content(src) == "__init__" {
			init = c
		}
	}
	if init == nil {
		return nil
	}
	params := init.ChildByFieldName("parameters")
	body := init.ChildByFieldName("body")
	if params == nil || body == nil || params.NamedChildCount() == 0 {
		return nil
	}
	self := params.NamedChild(0)
	if self == nil || self.Type() != "identifier" {
		return nil
	}
	receiver := self.Content(src)
	taken := map[string]bool{}
	for _, m := range members {
		taken[m.QualifiedName] = true
	}
	parent := qualLast(classQualified)
	var out []astkit.Symbol
	var visit func(*sitter.Node)
	visit = func(block *sitter.Node) {
		for i := 0; i < int(block.ChildCount()); i++ {
			n := block.Child(i)
			if n == nil {
				continue
			}
			switch n.Type() {
			case "if_statement", "try_statement", "with_statement",
				"while_statement", "for_statement", "match_statement":
				pythonEachBlock(n, visit)
			case "expression_statement":
				for j := 0; j < int(n.ChildCount()); j++ {
					a := n.Child(j)
					if a == nil || a.Type() != "assignment" {
						continue
					}
					for _, bound := range pythonAssignedNames(a) {
						target := bound.name
						if target.Type() != "attribute" {
							continue
						}
						obj, attr := target.ChildByFieldName("object"), target.ChildByFieldName("attribute")
						if obj == nil || attr == nil || obj.Type() != "identifier" || obj.Content(src) != receiver {
							continue
						}
						name := attr.Content(src)
						qn := qualJoin(classQualified, name)
						if taken[qn] {
							continue
						}
						taken[qn] = true
						raw := n.Content(src)
						sig := name
						if typeNode := a.ChildByFieldName("type"); typeNode != nil && target == a.ChildByFieldName("left") {
							sig = name + ": " + typeNode.Content(src)
						}
						out = append(out, astkit.Symbol{
							Kind:          astkit.KindField,
							Name:          name,
							QualifiedName: qn,
							Signature:     sig,
							Span:          internalast.NodeSpan(n),
							Exported:      !strings.HasPrefix(name, "_"),
							Body:          raw,
							ParentName:    parent,
							Modifiers:     append(pythonModifiers(name), "instance-attr"),
						})
					}
				}
			}
		}
	}
	visit(body)
	return out
}

func pythonTopLevelSymbol(root *sitter.Node, src []byte) *astkit.Symbol {
	calls := pythonCallSites(root, src)
	attrs := pythonAttrSites(root, src)
	if len(calls) == 0 && len(attrs) == 0 {
		return nil
	}
	masked := append([]byte(nil), src...)
	var maskDefinitions func(*sitter.Node)
	maskDefinitions = func(n *sitter.Node) {
		if n == nil {
			return
		}
		if n != root && pythonNestedScope(n.Type()) {
			start, end := int(n.StartByte()), int(n.EndByte())
			if start < 0 {
				start = 0
			}
			if end > len(masked) {
				end = len(masked)
			}
			for i := start; i < end; i++ {
				if masked[i] != '\n' && masked[i] != '\r' {
					masked[i] = ' '
				}
			}
			return
		}
		for i := 0; i < int(n.ChildCount()); i++ {
			maskDefinitions(n.Child(i))
		}
	}
	maskDefinitions(root)
	body := string(masked)
	return &astkit.Symbol{
		Kind: astkit.KindFunction, Name: "<top-level>", QualifiedName: "<top-level>",
		Signature: "<top-level>", Span: astkit.LineRange{Start: 1, End: strings.Count(body, "\n") + 1},
		Body: body, CallSites: calls, AttrSites: attrs,
	}
}

// ─── Java ─────────────────────────────────────────────────────────────────────

// qualJoin builds a dotted qualified path ("Outer.Inner" from "Outer" + "Inner");
// an empty prefix yields the bare name. qualLast returns the innermost segment
// of a dotted path ("Outer.Inner" → "Inner"), used as ParentName so grove's
// ParentSymbol matching (which keys on the immediate parent's simple name)
// keeps working while QualifiedName carries the full path — the two together
// disambiguate 2+level nested types that share (immediate-parent, own-name).
func qualJoin(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "." + name
}

func qualLast(path string) string {
	if i := strings.LastIndexByte(path, '.'); i >= 0 {
		return path[i+1:]
	}
	return path
}

func extractJavaNodes(root *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	javaVisit(root, filePath, blobSHA, src, imports, "", &out)
	javaReattachOrphans(out)
	return out
}

// javaReattachOrphans gives a member with no enclosing type the innermost
// type whose span contains it. Java has no top-level methods or fields: a
// parentless one comes from error recovery splitting a class body around a
// broken statement mid-edit (15 BeanDeserializer methods lost their class
// after an unterminated char literal, 2026-10-14).
func javaReattachOrphans(out []astkit.Symbol) {
	for i := range out {
		m := &out[i]
		if m.ParentName != "" || (m.Kind != astkit.KindMethod && m.Kind != astkit.KindConstructor && m.Kind != astkit.KindField) {
			continue
		}
		best := -1
		for j := range out {
			t := out[j]
			switch t.Kind {
			case astkit.KindClass, astkit.KindInterface, astkit.KindEnum:
			default:
				continue
			}
			if t.Span.Start > m.Span.Start || t.Span.End < m.Span.End {
				continue
			}
			if best < 0 || t.Span.End-t.Span.Start < out[best].Span.End-out[best].Span.Start {
				best = j
			}
		}
		if best < 0 {
			continue
		}
		owner := out[best]
		m.ParentName = owner.Name
		m.QualifiedName = owner.QualifiedName + "." + m.Name
	}
}

func javaVisit(node *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	for i := 0; i < int(node.ChildCount()); i++ {
		n := node.Child(i)
		if n == nil {
			continue
		}
		switch n.Type() {
		case "class_declaration", "record_declaration":
			javaTypeDecl(n, astkit.KindClass, filePath, blobSHA, src, imports, parentClass, out)
		case "interface_declaration":
			javaTypeDecl(n, astkit.KindInterface, filePath, blobSHA, src, imports, parentClass, out)
		case "enum_declaration":
			javaTypeDecl(n, astkit.KindEnum, filePath, blobSHA, src, imports, parentClass, out)
		case "annotation_type_declaration":
			javaTypeDecl(n, astkit.KindAnnotation, filePath, blobSHA, src, imports, parentClass, out)
		case "method_declaration":
			if parentClass == "" {
				continue
			}
			if name := n.ChildByFieldName("name"); name == nil || javaReservedWord[name.Content(src)] {
				continue // recovered from statements, not a declaration
			}
			javaMethodDecl(n, astkit.KindMethod, filePath, blobSHA, src, imports, parentClass, out)
		case "constructor_declaration":
			if parentClass == "" {
				continue
			}
			// A constructor is named after its class. Error recovery reads
			// `if (x) {` after an unterminated literal as a constructor
			// named "if" (jackson BeanDeserializer edit, 2026-10-14).
			if name := n.ChildByFieldName("name"); name == nil || name.Content(src) != parentClass[strings.LastIndexByte(parentClass, '.')+1:] {
				continue
			}
			javaMethodDecl(n, astkit.KindConstructor, filePath, blobSHA, src, imports, parentClass, out)
		case "compact_constructor_declaration":
			if parentClass == "" {
				continue
			}
			javaMethodDecl(n, astkit.KindConstructor, filePath, blobSHA, src, imports, parentClass, out)
		case "field_declaration", "constant_declaration":
			// constant_declaration: an interface or @interface constant
			// (`double PI_APPROX = 3.14;`), implicitly public static final.
			if parentClass == "" {
				continue
			}
			javaFieldDecl(n, filePath, blobSHA, src, imports, parentClass, out)
		case "annotation_type_element_declaration":
			// `String value();` / `int level() default 1;` in an @interface:
			// an element is read as a method (`audited.value()`).
			if parentClass == "" {
				continue
			}
			javaMethodDecl(n, astkit.KindMethod, filePath, blobSHA, src, imports, parentClass, out)
		case "enum_body_declarations":
			javaVisit(n, filePath, blobSHA, src, imports, parentClass, out)
		case "static_initializer", "block":
			// `static { ... }` and instance initializer blocks: anonymous
			// classes and lambdas declared inside them belong to the class.
			if parentClass != "" {
				javaNestedExecutables(n, filePath, blobSHA, src, imports, parentClass, out)
			}
		case "enum_constant":
			if parentClass == "" {
				continue
			}
			javaEnumConstantDecl(n, src, parentClass, out)
			// `TWEETS(new TypeToken<List<Tweet>>() {})`: anonymous classes
			// and lambdas passed as constructor arguments are declarations of
			// the enum (gson ParseBenchmark, 2026-10-12).
			if args := n.ChildByFieldName("arguments"); args != nil {
				javaNestedExecutables(args, filePath, blobSHA, src, imports, parentClass, out)
			}
			if body := n.ChildByFieldName("body"); body != nil {
				javaVisit(body, filePath, blobSHA, src, imports, parentClass, out)
			}
		}
	}
}

func javaTypeDecl(n *sitter.Node, kind astkit.SymbolKind, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	className := nameNode.Content(src)
	raw := n.Content(src)
	// Full header (not FirstLine): Java wraps extends/implements clauses onto
	// continuation lines, and a leading annotation is not a signature.
	sig := internalast.SignatureBeforeBody(n, src)
	modifiers := javaModifiers(n, src)
	// Exported comes from the modifiers node's `public` keyword, never
	// from text: `void publication()` and `String mode = "public"` are
	// package-private.
	exports := internalast.HasModifier(modifiers, "public")
	*out = append(*out, astkit.Symbol{
		Kind:           kind,
		Name:           className,
		QualifiedName:  qualJoin(parentClass, className),
		Signature:      sig,
		Span:           internalast.NodeSpan(n),
		Exported:       exports,
		Body:           raw,
		ParentName:     qualLast(parentClass),
		Modifiers:      modifiers,
		TypeParameters: javaTypeParameters(n, src),
		Annotations:    javaAnnotations(n, src),
	})
	body := n.ChildByFieldName("body")
	if n.Type() == "record_declaration" {
		javaRecordComponents(n, src, qualJoin(parentClass, className), out)
	}
	if body != nil {
		before := len(*out)
		javaVisit(body, filePath, blobSHA, src, imports, qualJoin(parentClass, className), out)
		synthesizeLombokAccessors(className, javaAnnotations(n, src), javaPrimitiveBooleanFields(body, src), before, out)
	}
}

// javaPrimitiveBooleanFields returns the names of the fields declared in
// class body whose type node is the primitive `boolean`.
func javaPrimitiveBooleanFields(body *sitter.Node, src []byte) map[string]bool {
	var out map[string]bool
	for i := 0; i < int(body.NamedChildCount()); i++ {
		fd := body.NamedChild(i)
		if fd == nil || fd.Type() != "field_declaration" {
			continue
		}
		if t := fd.ChildByFieldName("type"); t == nil || t.Type() != "boolean_type" {
			continue
		}
		for j := 0; j < int(fd.NamedChildCount()); j++ {
			if d := fd.NamedChild(j); d != nil && d.Type() == "variable_declarator" {
				if nm := d.ChildByFieldName("name"); nm != nil {
					if out == nil {
						out = map[string]bool{}
					}
					out[nm.Content(src)] = true
				}
			}
		}
	}
	return out
}

// javaRecordComponents emits the implicit field and public accessor that Java
// creates for each record header component. Neither declaration exists in the
// record body, but callers and field references must still have graph targets.
func javaRecordComponents(n *sitter.Node, src []byte, parentClass string, out *[]astkit.Symbol) {
	params := n.ChildByFieldName("parameters")
	if params == nil {
		params = findChildByType(n, "formal_parameters")
	}
	if params == nil {
		return
	}
	for i := 0; i < int(params.NamedChildCount()); i++ {
		component := params.NamedChild(i)
		if component == nil || component.Type() != "formal_parameter" {
			continue
		}
		nameNode := component.ChildByFieldName("name")
		typeNode := component.ChildByFieldName("type")
		if nameNode == nil || typeNode == nil {
			continue
		}
		name := nameNode.Content(src)
		typ := strings.TrimSpace(typeNode.Content(src))
		span := internalast.NodeSpan(component)
		qualified := qualJoin(parentClass, name)
		*out = append(*out,
			astkit.Symbol{
				Kind: astkit.KindField, Name: name, QualifiedName: qualified,
				Signature: component.Content(src), Span: span, ParentName: qualLast(parentClass),
				Modifiers: []string{"record-component"},
			},
			astkit.Symbol{
				Kind: astkit.KindMethod, Name: name, QualifiedName: qualified,
				Signature: typ + " " + name + "()", Span: span, ParentName: qualLast(parentClass),
				Exported: true, Modifiers: []string{"public", "record-accessor"},
			},
		)
	}
}

func javaEnumConstantDecl(n *sitter.Node, src []byte, parentClass string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindField, Name: name, QualifiedName: qualJoin(parentClass, name),
		Signature: n.Content(src), Span: internalast.NodeSpan(n), Exported: true,
		ParentName: qualLast(parentClass), Modifiers: []string{"public", "static", "final", "enum-constant"},
	})
}

// synthesizeLombokAccessors emits getter/setter method symbols for fields of
// a class annotated @Getter/@Setter/@Data/@Value (or fields carrying those
// annotations themselves). Without this, a Lombok entity's accessors exist
// only in bytecode: call sites reference getLoanId() but no such symbol is
// indexed, so the field is UNANCHORABLE for change-impact and every accessor
// caller dangles (measured on apache/fineract: entity fields with derived
// queries could not be queried at all). Synthesized symbols carry the
// "lombok-generated" modifier and the FIELD's span, so results point at the
// declaration a human would edit.
//
// The getter of a primitive `boolean` field is isX; every other type,
// boxed Boolean included, gets getX. boolFields names the primitive boolean
// fields, read from the declarations' type nodes.
func synthesizeLombokAccessors(className string, classAnn []string, boolFields map[string]bool, fieldsFrom int, out *[]astkit.Symbol) {
	has := func(ann []string, names ...string) bool {
		// javaAnnotations strips the leading @; match the bare name exactly
		// or with an argument list ("Getter", "Getter(...)"), plain or
		// fully qualified ("lombok.Getter").
		for _, a := range ann {
			a = strings.TrimPrefix(a, "lombok.")
			for _, n := range names {
				if a == n || strings.HasPrefix(a, n+"(") {
					return true
				}
			}
		}
		return false
	}
	clsGetter := has(classAnn, "Getter", "Data", "Value")
	clsSetter := has(classAnn, "Setter", "Data")
	if !clsGetter && !clsSetter {
		// Field-level annotations may still apply; scan below regardless.
	}
	var synth []astkit.Symbol
	fields := (*out)[fieldsFrom:]
	explicitMethods := map[string]bool{}
	for i := range fields {
		if fields[i].Kind == astkit.KindMethod && fields[i].ParentName == className {
			explicitMethods[fields[i].Name] = true
		}
	}
	for i := range fields {
		f := &fields[i]
		if f.Kind != astkit.KindField || f.ParentName != className {
			continue
		}
		g := clsGetter || has(f.Annotations, "Getter", "Data", "Value")
		s := clsSetter || has(f.Annotations, "Setter", "Data")
		if !g && !s {
			continue
		}
		name := f.Name
		cap := strings.ToUpper(name[:1]) + name[1:]
		getter := "get" + cap
		if boolFields[name] {
			getter = "is" + cap
		}
		mk := func(mname, sig string) astkit.Symbol {
			return astkit.Symbol{
				Kind: astkit.KindMethod, Name: mname,
				QualifiedName: f.QualifiedName[:len(f.QualifiedName)-len(name)] + mname,
				ParentName:    className,
				Signature:     sig,
				Span:          f.Span,
				Exported:      true,
				Modifiers:     []string{"lombok-generated"},
			}
		}
		if g && !explicitMethods[getter] {
			synth = append(synth, mk(getter, "public "+getter+"() [lombok, from field "+name+"]"))
		}
		if setter := "set" + cap; s && !explicitMethods[setter] {
			synth = append(synth, mk(setter, "public "+setter+"(...) [lombok, from field "+name+"]"))
		}
	}
	*out = append(*out, synth...)
}

func javaMethodDecl(n *sitter.Node, kind astkit.SymbolKind, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	// Full header (not FirstLine): multi-line parameter lists must survive so
	// overloads can be discriminated by parameter types downstream.
	sig := internalast.SignatureBeforeBody(n, src)
	if n.Type() == "compact_constructor_declaration" {
		// `Point { ... }` is the canonical constructor: its parameters are
		// the record header's, so arity matching sees Point(int x, int y).
		sig += javaCompactConstructorParams(n, src)
	}
	modifiers := javaModifiers(n, src)
	exports := internalast.HasModifier(modifiers, "public") || n.Type() == "annotation_type_element_declaration"
	body := n.ChildByFieldName("body")
	*out = append(*out, astkit.Symbol{
		Kind:           kind,
		Name:           name,
		QualifiedName:  qualJoin(parentClass, name),
		Signature:      sig,
		Span:           internalast.NodeSpan(n),
		Exported:       exports,
		Body:           raw,
		ParentName:     qualLast(parentClass),
		Modifiers:      modifiers,
		TypeParameters: javaTypeParameters(n, src),
		Annotations:    javaAnnotations(n, src),
		CallSites:      javaCallSites(body, src),
	})
	javaNestedExecutables(body, filePath, blobSHA, src, imports, parentClass, out)
}

// javaCompactConstructorParams returns the enclosing record header's
// parameter list text ("(int x, int y)") for a compact constructor, or "".
func javaCompactConstructorParams(n *sitter.Node, src []byte) string {
	body := n.Parent()
	if body == nil {
		return ""
	}
	record := body.Parent()
	if record == nil || record.Type() != "record_declaration" {
		return ""
	}
	params := record.ChildByFieldName("parameters")
	if params == nil {
		params = findChildByType(record, "formal_parameters")
	}
	if params == nil {
		return ""
	}
	return strings.Join(strings.Fields(params.Content(src)), " ")
}

func javaNestedExecutables(node *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	if node == nil {
		return
	}
	for i := 0; i < int(node.NamedChildCount()); i++ {
		child := node.NamedChild(i)
		if child == nil {
			continue
		}
		switch child.Type() {
		case "object_creation_expression":
			if body := findChildByType(child, "class_body"); body != nil {
				javaAnonymousClassDecl(child, body, filePath, blobSHA, src, imports, parentClass, out)
				// Arguments can themselves contain lambdas/anonymous classes; the
				// anonymous class body is owned by the synthetic class above.
				for j := 0; j < int(child.NamedChildCount()); j++ {
					nested := child.NamedChild(j)
					if nested != nil && nested != body {
						javaNestedExecutables(nested, filePath, blobSHA, src, imports, parentClass, out)
					}
				}
				continue
			}
		case "lambda_expression":
			javaLambdaDecl(child, filePath, blobSHA, src, imports, parentClass, out)
			continue
		case "class_declaration", "record_declaration":
			javaTypeDecl(child, astkit.KindClass, filePath, blobSHA, src, imports, parentClass, out)
			continue
		case "interface_declaration":
			javaTypeDecl(child, astkit.KindInterface, filePath, blobSHA, src, imports, parentClass, out)
			continue
		case "enum_declaration":
			javaTypeDecl(child, astkit.KindEnum, filePath, blobSHA, src, imports, parentClass, out)
			continue
		}
		javaNestedExecutables(child, filePath, blobSHA, src, imports, parentClass, out)
	}
}

func javaSyntheticName(kind string, n *sitter.Node) string {
	p := n.StartPoint()
	return "<" + kind + "@" + strconv.Itoa(int(p.Row)+1) + ":" + strconv.Itoa(int(p.Column)+1) + ">"
}

func javaAnonymousClassDecl(n, body *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	name := javaSyntheticName("anonymous", n)
	qualified := qualJoin(parentClass, name)
	base := ""
	if typ := n.ChildByFieldName("type"); typ != nil {
		base = strings.TrimSpace(typ.Content(src))
	}
	signature := "class " + name
	if base != "" {
		signature += " extends " + base
	}
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindClass, Name: name, QualifiedName: qualified,
		ParentName: qualLast(parentClass), Signature: signature,
		Span: internalast.NodeSpan(n), Body: n.Content(src), Modifiers: []string{"anonymous"},
	})
	javaVisit(body, filePath, blobSHA, src, imports, qualified, out)
}

func javaLambdaDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	name := javaSyntheticName("lambda", n)
	body := n.ChildByFieldName("body")
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindFunction, Name: name, QualifiedName: qualJoin(parentClass, name),
		ParentName: qualLast(parentClass), Signature: strings.TrimSpace(n.Content(src)),
		Span: internalast.NodeSpan(n), Body: n.Content(src), Modifiers: []string{"lambda"},
		CallSites: javaCallSites(body, src),
	})
	// Walk the lambda node, not its body: an expression body can itself be
	// the anonymous class or lambda (`url -> new Monitor() {...}`, dubbo;
	// `() -> new SubTypeToken<Integer>() {}`, gson), and the walker only
	// inspects children (2026-10-12).
	javaNestedExecutables(n, filePath, blobSHA, src, imports, parentClass, out)
}

// javaReservedWord holds Java keywords and literals that can never be a
// declared name or a field's type. Error recovery around a broken statement
// (`return bean;`, `if (...) {`) produces such "declarations".
var javaReservedWord = map[string]bool{
	"abstract": true, "assert": true, "break": true, "case": true, "catch": true, "class": true,
	"const": true, "continue": true, "default": true, "do": true, "else": true, "enum": true,
	"extends": true, "final": true, "finally": true, "for": true, "goto": true, "if": true,
	"implements": true, "import": true, "instanceof": true, "interface": true, "native": true,
	"new": true, "package": true, "private": true, "protected": true, "public": true,
	"return": true, "static": true, "strictfp": true, "super": true, "switch": true,
	"synchronized": true, "this": true, "throw": true, "throws": true, "transient": true,
	"try": true, "volatile": true, "while": true, "true": true, "false": true, "null": true,
}

func javaFieldDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	if t := n.ChildByFieldName("type"); t != nil && javaReservedWord[strings.TrimSpace(t.Content(src))] {
		return // `return bean;` recovered as a field of type "return"
	}
	raw := n.Content(src)
	// Full header, not FirstLine: an annotation on its own line before the
	// field made FirstLine return just "@Deprecated" as the signature.
	sig := internalast.SignatureBeforeBody(n, src)
	modifiers := javaModifiers(n, src)
	exports := internalast.HasModifier(modifiers, "public") || n.Type() == "constant_declaration"
	for i := 0; i < int(n.NamedChildCount()); i++ {
		decl := n.NamedChild(i)
		if decl == nil || decl.Type() != "variable_declarator" {
			continue
		}
		nameNode := decl.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		name := nameNode.Content(src)
		*out = append(*out, astkit.Symbol{
			Kind:          astkit.KindField,
			Name:          name,
			QualifiedName: qualJoin(parentClass, name),
			Signature:     sig,
			Span:          internalast.NodeSpan(n),
			Exported:      exports,
			Body:          raw,
			ParentName:    qualLast(parentClass),
			Modifiers:     modifiers,
			Annotations:   javaAnnotations(n, src),
		})
		// An initializer declares code too: `CLASS = new TypeAdapter<>() {
		// write(...) {...} }` (gson TypeAdapters has 25 such adapters; none
		// was indexed, so change_impact on TypeAdapter.write reported the
		// family closed at 6 of 31 overrides, 2026-10-12). Lambdas likewise.
		// Walk the declarator, not its value: the value node is often the
		// anonymous class or lambda itself, and the walker inspects children.
		javaNestedExecutables(decl, filePath, blobSHA, src, imports, parentClass, out)
	}
}

// ─── Rust ─────────────────────────────────────────────────────────────────────

func extractRustNodes(root *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	rustVisit(root, filePath, blobSHA, src, imports, "", nil, "", &out)
	impls := rustImplTraits(root, src)
	for i := range out {
		if out[i].Kind != astkit.KindStruct && out[i].Kind != astkit.KindEnum {
			continue
		}
		for _, trait := range impls[out[i].Name] {
			out[i].Annotations = append(out[i].Annotations, "implements:"+trait)
		}
	}
	return out
}

// rustImplTraits records impl Trait for Type headers on their declared type.
// This preserves empty impl blocks too; method annotations alone cannot carry
// an implementation relation when the impl intentionally defines no methods.
func rustImplTraits(root *sitter.Node, src []byte) map[string][]string {
	out := map[string][]string{}
	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		if n == nil {
			return
		}
		if n.Type() == "impl_item" {
			typeNode := n.ChildByFieldName("type")
			traitNode := n.ChildByFieldName("trait")
			if typeNode != nil && traitNode != nil {
				typ := rustImplBaseName(typeNode.Content(src))
				trait := rustImplBaseName(traitNode.Content(src))
				if typ != "" && trait != "" {
					out[typ] = append(out[typ], trait)
				}
			}
		}
		for i := 0; i < int(n.ChildCount()); i++ {
			walk(n.Child(i))
		}
	}
	walk(root)
	return out
}

func rustImplBaseName(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.IndexByte(name, '<'); i >= 0 {
		name = name[:i]
	}
	if i := strings.LastIndex(name, "::"); i >= 0 {
		name = name[i+2:]
	}
	return strings.TrimSpace(name)
}

func rustVisit(node *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, implBounds []string, implTrait string, out *[]astkit.Symbol) {
	for i := 0; i < int(node.ChildCount()); i++ {
		n := node.Child(i)
		if n == nil {
			continue
		}
		switch n.Type() {
		case "function_item":
			nameNode := n.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			name := nameNode.Content(src)
			raw := n.Content(src)
			kind := astkit.KindFunction
			if implType != "" {
				kind = astkit.KindMethod
				if name == "new" {
					kind = astkit.KindConstructor
				}
			}
			annotations := rustAttributes(n, src)
			if implTrait != "" {
				annotations = append(annotations, "impl_trait:"+implTrait)
			}
			body := n.ChildByFieldName("body")
			*out = append(*out, astkit.Symbol{
				Kind:           kind,
				Name:           name,
				QualifiedName:  name,
				Signature:      funcSig(n, src),
				Span:           internalast.NodeSpan(n),
				Exported:       strings.HasPrefix(strings.TrimSpace(raw), "pub"),
				Body:           raw,
				ParentName:     implType,
				Modifiers:      rustModifiers(n, src),
				TypeParameters: append(rustTypeParameters(n, src), implBounds...),
				Annotations:    annotations,
				CallSites:      rustCallSites(body, src),
			})
			if body != nil {
				scope := qualJoin(implType, name)
				start := len(*out)
				rustVisit(body, filePath, blobSHA, src, imports, "", nil, "", out)
				for j := start; j < len(*out); j++ {
					sym := &(*out)[j]
					sym.QualifiedName = rustScopeQualify(scope, sym)
					if sym.ParentName == "" {
						sym.ParentName = name
					}
				}
			}
		case "struct_item", "union_item":
			// A union is a struct whose fields share storage; like C's
			// union_specifier it is indexed as a struct with its fields.
			rustNamedItem(n, astkit.KindStruct, filePath, blobSHA, src, imports, out)
			rustStructFields(n, filePath, blobSHA, src, imports, out)
		case "enum_item":
			rustNamedItem(n, astkit.KindEnum, filePath, blobSHA, src, imports, out)
			rustEnumVariants(n, src, out)
		case "macro_invocation":
			rustMacroItems(n, filePath, blobSHA, src, imports, implType, implBounds, implTrait, out)
		case "macro_definition":
			// macro_rules! name { ... }: a named item callers invoke as name!.
			rustNamedItem(n, astkit.KindMacro, filePath, blobSHA, src, imports, out)
		case "const_item", "static_item":
			// `const FLAGS: &[&dyn Flag] = &[...]`: the declared type is
			// what types `for flag in FLAGS.iter()` downstream. A const is
			// KindConst; a static is a variable. Inside an impl or trait
			// (`impl X { const UNIT: u8 = 1; }`, `trait T { const N: usize; }`)
			// it is an associated item of that type: X.UNIT, T.N.
			kind := astkit.KindVariable
			if n.Type() == "const_item" {
				kind = astkit.KindConst
			}
			rustNamedItem(n, kind, filePath, blobSHA, src, imports, out)
			rustParentLast(n, implType, out)
		case "associated_type":
			// `trait T { type Key; }`: the trait's associated type, T.Key.
			if implType != "" {
				rustNamedItem(n, astkit.KindType, filePath, blobSHA, src, imports, out)
				rustParentLast(n, implType, out)
			}
		case "trait_item":
			rustNamedItem(n, astkit.KindTrait, filePath, blobSHA, src, imports, out)
			// Trait bodies declare the methods dynamic dispatch goes
			// through — default-bodied methods and bare signatures both.
			if nameNode := n.ChildByFieldName("name"); nameNode != nil {
				if body := n.ChildByFieldName("body"); body != nil {
					rustVisit(body, filePath, blobSHA, src, imports, nameNode.Content(src), nil, "", out)
				}
			}
		case "function_signature_item":
			// Body-less trait method signature: a dispatch point, like an
			// abstract method.
			nameNode := n.ChildByFieldName("name")
			if nameNode == nil || implType == "" {
				continue
			}
			raw := n.Content(src)
			*out = append(*out, astkit.Symbol{
				Kind:           astkit.KindMethod,
				Name:           nameNode.Content(src),
				QualifiedName:  nameNode.Content(src),
				Signature:      funcSig(n, src),
				Span:           internalast.NodeSpan(n),
				Exported:       strings.HasPrefix(strings.TrimSpace(raw), "pub"),
				Body:           raw,
				ParentName:     implType,
				Modifiers:      rustModifiers(n, src),
				TypeParameters: append(rustTypeParameters(n, src), implBounds...),
				Annotations:    rustAttributes(n, src),
			})
		case "type_item":
			rustNamedItem(n, astkit.KindType, filePath, blobSHA, src, imports, out)
			// `impl Storage for Mem { type Key = String; }`: Mem.Key.
			rustParentLast(n, implType, out)
		case "impl_item":
			rustImplItem(n, filePath, blobSHA, src, imports, out)
		case "mod_item":
			// Inline modules (`mod tests { ... }`) nest arbitrary items;
			// unit tests live here by convention, so not descending hides
			// every #[cfg(test)] function in the file. A declaration
			// (`pub mod hiargs;`) becomes a module symbol so a lib.rs made
			// of mod lines still exists to the graph.
			rustNamedItem(n, astkit.KindModule, filePath, blobSHA, src, imports, out)
			if body := n.ChildByFieldName("body"); body != nil {
				nameNode := n.ChildByFieldName("name")
				if nameNode == nil {
					continue
				}
				moduleName := nameNode.Content(src)
				start := len(*out)
				rustVisit(body, filePath, blobSHA, src, imports, implType, implBounds, implTrait, out)
				for j := start; j < len(*out); j++ {
					sym := &(*out)[j]
					sym.QualifiedName = rustScopeQualify(moduleName, sym)
					if sym.ParentName == "" && (sym.Kind == astkit.KindFunction || sym.Kind == astkit.KindModule) {
						sym.ParentName = moduleName
					}
				}
			}
		}
	}
}

// rustMacroItems indexes the items written out inside an item-level macro
// invocation: `cfg_rt! { pub fn spawn(...) {...} }`, `pin_project! { pub
// struct Framed {...} }`. tree-sitter leaves a macro's body as an unparsed
// token tree, so tokio's cfg-gated API had no symbols at all. The body is
// re-parsed as Rust over its own byte range (positions stay those of the
// file) and visited like any item list; nested wrappers recurse on a
// strictly smaller range. Only brace bodies outside function bodies and
// macro_rules templates are read: a call-like `m!(a, b)` is arguments, not
// items, and a name a macro generates (`rgtest!(r16, ..)` -> fn r16) is the
// compiler's to report.
func rustMacroItems(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, implBounds []string, implTrait string, out *[]astkit.Symbol) {
	tt := internalast.FindChildByType(n, "token_tree")
	if tt == nil || tt.EndByte()-tt.StartByte() < 2 || src[tt.StartByte()] != '{' || src[tt.EndByte()-1] != '}' {
		return
	}
	for p := n.Parent(); p != nil; p = p.Parent() {
		switch p.Type() {
		case "function_item", "closure_expression", "macro_definition":
			return
		}
	}
	if len(strings.TrimSpace(string(src[tt.StartByte()+1:tt.EndByte()-1]))) == 0 {
		return
	}
	start, end := tt.StartPoint(), tt.EndPoint()
	start.Column++
	end.Column--
	p := sitter.NewParser()
	defer p.Close()
	p.SetLanguage(rust.GetLanguage())
	p.SetIncludedRanges([]sitter.Range{{StartPoint: start, EndPoint: end, StartByte: tt.StartByte() + 1, EndByte: tt.EndByte() - 1}})
	tree, err := p.ParseCtx(context.Background(), nil, src)
	if err != nil || tree == nil {
		return
	}
	defer tree.Close()
	rustVisit(tree.RootNode(), filePath, blobSHA, src, imports, implType, implBounds, implTrait, out)
}

// rustScopeQualify prefixes a symbol found inside a module or function body
// with that scope. A member (field, method, associated item) whose qualified
// name is still its bare name keeps its owner type in the path: `mod net {
// struct Conn { addr: String } impl Conn { fn open() {} } }` gives
// net.Conn.addr and net.Conn.open, where prefixing the bare name alone gave
// net.addr and net.open and lost Conn.
func rustScopeQualify(scope string, sym *astkit.Symbol) string {
	if sym.ParentName != "" && sym.QualifiedName == sym.Name {
		return qualJoin(scope, qualJoin(rustImplBaseName(sym.ParentName), sym.Name))
	}
	return qualJoin(scope, sym.QualifiedName)
}

// rustParentLast parents the symbol rustNamedItem just appended for n to the
// enclosing impl or trait type, when there is one.
func rustParentLast(n *sitter.Node, implType string, out *[]astkit.Symbol) {
	if implType == "" || len(*out) == 0 || n.ChildByFieldName("name") == nil {
		return
	}
	(*out)[len(*out)-1].ParentName = implType
}

// rustEnumVariants emits one KindField per enum variant, parented to the
// enum, so Mode::Fast is findable as Mode.Fast (variants are the enum's
// members, as enum constants are for Java and Python). The "enum-variant"
// modifier keeps them out of uses-type edges and struct-field typing.
func rustEnumVariants(n *sitter.Node, src []byte, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	body := n.ChildByFieldName("body")
	if nameNode == nil || body == nil {
		return
	}
	enumName := nameNode.Content(src)
	exported := strings.HasPrefix(strings.TrimSpace(n.Content(src)), "pub")
	for i := 0; i < int(body.NamedChildCount()); i++ {
		v := body.NamedChild(i)
		if v == nil || v.Type() != "enum_variant" {
			continue
		}
		vn := v.ChildByFieldName("name")
		if vn == nil {
			continue
		}
		name := vn.Content(src)
		raw := v.Content(src)
		*out = append(*out, astkit.Symbol{
			Kind:          astkit.KindField,
			Name:          name,
			QualifiedName: name,
			Signature:     internalast.FirstLineSig(v, src, internalast.IsAttributeSection),
			Span:          internalast.NodeSpan(v),
			Exported:      exported,
			Body:          raw,
			ParentName:    enumName,
			Modifiers:     []string{"enum-variant"},
			Annotations:   rustAttributes(v, src),
		})
	}
}

func rustNamedItem(n *sitter.Node, kind astkit.SymbolKind, filePath, blobSHA string, src []byte, imports []string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	*out = append(*out, astkit.Symbol{
		Kind:           kind,
		Name:           name,
		QualifiedName:  name,
		Signature:      internalast.FirstLineSig(n, src, internalast.IsAttributeSection),
		Span:           internalast.NodeSpan(n),
		Exported:       strings.HasPrefix(strings.TrimSpace(raw), "pub"),
		Body:           raw,
		Modifiers:      rustModifiers(n, src),
		TypeParameters: rustTypeParameters(n, src),
		Annotations:    rustAttributes(n, src),
	})
}

// rustStructFields emits a Field symbol for each named field of a Rust struct.
func rustStructFields(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, out *[]astkit.Symbol) {
	structName := ""
	if nm := n.ChildByFieldName("name"); nm != nil {
		structName = nm.Content(src)
	}
	body := internalast.FindChildByType(n, "field_declaration_list")
	if body == nil {
		body = internalast.FindChildByType(n, "ordered_field_declaration_list")
	}
	if body == nil {
		return
	}
	if body.Type() == "ordered_field_declaration_list" {
		fieldIndex := 0
		public := false
		for i := 0; i < int(body.NamedChildCount()); i++ {
			child := body.NamedChild(i)
			if child == nil {
				continue
			}
			if child.Type() == "visibility_modifier" {
				public = true
				continue
			}
			name := strconv.Itoa(fieldIndex)
			mods := []string(nil)
			if public {
				mods = []string{"pub"}
			}
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindField, Name: name, QualifiedName: name,
				Signature: child.Content(src), Span: internalast.NodeSpan(child),
				Exported: public, Body: child.Content(src), ParentName: structName,
				Modifiers: mods,
			})
			fieldIndex++
			public = false
		}
		return
	}
	for i := 0; i < int(body.ChildCount()); i++ {
		fd := body.Child(i)
		if fd == nil || fd.Type() != "field_declaration" {
			continue
		}
		nameNode := fd.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		name := nameNode.Content(src)
		raw := fd.Content(src)
		*out = append(*out, astkit.Symbol{
			Kind:          astkit.KindField,
			Name:          name,
			QualifiedName: name,
			Signature:     internalast.FirstLineSig(fd, src, internalast.IsAttributeSection),
			Span:          internalast.NodeSpan(fd),
			Exported:      strings.HasPrefix(strings.TrimSpace(raw), "pub"),
			Body:          raw,
			ParentName:    structName,
			Modifiers:     rustModifiers(fd, src),
			Annotations:   rustAttributes(fd, src),
		})
	}
}

func rustImplItem(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, out *[]astkit.Symbol) {
	typeNode := n.ChildByFieldName("type")
	if typeNode == nil {
		return
	}
	typeName := typeNode.Content(src)
	// Strip generic parameters: "Service<T>" → "Service"
	if idx := strings.IndexByte(typeName, '<'); idx >= 0 {
		typeName = typeName[:idx]
	}
	body := n.ChildByFieldName("body")
	if body == nil {
		return
	}
	// Impl-level generics carry the trait bounds the body's methods are
	// typed against (impl<M: Matcher, S: Sink> Core<M, S> where ...);
	// methods inherit them so consumers can resolve M::/m.-style calls.
	bounds := rustTypeParameters(n, src)
	bounds = append(bounds, rustWherePredicates(n, src)...)
	// impl Trait for Type: methods remember the trait so consumers can
	// route default-trait-method calls (self.x() with no own x) to the
	// trait's declaration.
	implTrait := ""
	if tr := n.ChildByFieldName("trait"); tr != nil {
		implTrait = tr.Content(src)
		if idx := strings.IndexByte(implTrait, '<'); idx >= 0 {
			implTrait = implTrait[:idx]
		}
		if idx := strings.LastIndex(implTrait, "::"); idx >= 0 {
			implTrait = implTrait[idx+2:]
		}
	}
	rustVisit(body, filePath, blobSHA, src, imports, typeName, bounds, implTrait, out)
}

// rustWherePredicates extracts "T: Bound" predicates from an impl's where
// clause, complementing inline type-parameter bounds.
func rustWherePredicates(n *sitter.Node, src []byte) []string {
	wc := internalast.FindChildByType(n, "where_clause")
	if wc == nil {
		return nil
	}
	text := strings.TrimSpace(wc.Content(src))
	text = strings.TrimPrefix(text, "where")
	var out []string
	depth := 0
	last := 0
	flush := func(end int) {
		if p := strings.TrimSpace(text[last:end]); p != "" {
			out = append(out, p)
		}
	}
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			depth--
		case ',':
			if depth == 0 {
				flush(i)
				last = i + 1
			}
		}
	}
	flush(len(text))
	return out
}

// ─── C / C++ ─────────────────────────────────────────────────────────────────
//
// C and C++ share the same extractor — the C++ grammar is a superset of C, and
// both use identical node types for the constructs we care about (functions,
// structs, enums, classes in C++).

// cMacroKeywords are call-looking tokens in a macro body that are not calls.
var cMacroKeywords = map[string]bool{
	"if": true, "while": true, "for": true, "switch": true, "return": true, "sizeof": true,
	"defined": true, "__attribute__": true, "__typeof__": true, "typeof": true, "do": true,
	"else": true, "case": true, "alignof": true, "_Alignof": true, "__extension__": true,
	"static_assert": true, "_Static_assert": true, "__builtin_expect": true,
}

var cMacroCallRe = regexp.MustCompile(`\b([A-Za-z_]\w*)\s*\(`)

// cMacroSym emits a `#define` as a KindMacro symbol. A function-like
// macro's Signature is "#define NAME(a, b)" (its parameter names, which a
// consumer substitutes with the invocation's arguments); its CallSites are
// the calls its body text makes, so a caller that invokes the macro can be
// credited with them — the C preprocessor is what makes
// `json_object_foreach(o, k, v)` call json_object_iter and `RUN_TEST(f)`
// call UnityDefaultTestRun(f, ..). Tree-sitter keeps the body as opaque
// preproc_arg text, so calls are found lexically.
func cMacroSym(n *sitter.Node, filePath, blobSHA, language string, src []byte) *astkit.Symbol {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	body := ""
	if v := n.ChildByFieldName("value"); v != nil {
		body = v.Content(src)
	}
	return cMacroSymbol(nameNode.Content(src), n.ChildByFieldName("parameters"), body,
		n.Content(src), internalast.NodeSpan(n), language, src)
}

// cMacroFromError recovers a `#define` the C grammar could not parse. A
// block comment in the middle of a continued macro body
// (`do { \ f(); /* note */ \ } while (0)`) turns the whole directive into
// an ERROR node that still starts with `#define NAME(params)`; without this
// the macro vanished. The body is the rest of the logical line: physical
// lines joined by a trailing backslash.
func cMacroFromError(n *sitter.Node, language string, src []byte) *astkit.Symbol {
	if n.ChildCount() < 2 || n.Child(0).Type() != "#define" || n.Child(1).Type() != "identifier" {
		return nil
	}
	nameNode := n.Child(1)
	var params *sitter.Node
	bodyStart := nameNode.EndByte()
	if c := n.Child(2); c != nil && c.Type() == "preproc_params" {
		params = c
		bodyStart = c.EndByte()
	}
	end := int(bodyStart)
	for end < len(src) {
		nl := strings.IndexByte(string(src[end:]), '\n')
		if nl < 0 {
			end = len(src)
			break
		}
		line := strings.TrimRight(string(src[end:end+nl]), "\r")
		end += nl
		if !strings.HasSuffix(line, "\\") {
			break
		}
		end++
	}
	start := n.StartPoint()
	span := astkit.LineRange{Start: int(start.Row) + 1, End: int(start.Row) + 1 + strings.Count(string(src[n.StartByte():end]), "\n")}
	return cMacroSymbol(nameNode.Content(src), params, string(src[bodyStart:end]),
		string(src[n.StartByte():end]), span, language, src)
}

func cMacroSymbol(name string, paramsNode *sitter.Node, body, raw string, span astkit.LineRange, language string, src []byte) *astkit.Symbol {
	params := ""
	var paramNames []string
	if paramsNode != nil {
		params = strings.Join(strings.Fields(paramsNode.Content(src)), "")
		for _, x := range strings.Split(strings.Trim(params, "()"), ",") {
			if x = strings.TrimSpace(x); x != "" {
				paramNames = append(paramNames, x)
			}
		}
	}
	isParam := map[string]bool{}
	for _, p := range paramNames {
		isParam[p] = true
	}
	// Calls are read from the body with comments and string literals
	// blanked: `printf("value(%d)", x)` calls printf, not value, and a
	// comment on a continued line is not code. Argument text is still
	// classified from the original body (a string argument is "#String").
	code := textmask.Mask(language, body)
	var sites []astkit.CallSite
	for _, m := range cMacroCallRe.FindAllStringSubmatchIndex(code, -1) {
		callee := code[m[2]:m[3]]
		if cMacroKeywords[callee] {
			continue
		}
		open := m[1] - 1 // index of '('
		args, argc := cMacroArgs(body, code, open)
		sites = append(sites, astkit.CallSite{
			Callee: callee, Line: span.Start, Argc: argc, Args: args,
		})
	}
	if language == "objc" {
		// Message sends in the body run in every expansion
		// (DDAbstractLoggerAssertNotOnGlobalLoggingQueue() sends
		// [self isOnGlobalLoggingQueue], CocoaLumberjack).
		sites = append(sites, objcMacroSends(code, span.Start)...)
	}
	sig := "#define " + name + params
	return &astkit.Symbol{
		Kind: astkit.KindMacro, Name: name, QualifiedName: name, Signature: sig,
		Span: span, Exported: true, Body: raw,
		CallSites: sites,
	}
}

// objcMacroSends reads `[receiver selector...]` sends from a masked macro
// body: the receiver is an identifier, the selector its keyword parts
// (`log:message:`) or one unary name.
func objcMacroSends(code string, line int) []astkit.CallSite {
	var out []astkit.CallSite
	isIdent := func(b byte) bool {
		return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
	}
	for i := 0; i < len(code); i++ {
		if code[i] != '[' {
			continue
		}
		j := i + 1
		for j < len(code) && (code[j] == ' ' || code[j] == '\t') {
			j++
		}
		rs := j
		for j < len(code) && isIdent(code[j]) {
			j++
		}
		if j == rs || code[rs] >= '0' && code[rs] <= '9' || j >= len(code) || code[j] != ' ' && code[j] != '\t' {
			continue // not `[ident ...`
		}
		recv := code[rs:j]
		depth, k := 1, j
		var parts []string
		unary := ""
		for ; k < len(code) && depth > 0; k++ {
			switch c := code[k]; {
			case c == '[' || c == '(':
				depth++
			case c == ']' || c == ')':
				depth--
			case depth == 1 && isIdent(c) && (k == 0 || !isIdent(code[k-1])):
				e := k
				for e < len(code) && isIdent(code[e]) {
					e++
				}
				word := code[k:e]
				if e < len(code) && code[e] == ':' {
					parts = append(parts, word+":")
				} else if len(parts) == 0 && unary == "" {
					unary = word
				}
				k = e - 1
			}
		}
		sel := strings.Join(parts, "")
		if sel == "" {
			sel = unary
		}
		if sel == "" || depth != 0 {
			continue
		}
		out = append(out, astkit.CallSite{Callee: recv + "." + sel, Line: line, Argc: len(parts)})
	}
	return out
}

// cMacroArgs tokenizes the argument list opening at body[open]: an
// identifier stays (a macro parameter name is substituted downstream, a
// function name becomes a reference), a string or stringized `#param`
// argument is "#String", a number "#int", anything else "". Parentheses and
// commas are read from code (body with comments and literals masked), so a
// comma inside a string does not split an argument.
func cMacroArgs(body, code string, open int) ([]string, int) {
	depth := 0
	start := open + 1
	var raw []string
	for i := open; i < len(code); i++ {
		switch code[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				raw = append(raw, body[start:i])
				i = len(code)
			}
		case ',':
			if depth == 1 {
				raw = append(raw, body[start:i])
				start = i + 1
			}
		}
	}
	if len(raw) == 1 && strings.TrimSpace(raw[0]) == "" {
		return nil, 0
	}
	out := make([]string, len(raw))
	for i, a := range raw {
		a = strings.TrimSpace(a)
		switch {
		case a == "":
		case strings.HasPrefix(a, "#") || strings.HasPrefix(a, "\""):
			out[i] = "#String"
		case a[0] >= '0' && a[0] <= '9':
			out[i] = "#int"
		default:
			if ok, _ := regexp.MatchString(`^[A-Za-z_]\w*$`, a); ok {
				out[i] = a
			}
		}
	}
	return out, len(raw)
}

func extractCNodes(root *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	defined := map[string]bool{} // function names with a body in this file
	prototype := map[int]bool{}  // out indices that came from declarations
	for i := 0; i < int(root.ChildCount()); i++ {
		n := root.Child(i)
		if n == nil {
			continue
		}
		switch n.Type() {
		case "function_definition":
			if sym := cFuncSym(n, filePath, blobSHA, language, src, imports, ""); sym != nil {
				out = append(out, *sym)
				defined[sym.Name] = true
			}
		case "declaration":
			// Catches typedef struct, extern function declarations, etc.
			for _, sym := range cDeclarationSyms(n, filePath, blobSHA, language, src, imports) {
				if sym.Kind == astkit.KindFunction {
					prototype[len(out)] = true
				}
				out = append(out, sym)
			}
			out = append(out, cFileVarSyms(n, src)...)
		case "struct_specifier":
			if language == "cpp" {
				out = append(out, cppClassSym(n, filePath, blobSHA, language, src, imports)...)
			} else if sym := cTaggedTypeSym(n, astkit.KindStruct, filePath, blobSHA, language, src, imports); sym != nil {
				out = append(out, *sym)
				out = append(out, cStructFields(n, sym.Name, src)...)
			}
		case "union_specifier":
			if sym := cTaggedTypeSym(n, astkit.KindStruct, filePath, blobSHA, language, src, imports); sym != nil {
				out = append(out, *sym)
				out = append(out, cStructFields(n, sym.Name, src)...)
			}
		case "enum_specifier":
			parent := ""
			if sym := cTaggedTypeSym(n, astkit.KindEnum, filePath, blobSHA, language, src, imports); sym != nil {
				out = append(out, *sym)
				parent = sym.Name
			}
			out = append(out, cEnumMembers(n, parent, src)...)
		case "alias_declaration":
			if sym := cppAliasSym(n, "", src); sym != nil {
				out = append(out, *sym)
			}
		case "type_definition":
			out = append(out, cTypedefSyms(n, filePath, blobSHA, language, src, imports)...)
		// C++ only
		case "class_specifier":
			out = append(out, cppClassSym(n, filePath, blobSHA, language, src, imports)...)
		case "namespace_definition":
			if sym := cppNamespaceSym(n, filePath, blobSHA, language, src, imports); sym != nil {
				out = append(out, *sym)
			}
			// Recurse into namespace body to find enclosed classes, functions, etc.
			if body := n.ChildByFieldName("body"); body != nil {
				out = append(out, extractCNodes(body, filePath, blobSHA, language, src, imports)...)
			}
		case "template_declaration":
			out = append(out, cppTemplateDecl(n, filePath, blobSHA, language, src, imports)...)
		case "preproc_if", "preproc_ifdef", "preproc_elif", "preproc_else":
			// Declarations in conditional branches are ordinary source symbols.
			// Tree-sitter nests them below the preprocessor node rather than the
			// translation unit, so explicitly descend into each guarded region.
			// An `#if 0` branch is disabled code (often a commented-out
			// block): only its `#elif`/`#else` alternative is descended.
			if cPreprocDisabled(n, src) {
				alt := n.ChildByFieldName("alternative")
				for alt != nil && cPreprocDisabled(alt, src) {
					alt = alt.ChildByFieldName("alternative")
				}
				if alt != nil {
					out = append(out, extractCNodes(alt, filePath, blobSHA, language, src, imports)...)
				}
				continue
			}
			out = append(out, extractCNodes(n, filePath, blobSHA, language, src, imports)...)
		case "preproc_function_def", "preproc_def":
			if sym := cMacroSym(n, filePath, blobSHA, language, src); sym != nil {
				out = append(out, *sym)
			}
		case "ERROR":
			if sym := cMacroFromError(n, language, src); sym != nil {
				out = append(out, *sym)
			}
		case "linkage_specification":
			// `extern "C" { ... }` — in a C header it sits under `#ifdef
			// __cplusplus`, and the C grammar hands the whole rest of the
			// header to its declaration_list (the closing brace is under
			// another #ifdef). Everything Unity's unity.h and jansson.h
			// declare lives inside one; not descending hid all of it.
			if body := n.ChildByFieldName("body"); body != nil {
				if body.Type() == "declaration_list" {
					out = append(out, extractCNodes(body, filePath, blobSHA, language, src, imports)...)
				} else {
					// `extern "C" int LLVMFuzzerTestOneInput(...) { ... }`:
					// the body is the one definition or declaration itself.
					out = append(out, extractCNodes(n, filePath, blobSHA, language, src, imports)...)
				}
			}
		}
	}
	// A prototype (`static int do_dump(...);`) for a function defined in
	// the same file is the same function, not a second one: as its own
	// 1-line symbol it split the function's identity (two do_dump
	// declarations in change-impact) and, in span-based matching, claimed
	// the definition's line so every call from the real body went missing.
	if len(prototype) > 0 {
		kept := out[:0]
		for i, sym := range out {
			if prototype[i] && defined[sym.Name] {
				continue
			}
			kept = append(kept, sym)
		}
		out = kept
	}
	if language == "cpp" {
		cppApplyDeclaredVisibility(out)
	}

	return out
}

// cPreprocDisabled reports whether n is an `#if 0` / `#elif 0` conditional,
// the same literal-false test textmask.MaskInactivePreprocessor applies.
func cPreprocDisabled(n *sitter.Node, src []byte) bool {
	if n.Type() != "preproc_if" && n.Type() != "preproc_elif" {
		return false
	}
	c := n.ChildByFieldName("condition")
	if c == nil {
		return false
	}
	switch strings.Join(strings.Fields(c.Content(src)), "") {
	case "0", "(0)":
		return true
	}
	return false
}

func cFuncSym(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, parentClass string) *astkit.Symbol {
	// function_definition: type declarator body
	declarator := n.ChildByFieldName("declarator")
	if declarator == nil {
		return nil
	}
	name := cDeclaratorName(declarator, src)
	if name == "" && declarator.Type() == "parenthesized_declarator" {
		// `int CJSON_CDECL main(void) {…}`: an unexpanded calling-convention
		// macro makes the grammar read `int CJSON_CDECL` as a declaration
		// and `main(void)` as a definition whose type is `main` and whose
		// declarator is the bare parameter list. The type is the name.
		if t := n.ChildByFieldName("type"); t != nil && t.Type() == "type_identifier" {
			name = t.Content(src)
		}
	}
	if name == "" {
		return nil
	}
	if language == "cpp" && parentClass == "" {
		parentClass = cppDeclaratorOwner(internalast.HeaderText(declarator, src, declarator.StartByte(), declarator.EndByte(), nil))
	}
	raw := n.Content(src)
	modifiers := cStorageModifiers(n, src)
	kind := astkit.KindFunction
	qualifiedName := name
	if parentClass != "" {
		kind = astkit.KindMethod
		ownerName := parentClass
		if i := strings.LastIndex(ownerName, "::"); i >= 0 {
			ownerName = ownerName[i+2:]
		}
		if language == "cpp" && name == ownerName {
			kind = astkit.KindConstructor
		}
		qualifiedName = parentClass + "." + name
	}
	return &astkit.Symbol{
		Kind:          kind,
		Name:          name,
		QualifiedName: qualifiedName,
		Signature:     funcSig(n, src),
		Span:          internalast.NodeSpan(n),
		Exported:      !strings.HasPrefix(name, "_") && !cHasModifier(modifiers, "static"),
		Body:          raw,
		ParentName:    parentClass,
		Modifiers:     modifiers,
		CallSites:     cCallSites(n, src),
	}
}

func cStorageModifiers(n *sitter.Node, src []byte) []string {
	var modifiers []string
	for i := 0; n != nil && i < int(n.ChildCount()); i++ {
		child := n.Child(i)
		if child == nil || child.Type() != "storage_class_specifier" {
			continue
		}
		modifier := strings.TrimSpace(child.Content(src))
		if modifier != "" && !cHasModifier(modifiers, modifier) {
			modifiers = append(modifiers, modifier)
		}
	}
	return modifiers
}

func cHasModifier(modifiers []string, want string) bool {
	for _, modifier := range modifiers {
		if modifier == want {
			return true
		}
	}
	return false
}

func cppDeclaratorOwner(declarator string) string {
	head := declarator
	if i := strings.IndexByte(head, '('); i >= 0 {
		head = head[:i]
	}
	sep := strings.LastIndex(head, "::")
	if sep < 0 {
		return ""
	}
	owner := strings.TrimSpace(head[:sep])
	var out strings.Builder
	depth := 0
	for _, r := range owner {
		switch r {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				out.WriteRune(r)
			}
		}
	}
	return strings.TrimSpace(out.String())
}

// cCallSites extracts call sites from a C/C++ function/method definition:
// plain calls foo(), member calls obj.m()/obj->m(), scoped calls Foo::m(),
// and C++ object construction (new Foo()). Member receivers keep their last
// segment as a qualifier (repo->save → "repo.save", this->run → "this.run")
// so the graph layer can narrow by the receiver's inferred type.
func cCallSites(decl *sitter.Node, src []byte) []astkit.CallSite {
	return collectCallSites(decl, src, callSpec{
		nodeTypes: []string{"call_expression", "new_expression"},
		calleeFn: func(call *sitter.Node, src []byte) string {
			if call.Type() == "new_expression" {
				if t := call.ChildByFieldName("type"); t != nil {
					return cTypeLastName(t, src)
				}
				return ""
			}
			fn := call.ChildByFieldName("function")
			if fn == nil {
				return ""
			}
			return cCalleeFromExpr(fn, src)
		},
	})
}

func cCalleeFromExpr(fn *sitter.Node, src []byte) string {
	switch fn.Type() {
	case "identifier":
		return fn.Content(src)
	case "field_expression":
		// obj.method / obj->method / a.b.method
		field := fn.ChildByFieldName("field")
		if field == nil {
			return ""
		}
		qual := cReceiverName(fn.ChildByFieldName("argument"), src)
		return joinQualified(qual, field.Content(src))
	case "qualified_identifier":
		// Ns::Class::method → qualifier "Class", name "method"
		name := fn.ChildByFieldName("name")
		if name == nil {
			return ""
		}
		if name.Type() == "qualified_identifier" {
			return cCalleeFromExpr(name, src)
		}
		qual := ""
		if scope := fn.ChildByFieldName("scope"); scope != nil {
			qual = cTypeLastName(scope, src)
		}
		return joinQualified(qual, cTypeLastName(name, src))
	case "template_function":
		// foo<T>(...) — the name child holds the identifier.
		if name := fn.ChildByFieldName("name"); name != nil {
			return cCalleeFromExpr(name, src)
		}
	case "parenthesized_expression":
		for i := 0; i < int(fn.ChildCount()); i++ {
			if c := fn.Child(i); c != nil && c.IsNamed() {
				return cCalleeFromExpr(c, src)
			}
		}
	}
	return ""
}

// cReceiverName reduces a member-call receiver to a bare qualifier:
// identifier → itself, this → "this", a->b / a.b → "b", call() → "call()".
func cReceiverName(obj *sitter.Node, src []byte) string {
	if obj == nil {
		return ""
	}
	switch obj.Type() {
	case "identifier":
		return obj.Content(src)
	case "this":
		return "this"
	case "field_expression":
		if f := obj.ChildByFieldName("field"); f != nil {
			return f.Content(src)
		}
	case "call_expression":
		if f := obj.ChildByFieldName("function"); f != nil {
			if n := cCalleeFromExpr(f, src); n != "" {
				return cLastSegment(n) + "()"
			}
		}
	}
	return ""
}

// cTypeLastName reduces a type/name node to its final identifier:
// Foo → "Foo", Ns::Foo → "Foo", Foo<T> → "Foo".
func cTypeLastName(n *sitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	switch n.Type() {
	case "type_identifier", "identifier", "field_identifier", "primitive_type":
		return n.Content(src)
	case "qualified_identifier", "template_type", "template_function", "scoped_type_identifier", "scoped_identifier":
		if name := n.ChildByFieldName("name"); name != nil {
			return cTypeLastName(name, src)
		}
	}
	return cLastSegment(strings.TrimSpace(n.Content(src)))
}

func cLastSegment(s string) string {
	if i := strings.IndexAny(s, "<("); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndex(s, "::"); i >= 0 {
		s = s[i+2:]
	}
	return strings.TrimSpace(s)
}

// cDeclaratorName walks nested declarator nodes (pointer_declarator,
// function_declarator, etc.) to extract the final identifier name.
func cDeclaratorName(n *sitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	switch n.Type() {
	case "identifier", "field_identifier":
		return n.Content(src)
	case "pointer_declarator", "function_declarator", "reference_declarator",
		"abstract_pointer_declarator", "qualified_identifier":
		for i := 0; i < int(n.ChildCount()); i++ {
			if name := cDeclaratorName(n.Child(i), src); name != "" {
				return name
			}
		}
	case "destructor_name": // C++ ~ClassName
		return n.Content(src)
	case "operator_name": // C++ operator overload
		return n.Content(src)
	case "operator_cast": // C++ conversion operator: `operator bool() const`
		if t := n.ChildByFieldName("type"); t != nil {
			return "operator " + strings.Join(strings.Fields(t.Content(src)), " ")
		}
	}
	return ""
}

func cDeclarationSyms(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string) []astkit.Symbol {
	// Pick up top-level variable/function declarations (e.g. extern declarations).
	var out []astkit.Symbol
	for i := 0; i < int(n.ChildCount()); i++ {
		child := n.Child(i)
		if child == nil {
			continue
		}
		if child.Type() == "function_declarator" || child.Type() == "operator_cast" {
			name := cDeclaratorName(child, src)
			if name == "" {
				continue
			}
			raw := n.Content(src)
			modifiers := cStorageModifiers(n, src)
			out = append(out, astkit.Symbol{
				Kind:          astkit.KindFunction,
				Name:          name,
				QualifiedName: name,
				Signature:     strings.TrimSpace(raw),
				Span:          internalast.NodeSpan(n),
				Exported:      !strings.HasPrefix(name, "_") && !cHasModifier(modifiers, "static"),
				Body:          raw,
				Modifiers:     modifiers,
				Annotations:   []string{"declaration"},
			})
		}
	}
	return out
}

// cTypedefSyms handles `typedef struct {...} Name` and similar typedef forms.
// The alias name lives in the child with field "declarator".
func cTypedefSyms(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string) []astkit.Symbol {
	declaratorNode := n.ChildByFieldName("declarator")
	if declaratorNode == nil {
		return nil
	}
	name := cTypedefName(declaratorNode, src)
	if name == "" {
		return nil
	}
	kind := astkit.KindType
	var modifiers []string
	typeNode := n.ChildByFieldName("type")
	if typeNode != nil {
		switch typeNode.Type() {
		case "struct_specifier", "union_specifier":
			kind = astkit.KindStruct
		case "enum_specifier":
			kind = astkit.KindEnum
		}
	}
	if kind == astkit.KindType && !cTypedefNameIsDirect(declaratorNode) {
		// `typedef int (*compare_fn)(const void *, const void *);` and array
		// typedefs were never indexed: the name sits below a function or
		// array declarator. New alias symbols are declaration-only.
		modifiers = []string{"type-alias"}
	}
	raw := n.Content(src)
	out := []astkit.Symbol{{
		Kind:          kind,
		Name:          name,
		QualifiedName: name,
		Signature:     internalast.FirstLineSig(n, src, internalast.IsAttributeSection),
		Span:          internalast.NodeSpan(n),
		Exported:      true,
		Body:          raw,
		Modifiers:     modifiers,
	}}
	// `typedef struct list { ... } list_t;` declares two names for one
	// type: code writes `struct list` as often as `list_t`, so the tag is a
	// symbol of its own with the members parented to it too.
	tag := ""
	if typeNode != nil && kind != astkit.KindType {
		if tn := typeNode.ChildByFieldName("name"); tn != nil && typeNode.ChildByFieldName("body") != nil {
			tag = tn.Content(src)
		}
	}
	if tag != "" && tag != name {
		out = append(out, astkit.Symbol{
			Kind: kind, Name: tag, QualifiedName: tag,
			Signature: internalast.FirstLineSig(n, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(n),
			Exported: true, Body: raw,
		})
	}
	switch {
	case kind == astkit.KindStruct && language == "c":
		out = append(out, cStructFields(typeNode, name, src)...)
		if tag != "" && tag != name {
			out = append(out, cStructFields(typeNode, tag, src)...)
		}
	case kind == astkit.KindEnum:
		parent := name
		if tag != "" {
			parent = tag
		}
		out = append(out, cEnumMembers(typeNode, parent, src)...)
	}
	return out
}

// cTypedefNameIsDirect reports the typedef shapes indexed before 2026-09-26
// (`T`, `*T`): the alias name is the declarator or its direct child.
func cTypedefNameIsDirect(d *sitter.Node) bool {
	if d.Type() == "type_identifier" {
		return true
	}
	for i := 0; i < int(d.ChildCount()); i++ {
		if c := d.Child(i); c != nil && c.Type() == "type_identifier" {
			return true
		}
	}
	return false
}

// cTypedefName unwraps the declarator of a typedef down to the alias name:
// `T`, `*PT`, `(*fn)(int)`, `arr[4]`.
func cTypedefName(d *sitter.Node, src []byte) string {
	for d != nil {
		switch d.Type() {
		case "type_identifier", "primitive_type":
			return d.Content(src)
		case "pointer_declarator", "array_declarator", "parenthesized_declarator",
			"function_declarator", "attributed_declarator", "reference_declarator":
			next := d.ChildByFieldName("declarator")
			if next == nil {
				for i := 0; i < int(d.NamedChildCount()); i++ {
					if c := d.NamedChild(i); c != nil && (strings.HasSuffix(c.Type(), "declarator") || c.Type() == "type_identifier") {
						next = c
						break
					}
				}
			}
			d = next
		default:
			return ""
		}
	}
	return ""
}

// cEnumMembers emits each enumerator of an enum_specifier as a KindConst
// parented to the enum (C `color.RED`, C++ `Color::Red` once Grove applies
// its separator). An anonymous enum's constants are parentless: in C they
// are file-scope names, found by their bare name either way.
func cEnumMembers(spec *sitter.Node, parent string, src []byte) []astkit.Symbol {
	if spec == nil {
		return nil
	}
	body := spec.ChildByFieldName("body")
	if body == nil {
		return nil
	}
	var out []astkit.Symbol
	for i := 0; i < int(body.NamedChildCount()); i++ {
		e := body.NamedChild(i)
		if e == nil || e.Type() != "enumerator" {
			continue
		}
		nameNode := e.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		name := nameNode.Content(src)
		raw := e.Content(src)
		out = append(out, astkit.Symbol{
			Kind: astkit.KindConst, Name: name, QualifiedName: name, ParentName: parent,
			Signature: strings.TrimSpace(raw), Span: internalast.NodeSpan(e),
			Exported: true, Body: raw, Modifiers: []string{"enum-constant"},
		})
	}
	return out
}

// cppAliasSym indexes `using X = T;` as a KindType alias, parented to its
// class when declared in one.
func cppAliasSym(n *sitter.Node, parent string, src []byte) *astkit.Symbol {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	return &astkit.Symbol{
		Kind: astkit.KindType, Name: name, QualifiedName: name, ParentName: parent,
		Signature: strings.TrimSpace(raw), Span: internalast.NodeSpan(n),
		Exported: true, Body: raw, Modifiers: []string{"type-alias"},
	}
}

// cFieldDeclSyms emits one KindField per declarator of a C/C++ struct, union
// or class member declaration. C and C++ were field-bearing languages with no
// members indexed (declaration-coverage test, 2026-09-26). A member function
// prototype (`int get() const;`) is a method, not a field, and is skipped; a
// function-pointer member (`int (*cb)(int);`) is data and is kept.
func cFieldDeclSyms(fd *sitter.Node, parent string, src []byte) []astkit.Symbol {
	typeNode := fd.ChildByFieldName("type")
	if typeNode == nil {
		return nil
	}
	typ := typeNode.Content(src)
	var out []astkit.Symbol
	for i := 0; i < int(fd.ChildCount()); i++ {
		if fd.FieldNameForChild(i) != "declarator" {
			continue
		}
		d := fd.Child(i)
		if d == nil {
			continue
		}
		if cDeclaresFunction(d) {
			continue
		}
		name := cFieldName(d, src)
		if name == "" {
			continue
		}
		out = append(out, astkit.Symbol{
			Kind:          astkit.KindField,
			Name:          name,
			QualifiedName: name,
			ParentName:    parent,
			Signature:     strings.TrimSpace(typ + " " + d.Content(src)),
			Span:          internalast.NodeSpan(fd),
			Exported:      true,
			Body:          fd.Content(src),
		})
	}
	return out
}

// cInnerDeclarator steps one declarator layer in. reference_declarator has no
// "declarator" field (tree-sitter-cpp), so fall back to its first named child.
func cInnerDeclarator(d *sitter.Node) *sitter.Node {
	if next := d.ChildByFieldName("declarator"); next != nil {
		return next
	}
	for i := 0; i < int(d.NamedChildCount()); i++ {
		if c := d.NamedChild(i); c != nil && (strings.HasSuffix(c.Type(), "declarator") || c.Type() == "field_identifier" || c.Type() == "identifier") {
			return c
		}
	}
	return nil
}

// cDeclaresFunction reports a declarator that names a function or method,
// including ones returning pointers or references (`json_t *json_null(void)`,
// `int *get();`). A function POINTER (`int (*cb)(int)`) is data: its
// function_declarator wraps a parenthesized declarator, not the name.
func cDeclaresFunction(d *sitter.Node) bool {
	for d != nil {
		switch d.Type() {
		case "pointer_declarator", "reference_declarator", "attributed_declarator":
			d = cInnerDeclarator(d)
		case "function_declarator":
			inner := d.ChildByFieldName("declarator")
			return inner == nil || inner.Type() != "parenthesized_declarator"
		default:
			return false
		}
	}
	return false
}

// cFieldName unwraps pointer, array, reference, parenthesized and
// function-pointer declarators down to the member's own name.
func cFieldName(n *sitter.Node, src []byte) string {
	for n != nil {
		switch n.Type() {
		case "field_identifier", "identifier":
			return n.Content(src)
		case "pointer_declarator", "array_declarator", "parenthesized_declarator",
			"reference_declarator", "function_declarator", "attributed_declarator":
			next := n.ChildByFieldName("declarator")
			if next == nil {
				for i := 0; i < int(n.NamedChildCount()); i++ {
					if c := n.NamedChild(i); c != nil && strings.HasSuffix(c.Type(), "declarator") || c != nil && c.Type() == "field_identifier" {
						next = c
						break
					}
				}
			}
			n = next
		default:
			return ""
		}
	}
	return ""
}

// cFileVarSyms indexes file- and namespace-scope variables (`static int
// count = 0;`, `const char *name;`), which C and C++ never indexed while Go's
// package-level vars were (declaration-coverage test, 2026-09-26). `extern`
// declarations are skipped: the definition elsewhere is the symbol, and
// indexing both would split its identity the way prototypes once did.
func cFileVarSyms(n *sitter.Node, src []byte) []astkit.Symbol {
	modifiers := cStorageModifiers(n, src)
	if cHasModifier(modifiers, "extern") {
		return nil
	}
	typeNode := n.ChildByFieldName("type")
	if typeNode == nil {
		return nil
	}
	var out []astkit.Symbol
	for i := 0; i < int(n.ChildCount()); i++ {
		if n.FieldNameForChild(i) != "declarator" {
			continue
		}
		d := n.Child(i)
		if d != nil && d.Type() == "init_declarator" {
			d = d.ChildByFieldName("declarator")
		}
		if d == nil || cDeclaresFunction(d) {
			continue
		}
		name := cFieldName(d, src)
		if name == "" {
			continue
		}
		raw := n.Content(src)
		out = append(out, astkit.Symbol{
			Kind: astkit.KindVariable, Name: name, QualifiedName: name,
			Signature: strings.TrimSpace(raw), Span: internalast.NodeSpan(n),
			Exported: !cHasModifier(modifiers, "static"), Body: raw, Modifiers: modifiers,
		})
	}
	return out
}

// cStructFields emits the members of a struct/union body parented to parent.
func cStructFields(specifier *sitter.Node, parent string, src []byte) []astkit.Symbol {
	if specifier == nil {
		return nil
	}
	body := specifier.ChildByFieldName("body")
	if body == nil || parent == "" {
		return nil
	}
	var out []astkit.Symbol
	for i := 0; i < int(body.NamedChildCount()); i++ {
		if fd := body.NamedChild(i); fd != nil && fd.Type() == "field_declaration" {
			out = append(out, cFieldDeclSyms(fd, parent, src)...)
			out = append(out, cNestedRecordSyms(fd, parent, ".", src)...)
		}
	}
	return out
}

// cNestedRecordSyms indexes the members of a struct/union/enum written
// inline in a member declaration. An anonymous record with no declarator
// (C11 `union { int i; float f; };`) contributes its members to the
// enclosing record; `struct { int a; } inner;` parents them to
// parent+sep+"inner". A named C record (`struct pos { int x; } at;`) is a
// file-scope tag: it becomes a struct of its own. Enumerators are file-scope
// in C and parented to their enum. C++ class bodies handle nested types in
// cppClassSym; this covers the C shapes.
func cNestedRecordSyms(fd *sitter.Node, parent, sep string, src []byte) []astkit.Symbol {
	spec := fd.ChildByFieldName("type")
	if spec == nil || spec.ChildByFieldName("body") == nil {
		return nil
	}
	switch spec.Type() {
	case "struct_specifier", "union_specifier":
	case "enum_specifier":
		enumParent := ""
		if nameNode := spec.ChildByFieldName("name"); nameNode != nil {
			enumParent = nameNode.Content(src)
		}
		return cEnumMembers(spec, enumParent, src)
	default:
		return nil
	}
	if nameNode := spec.ChildByFieldName("name"); nameNode != nil {
		tag := nameNode.Content(src)
		raw := spec.Content(src)
		out := []astkit.Symbol{{
			Kind: astkit.KindStruct, Name: tag, QualifiedName: tag,
			Signature: internalast.FirstLineSig(spec, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(spec),
			Exported: true, Body: raw,
		}}
		return append(out, cStructFields(spec, tag, src)...)
	}
	var names []string
	for i := 0; i < int(fd.ChildCount()); i++ {
		if fd.FieldNameForChild(i) != "declarator" {
			continue
		}
		if name := cFieldName(fd.Child(i), src); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return cStructFields(spec, parent, src)
	}
	var out []astkit.Symbol
	for _, name := range names {
		for _, sym := range cStructFields(spec, parent+sep+name, src) {
			out = append(out, sym)
		}
	}
	return out
}

func cTaggedTypeSym(n *sitter.Node, kind astkit.SymbolKind, filePath, blobSHA, language string, src []byte, imports []string) *astkit.Symbol {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	return &astkit.Symbol{
		Kind:          kind,
		Name:          name,
		QualifiedName: name,
		Signature:     internalast.FirstLineSig(n, src, internalast.IsAttributeSection),
		Span:          internalast.NodeSpan(n),
		Exported:      true,
		Body:          raw,
	}
}

func cppClassSym(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string) []astkit.Symbol {
	return cppClassSymIn(n, "", filePath, blobSHA, language, src, imports)
}

// cppClassSymIn extracts a class and its members; owner is the enclosing
// class path ("Outer" or "Outer::Mid") for a nested type, "" otherwise.
// Members are parented to the full path so `Box::Node::val` stays distinct
// from a top-level `Node::val`.
func cppClassSymIn(n *sitter.Node, owner, filePath, blobSHA, language string, src []byte, imports []string) []astkit.Symbol {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	simpleName := nameNode.Content(src)
	if nameNode.Type() == "template_type" {
		// `template<> struct hash<Foo>` / partial specializations: the
		// template's own name. The argument list (often multi-line
		// enable_if_t<...>) made names no lookup could spell and leaked
		// into every member's owner path.
		if inner := nameNode.ChildByFieldName("name"); inner != nil {
			simpleName = inner.Content(src)
		}
	}
	className := simpleName
	if owner != "" {
		className = owner + "::" + simpleName
	}
	raw := n.Content(src)
	kind := astkit.KindClass
	switch n.Type() {
	case "struct_specifier":
		kind = astkit.KindStruct
	case "union_specifier":
		kind = astkit.KindStruct
	}
	out := []astkit.Symbol{{
		Kind:          kind,
		Name:          simpleName,
		QualifiedName: simpleName,
		ParentName:    owner,
		Signature:     internalast.SignatureBeforeBody(n, src),
		Span:          internalast.NodeSpan(n),
		Exported:      true,
		Body:          raw,
	}}
	// Extract member functions from the class body.
	body := n.ChildByFieldName("body")
	if body == nil {
		return out
	}
	access := "private"
	if kind == astkit.KindStruct {
		access = "public"
	}
	for i := 0; i < int(body.ChildCount()); i++ {
		child := body.Child(i)
		if child == nil {
			continue
		}
		if child.Type() == "access_specifier" {
			if declared := strings.TrimSuffix(strings.TrimSpace(child.Content(src)), ":"); declared == "public" || declared == "private" || declared == "protected" {
				access = declared
			}
			continue
		}
		if child.Type() == "function_definition" {
			if sym := cFuncSym(child, filePath, blobSHA, language, src, imports, className); sym != nil {
				cppSetMemberAccess(sym, access)
				out = append(out, *sym)
			}
			continue
		}
		if child.Type() == "template_declaration" {
			// `template <typename U> U convert() const { ... }` and member
			// class templates.
			for j := 0; j < int(child.NamedChildCount()); j++ {
				inner := child.NamedChild(j)
				if inner == nil {
					continue
				}
				switch inner.Type() {
				case "function_definition":
					if sym := cFuncSym(inner, filePath, blobSHA, language, src, imports, className); sym != nil {
						cppSetMemberAccess(sym, access)
						out = append(out, *sym)
					}
				case "class_specifier", "struct_specifier", "union_specifier":
					for _, sym := range cppClassSymIn(inner, className, filePath, blobSHA, language, src, imports) {
						if sym.ParentName == className {
							cppSetMemberAccess(&sym, access)
						}
						out = append(out, sym)
					}
				case "alias_declaration":
					if sym := cppAliasSym(inner, className, src); sym != nil {
						cppSetMemberAccess(sym, access)
						out = append(out, *sym)
					}
				case "friend_declaration":
					out = append(out, cppFriendFuncs(inner, filePath, blobSHA, language, src, imports)...)
				case "declaration", "field_declaration":
					for _, sym := range cppMemberPrototypes(inner, className, src) {
						cppSetMemberAccess(&sym, access)
						out = append(out, sym)
					}
				}
			}
			continue
		}
		if child.Type() == "friend_declaration" {
			out = append(out, cppFriendFuncs(child, filePath, blobSHA, language, src, imports)...)
			continue
		}
		if child.Type() == "alias_declaration" {
			if sym := cppAliasSym(child, className, src); sym != nil {
				cppSetMemberAccess(sym, access)
				out = append(out, *sym)
			}
			continue
		}
		if child.Type() == "type_definition" {
			for _, sym := range cTypedefSyms(child, filePath, blobSHA, language, src, imports) {
				if sym.ParentName == "" {
					sym.ParentName = className
				}
				if sym.Kind == astkit.KindType && !cHasModifier(sym.Modifiers, "type-alias") {
					sym.Modifiers = append(sym.Modifiers, "type-alias")
				}
				cppSetMemberAccess(&sym, access)
				out = append(out, sym)
			}
			continue
		}
		if child.Type() == "field_declaration" {
			for _, sym := range cFieldDeclSyms(child, className, src) {
				sym.QualifiedName = className + "." + sym.Name
				cppSetMemberAccess(&sym, access)
				out = append(out, sym)
			}
			out = append(out, cppNestedTypeSyms(child, className, access, filePath, blobSHA, language, src, imports)...)
		}
		if child.Type() == "field_declaration" || child.Type() == "declaration" {
			for _, sym := range cppMemberPrototypes(child, className, src) {
				cppSetMemberAccess(&sym, access)
				out = append(out, sym)
			}
		}
	}
	return out
}

// cppFriendFuncs emits a function defined inline in a friend declaration
// (`friend bool operator==(const A&, const A&) { ... }`) as the free
// function it is. Friend prototypes and `friend class B;` declare nothing
// of the class's own.
func cppFriendFuncs(fd *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	for i := 0; i < int(fd.NamedChildCount()); i++ {
		def := fd.NamedChild(i)
		if def == nil || def.Type() != "function_definition" {
			continue
		}
		if sym := cFuncSym(def, filePath, blobSHA, language, src, imports, ""); sym != nil {
			sym.Modifiers = append(sym.Modifiers, "friend")
			out = append(out, *sym)
		}
	}
	return out
}

// cppMemberPrototypes emits a method (or constructor) per function
// declarator of a member declaration, including ones returning a pointer
// or reference (`static Impl& instance();`, `T* data();`) and conversion
// operators. Inside a class body these are always members; the C
// file-scope rule that skips pointer-returning prototypes does not apply.
func cppMemberPrototypes(decl *sitter.Node, className string, src []byte) []astkit.Symbol {
	ownerName := className
	if i := strings.LastIndex(ownerName, "::"); i >= 0 {
		ownerName = ownerName[i+2:]
	}
	var out []astkit.Symbol
	for i := 0; i < int(decl.ChildCount()); i++ {
		child := decl.Child(i)
		if child == nil {
			continue
		}
		if decl.FieldNameForChild(i) != "declarator" && child.Type() != "function_declarator" && child.Type() != "operator_cast" {
			continue
		}
		if child.Type() != "operator_cast" && !cDeclaresFunction(child) {
			continue
		}
		name := cDeclaratorName(child, src)
		if name == "" {
			continue
		}
		raw := decl.Content(src)
		kind := astkit.KindMethod
		if name == ownerName {
			kind = astkit.KindConstructor
		}
		out = append(out, astkit.Symbol{
			Kind:          kind,
			Name:          name,
			QualifiedName: className + "." + name,
			ParentName:    className,
			Signature:     strings.TrimSpace(raw),
			Span:          internalast.NodeSpan(decl),
			Exported:      !strings.HasPrefix(name, "_"),
			Body:          raw,
			Modifiers:     cStorageModifiers(decl, src),
			Annotations:   []string{"declaration"},
		})
	}
	return out
}

// cppNestedTypeSyms indexes a type defined inside a class body
// (`struct Node { int val; };`, `enum class Kind { A };`) with its members,
// parented to the enclosing class path. An anonymous union/struct member
// (`union { int i; float f; };`) contributes its fields to the class; with a
// declarator (`struct { int a; } inner;`) they are parented to Class::inner.
func cppNestedTypeSyms(fd *sitter.Node, className, access, filePath, blobSHA, language string, src []byte, imports []string) []astkit.Symbol {
	spec := fd.ChildByFieldName("type")
	if spec == nil || spec.ChildByFieldName("body") == nil {
		return nil
	}
	var out []astkit.Symbol
	switch spec.Type() {
	case "class_specifier", "struct_specifier", "union_specifier":
		if spec.ChildByFieldName("name") != nil {
			for _, sym := range cppClassSymIn(spec, className, filePath, blobSHA, language, src, imports) {
				if sym.ParentName == className {
					cppSetMemberAccess(&sym, access)
				}
				out = append(out, sym)
			}
			return out
		}
		var names []string
		for i := 0; i < int(fd.ChildCount()); i++ {
			if fd.FieldNameForChild(i) == "declarator" {
				if name := cFieldName(fd.Child(i), src); name != "" {
					names = append(names, name)
				}
			}
		}
		parents := []string{className}
		if len(names) > 0 {
			parents = parents[:0]
			for _, name := range names {
				parents = append(parents, className+"::"+name)
			}
		}
		body := spec.ChildByFieldName("body")
		for _, parent := range parents {
			for i := 0; i < int(body.NamedChildCount()); i++ {
				inner := body.NamedChild(i)
				if inner == nil || inner.Type() != "field_declaration" {
					continue
				}
				for _, sym := range cFieldDeclSyms(inner, parent, src) {
					cppSetMemberAccess(&sym, access)
					out = append(out, sym)
				}
				out = append(out, cppNestedTypeSyms(inner, parent, access, filePath, blobSHA, language, src, imports)...)
			}
		}
	case "enum_specifier":
		nameNode := spec.ChildByFieldName("name")
		if nameNode == nil {
			// An unscoped anonymous enum's constants are class members.
			for _, sym := range cEnumMembers(spec, className, src) {
				cppSetMemberAccess(&sym, access)
				out = append(out, sym)
			}
			return out
		}
		raw := spec.Content(src)
		enum := astkit.Symbol{
			Kind: astkit.KindEnum, Name: nameNode.Content(src), QualifiedName: nameNode.Content(src),
			ParentName: className, Signature: internalast.FirstLineSig(spec, src, internalast.IsAttributeSection),
			Span: internalast.NodeSpan(spec), Exported: true, Body: raw,
		}
		cppSetMemberAccess(&enum, access)
		out = append(out, enum)
		for _, sym := range cEnumMembers(spec, className+"::"+enum.Name, src) {
			cppSetMemberAccess(&sym, access)
			out = append(out, sym)
		}
	}
	return out
}

func cppSetMemberAccess(sym *astkit.Symbol, access string) {
	sym.Exported = access == "public"
	for _, modifier := range sym.Modifiers {
		if modifier == "public" || modifier == "private" || modifier == "protected" {
			return
		}
	}
	sym.Modifiers = append(sym.Modifiers, access)
}

func cppApplyDeclaredVisibility(symbols []astkit.Symbol) {
	type visibility struct {
		exported  bool
		modifiers []string
	}
	declared := map[string]visibility{}
	for i := range symbols {
		if symbols[i].Kind != astkit.KindMethod {
			continue
		}
		for _, modifier := range symbols[i].Modifiers {
			if modifier == "public" || modifier == "private" || modifier == "protected" {
				declared[symbols[i].QualifiedName] = visibility{symbols[i].Exported, append([]string(nil), symbols[i].Modifiers...)}
				break
			}
		}
	}
	for i := range symbols {
		visibility, ok := declared[symbols[i].QualifiedName]
		if !ok {
			continue
		}
		symbols[i].Exported = visibility.exported
		symbols[i].Modifiers = append([]string(nil), visibility.modifiers...)
	}
}

func cppNamespaceSym(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string) *astkit.Symbol {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	return &astkit.Symbol{
		Kind:          astkit.KindNamespace,
		Name:          name,
		QualifiedName: name,
		Signature:     internalast.FirstLineSig(n, src, internalast.IsAttributeSection),
		Span:          internalast.NodeSpan(n),
		Exported:      true,
		Body:          raw,
	}
}

func cppTemplateDecl(n *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string) []astkit.Symbol {
	// template<...> function_definition | class_specifier
	for i := 0; i < int(n.ChildCount()); i++ {
		child := n.Child(i)
		if child == nil {
			continue
		}
		switch child.Type() {
		case "function_definition":
			if sym := cFuncSym(child, filePath, blobSHA, language, src, imports, ""); sym != nil {
				return []astkit.Symbol{*sym}
			}
		case "class_specifier", "struct_specifier":
			return cppClassSym(child, filePath, blobSHA, language, src, imports)
		case "alias_declaration":
			if sym := cppAliasSym(child, "", src); sym != nil {
				return []astkit.Symbol{*sym}
			}
		}
	}
	return nil
}

// ─── C# ───────────────────────────────────────────────────────────────────────

func extractCSharpNodes(root *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	csVisit(root, filePath, blobSHA, src, imports, "", false, &out)
	if top := csTopLevelSymbol(root, src); top != nil {
		out = append(out, *top)
	}
	return out
}

func csTopLevelSymbol(root *sitter.Node, src []byte) *astkit.Symbol {
	var sites []astkit.CallSite
	start, end := 0, 0
	for i := 0; i < int(root.ChildCount()); i++ {
		n := root.Child(i)
		if n == nil || n.Type() != "global_statement" || internalast.FindChildByType(n, "local_function_statement") != nil {
			continue
		}
		if start == 0 {
			start = int(n.StartPoint().Row) + 1
		}
		end = int(n.EndPoint().Row) + 1
		sites = append(sites, csCallSites(n, src)...)
	}
	if start == 0 {
		return nil
	}
	return &astkit.Symbol{
		Kind: astkit.KindFunction, Name: "<top-level>", QualifiedName: "<top-level>",
		Signature: "<top-level>", Span: astkit.LineRange{Start: start, End: end},
		Body: string(src), CallSites: sites,
	}
}

func csVisit(node *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, parentInterface bool, out *[]astkit.Symbol) {
	for i := 0; i < int(node.ChildCount()); i++ {
		n := node.Child(i)
		if n == nil {
			continue
		}
		switch n.Type() {
		case "namespace_declaration":
			nameNode := n.ChildByFieldName("name")
			if nameNode == nil {
				break
			}
			nsName := nameNode.Content(src)
			raw := n.Content(src)
			*out = append(*out, astkit.Symbol{
				Kind:          astkit.KindNamespace,
				Name:          nsName,
				QualifiedName: nsName,
				Signature:     internalast.FirstLineSig(n, src, internalast.IsAttributeSection),
				Span:          internalast.NodeSpan(n),
				Exported:      true,
				Body:          raw,
			})
			if body := n.ChildByFieldName("body"); body != nil {
				csVisit(body, filePath, blobSHA, src, imports, "", false, out)
			}
		case "class_declaration":
			csTypeDecl(n, astkit.KindClass, filePath, blobSHA, src, imports, parentClass, out)
		case "record_declaration":
			kind := astkit.KindClass
			// `record struct` carries an anonymous `struct` keyword token;
			// text matching also hit "record struct" in a string argument.
			if internalast.FindChildByType(n, "struct") != nil {
				kind = astkit.KindStruct
			}
			csTypeDecl(n, kind, filePath, blobSHA, src, imports, parentClass, out)
		case "struct_declaration":
			csTypeDecl(n, astkit.KindStruct, filePath, blobSHA, src, imports, parentClass, out)
		case "interface_declaration":
			csTypeDecl(n, astkit.KindInterface, filePath, blobSHA, src, imports, parentClass, out)
		case "enum_declaration":
			csTypeDecl(n, astkit.KindEnum, filePath, blobSHA, src, imports, parentClass, out)
		case "method_declaration", "constructor_declaration", "destructor_declaration",
			"operator_declaration", "conversion_operator_declaration":
			csMethodDecl(n, filePath, blobSHA, src, imports, parentClass, out)
		case "delegate_declaration":
			csDelegateDecl(n, src, parentClass, out)
		case "enum_member_declaration":
			csEnumMemberDecl(n, src, parentClass, out)
		case "event_field_declaration":
			csFieldDecl(n, filePath, blobSHA, src, imports, parentClass, out)
		case "event_declaration":
			csEventDecl(n, src, parentClass, out)
		case "global_statement":
			csVisit(n, filePath, blobSHA, src, imports, parentClass, parentInterface, out)
		case "local_function_statement":
			csMethodDecl(n, filePath, blobSHA, src, imports, parentClass, out)
		case "property_declaration":
			csPropertyDecl(n, filePath, blobSHA, src, imports, parentClass, parentInterface, out)
		case "indexer_declaration":
			csIndexerDecl(n, filePath, blobSHA, src, imports, parentClass, out)
		case "field_declaration":
			csFieldDecl(n, filePath, blobSHA, src, imports, parentClass, out)
		case "file_scoped_namespace_declaration":
			// `namespace Foo;` (C# 10): declarations follow as siblings in
			// the same node, sharing this namespace.
			csVisit(n, filePath, blobSHA, src, imports, parentClass, parentInterface, out)
		case "preproc_if", "preproc_elif", "preproc_else":
			// Multi-target code lives inside #if/#elif/#else blocks; the
			// grammar nests the conditional declarations as children. Not
			// descending hides whole files (Newtonsoft wraps every file in
			// `#if !(PORTABLE || ...)`) — the C# analog of Rust's mod_item.
			// All branches are visited so a symbol guarded by any target is
			// found; the oracle's chosen branch is always a subset.
			csVisit(n, filePath, blobSHA, src, imports, parentClass, parentInterface, out)
		}
	}
}

func csTypeDecl(n *sitter.Node, kind astkit.SymbolKind, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	modifiers := csModifiers(n, src)
	*out = append(*out, astkit.Symbol{
		Kind:           kind,
		Name:           name,
		QualifiedName:  qualJoin(parentClass, name),
		Signature:      internalast.SignatureBeforeBody(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       csIsExported(modifiers),
		Body:           raw,
		ParentName:     qualLast(parentClass),
		Modifiers:      modifiers,
		TypeParameters: csTypeParams(n, src),
		Annotations:    csAttributes(n, src),
	})
	if n.Type() == "record_declaration" {
		csRecordParameters(n, src, qualJoin(parentClass, name), out)
	}
	if body := n.ChildByFieldName("body"); body != nil {
		csVisit(body, filePath, blobSHA, src, imports, qualJoin(parentClass, name), kind == astkit.KindInterface, out)
	}
}

// csRecordParameters emits a positional record's parameters
// (`record Person(string First, string Last)`) as the properties the
// compiler generates for them: fields Person.First and Person.Last.
func csRecordParameters(n *sitter.Node, src []byte, recordName string, out *[]astkit.Symbol) {
	params := internalast.FindChildByType(n, "parameter_list")
	if params == nil {
		return
	}
	for i := 0; i < int(params.NamedChildCount()); i++ {
		p := params.NamedChild(i)
		if p == nil || p.Type() != "parameter" {
			continue
		}
		nameNode := p.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		name := nameNode.Content(src)
		raw := p.Content(src)
		*out = append(*out, astkit.Symbol{
			Kind: astkit.KindField, Name: name, QualifiedName: qualJoin(recordName, name),
			Signature: strings.Join(strings.Fields(raw), " "), Span: internalast.NodeSpan(p),
			Exported: true, Body: raw, ParentName: qualLast(recordName), Annotations: csAttributes(p, src),
		})
	}
}

// csEnumMemberDecl emits an enum member (`Fast` / `Slow = 2`) as a const
// under its enum: Mode.Fast.
func csEnumMemberDecl(n *sitter.Node, src []byte, parentClass string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil || parentClass == "" {
		return
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindConst, Name: name, QualifiedName: qualJoin(parentClass, name),
		Signature: strings.Join(strings.Fields(raw), " "), Span: internalast.NodeSpan(n),
		Exported: true, Body: raw, ParentName: qualLast(parentClass), Annotations: csAttributes(n, src),
	})
}

// csDelegateDecl emits `delegate void Notify(string msg);` as a type: a
// delegate declares a named function type, used like any other type name.
func csDelegateDecl(n *sitter.Node, src []byte, parentClass string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	modifiers := csModifiers(n, src)
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindType, Name: name, QualifiedName: qualJoin(parentClass, name),
		Signature: strings.TrimSuffix(strings.Join(strings.Fields(raw), " "), ";"), Span: internalast.NodeSpan(n),
		Exported: csIsExported(modifiers), Body: raw, ParentName: qualLast(parentClass), Modifiers: modifiers,
		TypeParameters: csTypeParams(n, src), Annotations: csAttributes(n, src),
	})
}

// csEventDecl emits an accessor-bodied event
// (`event EventHandler Changed { add {..} remove {..} }`) as a field with an
// "event" modifier, the same shape as a field-like event.
func csEventDecl(n *sitter.Node, src []byte, parentClass string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	modifiers := append(csModifiers(n, src), "event")
	// Attribute sections and comments are cut first: a `{` inside
	// `[X("{")]` ended the signature early.
	sig := internalast.HeaderText(n, src, n.StartByte(), n.EndByte(), internalast.IsAttributeSection)
	if i := strings.IndexByte(sig, '{'); i >= 0 {
		sig = sig[:i]
	}
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindField, Name: name, QualifiedName: qualJoin(parentClass, name),
		Signature: strings.Join(strings.Fields(sig), " "), Span: internalast.NodeSpan(n),
		Exported: csIsExported(modifiers), Body: raw, ParentName: qualLast(parentClass),
		Modifiers: modifiers, Annotations: csAttributes(n, src), CallSites: csCallSites(n, src),
	})
}

// csOperatorName names an operator overload the way it is written:
// `operator +`, `implicit operator int`, `explicit operator Store`.
func csOperatorName(n *sitter.Node, src []byte) string {
	switch n.Type() {
	case "operator_declaration":
		if op := n.ChildByFieldName("operator"); op != nil {
			return "operator " + op.Content(src)
		}
	case "conversion_operator_declaration":
		direction := ""
		for i := 0; i < int(n.ChildCount()); i++ {
			if c := n.Child(i); c != nil && (c.Type() == "implicit" || c.Type() == "explicit") {
				direction = c.Type() + " "
			}
		}
		if t := n.ChildByFieldName("type"); t != nil {
			return direction + "operator " + strings.Join(strings.Fields(t.Content(src)), " ")
		}
	}
	return ""
}

func csMethodDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	name := csOperatorName(n, src)
	if name == "" {
		nameNode := n.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		name = nameNode.Content(src)
	}
	if n.Type() == "destructor_declaration" {
		// The finalizer ~Store is not the constructor Store: a distinct name
		// keeps `lookup Store.Store` from returning the finalizer's body.
		name = "~" + name
	}
	raw := n.Content(src)
	modifiers := csModifiers(n, src)
	kind := astkit.KindMethod
	if parentClass == "" {
		kind = astkit.KindFunction
	} else if n.Type() == "constructor_declaration" {
		kind = astkit.KindConstructor
	}
	sites := csCallSites(n, src)
	if n.Type() == "constructor_declaration" {
		sites = append(sites, csConstructorInitializerSites(n, src, parentClass)...)
	}
	*out = append(*out, astkit.Symbol{
		Kind:           kind,
		Name:           name,
		QualifiedName:  qualJoin(parentClass, name),
		Signature:      funcSig(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       csIsExported(modifiers),
		Body:           raw,
		ParentName:     qualLast(parentClass),
		Modifiers:      modifiers,
		TypeParameters: csTypeParams(n, src),
		Annotations:    csAttributes(n, src),
		CallSites:      sites,
	})
}

func csConstructorInitializerSites(n *sitter.Node, src []byte, parentClass string) []astkit.CallSite {
	for i := 0; i < int(n.ChildCount()); i++ {
		child := n.Child(i)
		if child == nil || child.Type() != "constructor_initializer" {
			continue
		}
		raw := strings.TrimSpace(child.Content(src))
		callee := ""
		switch {
		case strings.HasPrefix(raw, ": base"):
			callee = "super()"
		case strings.HasPrefix(raw, ": this"):
			callee = qualLast(parentClass)
		}
		if callee == "" {
			return nil
		}
		argc := 0
		if args := internalast.FindChildByType(child, "argument_list"); args != nil {
			argc = int(args.NamedChildCount())
		}
		return []astkit.CallSite{{Callee: callee, Line: int(child.StartPoint().Row) + 1, Argc: argc}}
	}
	return nil
}

// csCallSites extracts invocation and object-creation call sites from a C#
// method/constructor declaration. Member-access calls keep their receiver's
// last segment as a qualifier (repo.Save → "repo.Save"); object creation
// resolves to the constructed type's name (new Repo() → "Repo", matching the
// constructor symbol Grove records). The whole declaration is walked so
// expression-bodied members (=> Expr) and lambda bodies are covered, with
// lambda calls attributed to the enclosing method as Grove expects.
// csCallIsGeneric reports whether a C# call supplies explicit type arguments,
// i.e. the invoked method name (or constructed type) is a generic_name:
// DeserializeObject<T>(...) or new List<T>(). The grammar drops the <...> when
// the callee reduces to a bare name, so this is the only surviving signal that
// splits a generic overload from its same-arity non-generic sibling.
func csCallIsGeneric(call *sitter.Node, src []byte) bool {
	if call.Type() == "object_creation_expression" {
		t := call.ChildByFieldName("type")
		return t != nil && t.Type() == "generic_name"
	}
	fn := call.ChildByFieldName("function")
	if fn == nil {
		return false
	}
	switch fn.Type() {
	case "generic_name":
		return true
	case "member_access_expression":
		name := fn.ChildByFieldName("name")
		return name != nil && name.Type() == "generic_name"
	}
	return false
}

func csCallSites(decl *sitter.Node, src []byte) []astkit.CallSite {
	return collectCallSites(decl, src, callSpec{
		nodeTypes: []string{"invocation_expression", "object_creation_expression"},
		genericFn: csCallIsGeneric,
		calleeFn: func(call *sitter.Node, src []byte) string {
			if call.Type() == "object_creation_expression" {
				return csTypeLastName(call.ChildByFieldName("type"), src)
			}
			fn := call.ChildByFieldName("function")
			if fn == nil {
				return ""
			}
			switch fn.Type() {
			case "identifier":
				return fn.Content(src)
			case "generic_name":
				return csGenericBaseName(fn, src)
			case "member_access_expression":
				nameNode := fn.ChildByFieldName("name")
				if nameNode == nil {
					return ""
				}
				method := csNameToken(nameNode, src)
				if method == "" {
					return ""
				}
				recv := csUnwrapReceiver(fn.ChildByFieldName("expression"), src)
				qual := qualifierName(recv, src,
					// tree-sitter-c-sharp names the receiver keywords plainly
					// ("this", "base"); the *_expression spellings matched
					// nothing, so base.WriteValue(v) arrived as a bare
					// WriteValue and bound the caller's own overload family.
					// predefined_type: `string.Join(...)` is a static call on
					// the runtime's String, never a bare Join.
					[]string{"identifier", "this", "base", "this_expression", "base_expression", "predefined_type"},
					map[string]string{"member_access_expression": "name"},
					map[string]string{
						"invocation_expression":      "function",
						"object_creation_expression": "type",
					})
				if qual == "" {
					qual = csTypedReceiver(recv, src)
				}
				if qual == "" && recv != nil {
					// A receiver no name describes (o["x"].Children(),
					// (a ?? b).M()): untyped, but never a bare call.
					qual = "<expr>"
				}
				return joinQualified(qual, method)
			case "conditional_access_expression":
				// `a?.M()`: the function is the conditional access itself,
				// its condition the receiver and its member binding the name
				// (JProperty: ((JObject?)Parent)?.Changed(this)).
				var nameNode *sitter.Node
				for i := 0; i < int(fn.NamedChildCount()); i++ {
					if c := fn.NamedChild(i); c != nil && c.Type() == "member_binding_expression" {
						nameNode = c.ChildByFieldName("name")
					}
				}
				if nameNode == nil {
					return ""
				}
				method := csNameToken(nameNode, src)
				recv := fn.ChildByFieldName("condition")
				recv = csUnwrapReceiver(recv, src)
				qual := qualifierName(recv, src,
					[]string{"identifier", "this", "base", "this_expression", "base_expression", "predefined_type"},
					map[string]string{"member_access_expression": "name"},
					map[string]string{
						"invocation_expression":      "function",
						"object_creation_expression": "type",
					})
				if qual == "" {
					qual = csTypedReceiver(recv, src)
				}
				if qual == "" && recv != nil {
					qual = "<expr>"
				}
				return joinQualified(qual, method)
			}
			return ""
		},
	})
}

// csUnwrapReceiver strips the null-forgiving `x!` from a receiver.
func csUnwrapReceiver(recv *sitter.Node, src []byte) *sitter.Node {
	for recv != nil && recv.Type() == "postfix_unary_expression" && recv.NamedChildCount() == 1 &&
		strings.HasSuffix(strings.TrimSpace(string(recv.Content(src))), "!") {
		recv = recv.NamedChild(0)
	}
	return recv
}

// csTypedReceiver names the static type of a receiver qualifierName cannot
// reduce to an identifier, so the call does not arrive bare (a bare C# call
// means implicit `this`): a string literal or interpolation is a `string`
// (`"{0}".FormatWith(..)` binds the string extension), a cast names the
// cast type (`((ICollection<JToken>)a).CopyTo(..)`). Returns "" otherwise.
func csTypedReceiver(recv *sitter.Node, src []byte) string {
	if recv == nil {
		return ""
	}
	switch recv.Type() {
	case "string_literal", "verbatim_string_literal", "interpolated_string_expression", "raw_string_literal":
		return "string"
	case "character_literal":
		return "char"
	case "boolean_literal":
		return "bool"
	case "parenthesized_expression":
		for i := 0; i < int(recv.NamedChildCount()); i++ {
			inner := recv.NamedChild(i)
			if inner != nil && inner.Type() == "cast_expression" {
				return csTypeLastName(inner.ChildByFieldName("type"), src)
			}
		}
	case "element_access_expression":
		// `o["x"].Children()` / `a[0].Replace(..)`: the receiver is an
		// element of `o` — written "o[]", which Grove types by o's
		// indexer or array element type.
		base := recv.ChildByFieldName("expression")
		if base == nil && recv.NamedChildCount() > 0 {
			base = recv.NamedChild(0)
		}
		if base != nil {
			switch base.Type() {
			case "identifier", "this":
				return base.Content(src) + "[]"
			case "member_access_expression":
				if name := base.ChildByFieldName("name"); name != nil {
					return csNameToken(name, src) + "[]"
				}
			case "element_access_expression":
				// rss["channel"]["item"].Children(): one "[]" per level.
				if inner := csTypedReceiver(base, src); inner != "" {
					return inner + "[]"
				}
			}
		}
	}
	return ""
}

// csNameToken reduces a member-access name (identifier or generic_name) to
// its bare identifier.
func csNameToken(n *sitter.Node, src []byte) string {
	if n.Type() == "generic_name" {
		return csGenericBaseName(n, src)
	}
	return n.Content(src)
}

// csGenericBaseName returns the identifier of a generic_name (Method<T> → Method).
func csGenericBaseName(n *sitter.Node, src []byte) string {
	for i := 0; i < int(n.ChildCount()); i++ {
		if c := n.Child(i); c != nil && c.Type() == "identifier" {
			return c.Content(src)
		}
	}
	return ""
}

// csTypeLastName reduces a C# type node to its final identifier:
// Repo → "Repo", Foo.Bar.Repo → "Repo", List<T> → "List", Repo? → "Repo".
func csTypeLastName(n *sitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	switch n.Type() {
	case "identifier":
		return n.Content(src)
	case "generic_name":
		return csGenericBaseName(n, src)
	case "qualified_name":
		if name := n.ChildByFieldName("name"); name != nil {
			return csTypeLastName(name, src)
		}
	case "nullable_type", "array_type":
		if t := n.ChildByFieldName("type"); t != nil {
			return csTypeLastName(t, src)
		}
	}
	// Fallback: last dotted segment of the raw text.
	text := strings.TrimSpace(n.Content(src))
	if i := strings.IndexAny(text, "<?["); i >= 0 {
		text = text[:i]
	}
	if i := strings.LastIndexByte(text, '.'); i >= 0 {
		text = text[i+1:]
	}
	return strings.TrimSpace(text)
}

// csIndexerDecl emits `public JToken this[string key] { get; set; }` as a
// field named "this[]" whose Signature carries the element type, so an
// element-access receiver (`o["x"].Children()`) can be typed by the
// receiver's indexer.
func csIndexerDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	raw := n.Content(src)
	sig := internalast.HeaderText(n, src, n.StartByte(), n.EndByte(), internalast.IsAttributeSection)
	if i := strings.IndexByte(sig, '{'); i >= 0 {
		sig = sig[:i]
	}
	if i := strings.Index(sig, "=>"); i >= 0 {
		sig = sig[:i]
	}
	modifiers := csModifiers(n, src)
	*out = append(*out, astkit.Symbol{
		Kind:          astkit.KindField,
		Name:          "this[]",
		QualifiedName: qualJoin(parentClass, "this[]"),
		Signature:     strings.Join(strings.Fields(sig), " "),
		Span:          internalast.NodeSpan(n),
		Exported:      csIsExported(modifiers),
		Body:          raw,
		ParentName:    qualLast(parentClass),
		Modifiers:     modifiers,
		Annotations:   csAttributes(n, src),
	})
}

func csPropertyDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, parentInterface bool, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	modifiers := csModifiers(n, src)
	kind := astkit.KindField
	if parentInterface {
		kind = astkit.KindMethod
	}
	*out = append(*out, astkit.Symbol{
		Kind:          kind,
		Name:          name,
		QualifiedName: qualJoin(parentClass, name),
		Signature:     internalast.FirstLineSig(n, src, internalast.IsAttributeSection),
		Span:          internalast.NodeSpan(n),
		Exported:      csIsExported(modifiers),
		Body:          raw,
		ParentName:    qualLast(parentClass),
		Modifiers:     modifiers,
		Annotations:   csAttributes(n, src),
		CallSites:     csCallSites(n, src),
	})
}

func csFieldDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	modifiers := csModifiers(n, src)
	if n.Type() == "event_field_declaration" {
		// `event EventHandler Changed;` is a field of delegate type.
		modifiers = append(modifiers, "event")
	}
	for i := 0; i < int(n.ChildCount()); i++ {
		child := n.Child(i)
		if child == nil || child.Type() != "variable_declaration" {
			continue
		}
		for j := 0; j < int(child.ChildCount()); j++ {
			decl := child.Child(j)
			if decl == nil || decl.Type() != "variable_declarator" {
				continue
			}
			nameNode := decl.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			name := nameNode.Content(src)
			raw := decl.Content(src)
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindField, Name: name, QualifiedName: qualJoin(parentClass, name),
				Signature: internalast.FirstLineSig(decl, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(decl),
				Exported: csIsExported(modifiers), Body: raw, ParentName: qualLast(parentClass), Modifiers: modifiers,
			})
		}
	}
}

func csModifiers(n *sitter.Node, src []byte) []string {
	var mods []string
	for i := 0; i < int(n.ChildCount()); i++ {
		child := n.Child(i)
		if child != nil && child.Type() == "modifier" {
			mods = append(mods, child.Content(src))
		}
	}
	return mods
}

func csIsExported(modifiers []string) bool {
	for _, m := range modifiers {
		if m == "public" || m == "protected" || m == "internal" {
			return true
		}
	}
	return false
}

func csTypeParams(n *sitter.Node, src []byte) []string {
	tp := internalast.FindChildByType(n, "type_parameter_list")
	if tp == nil {
		return nil
	}
	var params []string
	for i := 0; i < int(tp.ChildCount()); i++ {
		child := tp.Child(i)
		if child != nil && child.Type() == "type_parameter" {
			params = append(params, child.Content(src))
		}
	}
	return params
}

func csAttributes(n *sitter.Node, src []byte) []string {
	var attrs []string
	for i := 0; i < int(n.ChildCount()); i++ {
		child := n.Child(i)
		if child != nil && child.Type() == "attribute_list" {
			attrs = append(attrs, child.Content(src))
		}
	}
	return attrs
}

// ─── PHP ─────────────────────────────────────────────────────────────────────

func extractPHPNodes(root *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	// PHP files have a program node; sometimes wrapped in php_tag + program.
	phpVisit(root, filePath, blobSHA, src, imports, "", &out)
	return out
}

func phpVisit(node *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	// spillEnum names an enum whose body the grammar closed early: the
	// vendored PHP grammar predates constants in enums, so `const X = ...;`
	// inside an enum ends the enum_declaration_list and every later member
	// parses as a sibling (bare `function label()`, `case A;` as an
	// expression statement) up to an ERROR holding the real closing brace.
	spillEnum := ""
	for i := 0; i < int(node.ChildCount()); i++ {
		n := node.Child(i)
		if n == nil {
			continue
		}
		if spillEnum != "" {
			if n.Type() == "ERROR" && strings.Contains(n.Content(src), "}") {
				spillEnum = ""
				continue
			}
			phpVisitEnumSpill(n, node.Child(i-1), filePath, blobSHA, src, imports, spillEnum, out)
			continue
		}
		phpVisitNode(n, filePath, blobSHA, src, imports, parentClass, out)
		if n.Type() == "enum_declaration" && phpEnumBodyUnclosed(n) {
			if name := n.ChildByFieldName("name"); name != nil {
				spillEnum = name.Content(src)
			}
		}
	}
}

func phpVisitNode(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string, out *[]astkit.Symbol) {
	switch n.Type() {
	case "function_definition":
		if sym := phpFuncSym(n, filePath, blobSHA, src, imports, parentClass); sym != nil {
			*out = append(*out, *sym)
		}
	case "class_declaration":
		phpClassDecl(n, astkit.KindClass, filePath, blobSHA, src, imports, out)
	case "interface_declaration":
		phpClassDecl(n, astkit.KindInterface, filePath, blobSHA, src, imports, out)
	case "trait_declaration":
		phpClassDecl(n, astkit.KindTrait, filePath, blobSHA, src, imports, out)
	case "enum_declaration":
		phpClassDecl(n, astkit.KindEnum, filePath, blobSHA, src, imports, out)
	case "method_declaration":
		if sym := phpFuncSym(n, filePath, blobSHA, src, imports, parentClass); sym != nil {
			*out = append(*out, *sym)
			if sym.Kind == astkit.KindConstructor {
				*out = append(*out, phpPromotedProperties(n, parentClass, src)...)
			}
		}
	case "property_declaration":
		*out = append(*out, phpPropertySyms(n, parentClass, src)...)
	case "const_declaration":
		*out = append(*out, phpConstSyms(n, parentClass, src)...)
	case "enum_case":
		if parentClass != "" {
			if name := n.ChildByFieldName("name"); name != nil {
				*out = append(*out, phpEnumCaseSym(n, name.Content(src), parentClass, src))
			}
		}
	case "object_creation_expression":
		if body := internalast.FindChildByType(n, "declaration_list"); body != nil {
			phpAnonymousClassDecl(n, body, filePath, blobSHA, src, imports, out)
		} else {
			phpVisit(n, filePath, blobSHA, src, imports, parentClass, out)
		}
	case "expression_statement":
		if sym := phpDefineConst(n, src); sym != nil {
			*out = append(*out, *sym)
		}
		phpVisit(n, filePath, blobSHA, src, imports, parentClass, out)
	default:
		// Recurse into program, namespace_definition, compound_statement, etc.
		phpVisit(n, filePath, blobSHA, src, imports, parentClass, out)
	}
}

// phpEnumBodyUnclosed reports an enum_declaration_list that lacks its "}"
// (see spillEnum in phpVisit).
func phpEnumBodyUnclosed(n *sitter.Node) bool {
	body := n.ChildByFieldName("body")
	if body == nil || body.ChildCount() == 0 {
		return false
	}
	last := body.Child(int(body.ChildCount()) - 1)
	// Error recovery closes the list with a zero-width MISSING "}".
	return last == nil || last.Type() != "}" || last.IsMissing()
}

// phpVisitEnumSpill indexes one member of an enum body the grammar spilled
// into the enclosing statement list, parented to the enum.
func phpVisitEnumSpill(n, prev *sitter.Node, filePath, blobSHA string, src []byte, imports []string, enumName string, out *[]astkit.Symbol) {
	switch n.Type() {
	case "ERROR":
		// `case B = 'b';` spills as ERROR(name "case", name "B") followed
		// by the value as an expression statement.
		if n.NamedChildCount() >= 2 {
			kw, name := n.NamedChild(0), n.NamedChild(1)
			if kw.Type() == "name" && kw.Content(src) == "case" && name.Type() == "name" {
				*out = append(*out, phpEnumCaseSym(n, name.Content(src), enumName, src))
			}
		}
		return
	case "comment":
		return
	case "function_definition":
		sym := phpFuncSym(n, filePath, blobSHA, src, imports, enumName)
		if sym == nil {
			return
		}
		// `public static function` spills as ERROR(modifiers) + function_definition.
		if prev != nil && prev.Type() == "ERROR" {
			sym.Modifiers = phpModifiers(prev, src)
		}
		*out = append(*out, *sym)
	case "expression_statement":
		// `case Active;` spills as expression_statement(name "case", ERROR(name)).
		if first := n.NamedChild(0); first != nil && first.Type() == "name" && first.Content(src) == "case" {
			if e := internalast.FindChildByType(n, "ERROR"); e != nil {
				if name := internalast.FindChildByType(e, "name"); name != nil {
					*out = append(*out, phpEnumCaseSym(n, name.Content(src), enumName, src))
				}
			}
			return
		}
		phpVisitNode(n, filePath, blobSHA, src, imports, enumName, out)
	default:
		phpVisitNode(n, filePath, blobSHA, src, imports, enumName, out)
	}
}

// phpEnumCaseSym indexes a PHP 8.1 enum case (Suit::Hearts) as a constant of
// the enum, the way Java/Swift/Kotlin enum constants are indexed.
func phpEnumCaseSym(n *sitter.Node, name, enumName string, src []byte) astkit.Symbol {
	return astkit.Symbol{
		Kind: astkit.KindConst, Name: name, QualifiedName: name, ParentName: enumName,
		Signature: strings.TrimSpace(n.Content(src)), Span: internalast.NodeSpan(n),
		Exported: true, Body: n.Content(src),
	}
}

// phpPromotedProperties indexes constructor-promoted properties
// (`__construct(private int $x)`) as fields of the class.
func phpPromotedProperties(ctor *sitter.Node, parentClass string, src []byte) []astkit.Symbol {
	params := ctor.ChildByFieldName("parameters")
	if params == nil || parentClass == "" {
		return nil
	}
	var out []astkit.Symbol
	for i := 0; i < int(params.NamedChildCount()); i++ {
		p := params.NamedChild(i)
		if p == nil || p.Type() != "property_promotion_parameter" {
			continue
		}
		v := p.ChildByFieldName("name")
		if v == nil {
			continue
		}
		var mods []string
		for _, field := range []string{"visibility", "readonly"} {
			if m := p.ChildByFieldName(field); m != nil {
				mods = append(mods, m.Content(src))
			}
		}
		out = append(out, astkit.Symbol{
			Kind: astkit.KindField, Name: strings.TrimPrefix(v.Content(src), "$"), ParentName: parentClass,
			QualifiedName: strings.TrimPrefix(v.Content(src), "$"),
			Signature:     strings.TrimSpace(p.Content(src)), Span: internalast.NodeSpan(p),
			Exported: true, Body: p.Content(src), Modifiers: mods,
		})
	}
	return out
}

// phpDefineConst indexes `define('NAME', value);` as a global constant. A
// computed name (define($name, ...), interpolated strings) is skipped.
func phpDefineConst(n *sitter.Node, src []byte) *astkit.Symbol {
	call := n.NamedChild(0)
	if call == nil || call.Type() != "function_call_expression" {
		return nil
	}
	fn, args := call.ChildByFieldName("function"), call.ChildByFieldName("arguments")
	if fn == nil || args == nil || !strings.EqualFold(phpLastNamePart(fn.Content(src)), "define") {
		return nil
	}
	arg := args.NamedChild(0)
	if arg == nil || arg.Type() != "argument" || arg.NamedChildCount() != 1 {
		return nil
	}
	str := arg.NamedChild(0)
	if str == nil || (str.Type() != "string" && str.Type() != "encapsed_string") {
		return nil
	}
	name := ""
	for i := 0; i < int(str.NamedChildCount()); i++ {
		c := str.NamedChild(i)
		if c == nil || c.Type() != "string_content" {
			return nil // interpolation or escapes: not a literal name
		}
		name += c.Content(src)
	}
	if name == "" {
		return nil
	}
	return &astkit.Symbol{
		Kind: astkit.KindConst, Name: name, QualifiedName: name,
		Signature: strings.TrimSpace(n.Content(src)), Span: internalast.NodeSpan(n),
		Exported: true, Body: n.Content(src),
	}
}

func phpAnonymousClassDecl(n, body *sitter.Node, filePath, blobSHA string, src []byte, imports []string, out *[]astkit.Symbol) {
	line := int(n.StartPoint().Row) + 1
	name := "<anonymous@" + strconv.Itoa(line) + ">"
	raw := n.Content(src)
	*out = append(*out, astkit.Symbol{
		Kind:          astkit.KindClass,
		Name:          name,
		QualifiedName: name,
		Signature:     internalast.SignatureBeforeBody(n, src),
		Span:          internalast.NodeSpan(n),
		Exported:      false,
		Body:          raw,
	})
	phpVisit(body, filePath, blobSHA, src, imports, name, out)
}

func phpFuncSym(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentClass string) *astkit.Symbol {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(src)
	raw := n.Content(src)
	kind := astkit.KindFunction
	if parentClass != "" {
		kind = astkit.KindMethod
		if strings.EqualFold(name, "__construct") {
			kind = astkit.KindConstructor
		}
	}
	return &astkit.Symbol{
		Kind:          kind,
		Name:          name,
		QualifiedName: name,
		Signature:     funcSig(n, src),
		Span:          internalast.NodeSpan(n),
		Exported:      phpIsExported(n, src),
		Body:          raw,
		ParentName:    parentClass,
		Modifiers:     phpModifiers(n, src),
		CallSites:     phpCallSites(n, src, parentClass),
	}
}

// phpCallSites extracts call sites from a PHP function/method declaration:
// free function calls, member calls ($obj->m()), static calls (Foo::m()),
// and object creation (new Foo()). Receiver qualifiers are preserved
// ($repo->save → "repo.save", $this->run → "this.run") so the graph layer
// can narrow by the receiver's inferred type instead of name alone.
func phpCallSites(decl *sitter.Node, src []byte, parentClass string) []astkit.CallSite {
	return append(phpExplicitCallSites(decl, src, parentClass), phpIterationSites(decl, src)...)
}

// phpIteratorMethods are the methods iterating an object runs: an
// IteratorAggregate's getIterator, or an Iterator's protocol. Which ones a
// receiver's class defines is the consumer's to resolve.
var phpIteratorMethods = []string{"getIterator", "rewind", "valid", "current", "key", "next"}

// phpIterationSites records the calls `foreach ($x as ..)` and `...$x`
// unpacking make on $x. They sit at the end of the iterated expression
// (the column where `->getIterator()` would be written); the expression's
// receiver qualifies them exactly as an explicit call would.
func phpIterationSites(decl *sitter.Node, src []byte) []astkit.CallSite {
	var out []astkit.CallSite
	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		if n == nil {
			return
		}
		var expr *sitter.Node
		switch n.Type() {
		case "foreach_statement":
			if n.NamedChildCount() > 0 {
				expr = n.NamedChild(0)
			}
		case "variadic_unpacking":
			if n.NamedChildCount() == 1 {
				expr = n.NamedChild(0)
			}
		}
		if expr != nil {
			qual := phpReceiverName(expr, src)
			if qual != "" && qual != "this" {
				end := expr.EndPoint()
				for _, m := range phpIteratorMethods {
					out = append(out, astkit.CallSite{Callee: qual + "." + m, Line: int(end.Row) + 1, Col: int(end.Column) + 1})
				}
			}
		}
		for i := 0; i < int(n.ChildCount()); i++ {
			walk(n.Child(i))
		}
	}
	walk(decl)
	return out
}

func phpExplicitCallSites(decl *sitter.Node, src []byte, parentClass string) []astkit.CallSite {
	return collectCallSites(decl, src, callSpec{
		nodeTypes: []string{
			"function_call_expression", "member_call_expression",
			"nullsafe_member_call_expression", "scoped_call_expression",
			"object_creation_expression",
		},
		calleeFn: func(call *sitter.Node, src []byte) string {
			switch call.Type() {
			case "function_call_expression":
				fn := call.ChildByFieldName("function")
				if fn == nil {
					return ""
				}
				return phpLastNamePart(fn.Content(src))
			case "member_call_expression", "nullsafe_member_call_expression":
				name := call.ChildByFieldName("name")
				if name == nil {
					return ""
				}
				obj := call.ChildByFieldName("object")
				qual := phpReceiverName(obj, src)
				if qual == "" && obj != nil {
					// A receiver no name describes ($a[0]->m(), (fn())->m()):
					// never a bare function call.
					qual = "<expr>"
				}
				return joinQualified(qual, name.Content(src))
			case "scoped_call_expression":
				name := call.ChildByFieldName("name")
				if name == nil {
					return ""
				}
				qual := phpScopeName(call.ChildByFieldName("scope"), src)
				return joinQualified(qual, name.Content(src))
			case "object_creation_expression":
				return phpNewClassName(call, src, parentClass)
			}
			return ""
		},
	})
}

// phpReceiverName reduces a member-call receiver to a bare qualifier:
// $repo → "repo", $this → "this", $this->field → "field", method() → "method()".
func phpReceiverName(obj *sitter.Node, src []byte) string {
	if obj == nil {
		return ""
	}
	switch obj.Type() {
	case "variable_name":
		return strings.TrimPrefix(obj.Content(src), "$")
	case "parenthesized_expression", "clone_expression":
		// (clone $builder)->m(): a clone has its operand's class.
		if obj.NamedChildCount() == 1 {
			return phpReceiverName(obj.NamedChild(0), src)
		}
	case "object_creation_expression":
		// (new Foo())->m(): the receiver's class is named.
		return phpNewClassName(obj, src, "")
	case "member_access_expression":
		if f := obj.ChildByFieldName("name"); f != nil {
			return f.Content(src)
		}
	case "member_call_expression", "nullsafe_member_call_expression", "function_call_expression", "scoped_call_expression":
		if f := obj.ChildByFieldName("name"); f != nil {
			return f.Content(src) + "()"
		}
		if f := obj.ChildByFieldName("function"); f != nil {
			return phpLastNamePart(f.Content(src)) + "()"
		}
	}
	return ""
}

// phpScopeName reduces a scoped-call scope to a bare qualifier: Foo → "Foo",
// Ns\Foo → "Foo", self/parent/static kept verbatim.
func phpScopeName(scope *sitter.Node, src []byte) string {
	if scope == nil {
		return ""
	}
	return phpLastNamePart(scope.Content(src))
}

// phpNewClassName returns the constructed class's bare name (new Foo() →
// "Foo", new Ns\Foo() → "Foo"); dynamic `new $cls()` yields "".
func phpNewClassName(call *sitter.Node, src []byte, parentClass string) string {
	for i := 0; i < int(call.ChildCount()); i++ {
		c := call.Child(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "name", "qualified_name":
			name := phpLastNamePart(c.Content(src))
			if (name == "self" || name == "static") && parentClass != "" {
				return phpLastNamePart(parentClass)
			}
			return name
		}
	}
	return ""
}

// phpLastNamePart reduces a (possibly namespaced) name to its last segment:
// "Ns\\Sub\\Foo" → "Foo", "foo" → "foo".
func phpLastNamePart(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\\'); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// phpPropertySyms emits one KindField per property in `public int $a, $b;`.
// PHP class properties were not indexed at all (declaration-coverage test,
// 2026-09-26); the name drops the `$`, matching `$this->size` usage.
func phpPropertySyms(n *sitter.Node, parentClass string, src []byte) []astkit.Symbol {
	if parentClass == "" {
		return nil
	}
	var out []astkit.Symbol
	for i := 0; i < int(n.NamedChildCount()); i++ {
		el := n.NamedChild(i)
		if el == nil || el.Type() != "property_element" {
			continue
		}
		v := internalast.FindChildByType(el, "variable_name")
		if v == nil {
			continue
		}
		name := strings.TrimPrefix(v.Content(src), "$")
		out = append(out, astkit.Symbol{
			Kind: astkit.KindField, Name: name, QualifiedName: name, ParentName: parentClass,
			Signature: strings.TrimSpace(n.Content(src)), Span: internalast.NodeSpan(n),
			Exported: phpIsExported(n, src), Body: n.Content(src), Modifiers: phpModifiers(n, src),
		})
	}
	return out
}

// phpConstSyms emits class constants (parented) and namespace-level
// `const X = ...;` declarations, neither of which was indexed.
func phpConstSyms(n *sitter.Node, parentClass string, src []byte) []astkit.Symbol {
	var out []astkit.Symbol
	for i := 0; i < int(n.NamedChildCount()); i++ {
		el := n.NamedChild(i)
		if el == nil || el.Type() != "const_element" {
			continue
		}
		nameNode := internalast.FindChildByType(el, "name")
		if nameNode == nil {
			continue
		}
		name := nameNode.Content(src)
		out = append(out, astkit.Symbol{
			Kind: astkit.KindConst, Name: name, QualifiedName: name, ParentName: parentClass,
			Signature: strings.TrimSpace(n.Content(src)), Span: internalast.NodeSpan(n),
			Exported: true, Body: n.Content(src),
		})
	}
	return out
}

func phpClassDecl(n *sitter.Node, kind astkit.SymbolKind, filePath, blobSHA string, src []byte, imports []string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	className := nameNode.Content(src)
	raw := n.Content(src)
	*out = append(*out, astkit.Symbol{
		Kind:          kind,
		Name:          className,
		QualifiedName: className,
		Signature:     internalast.SignatureBeforeBody(n, src),
		Span:          internalast.NodeSpan(n),
		Exported:      true,
		Body:          raw,
		Modifiers:     phpModifiers(n, src),
	})
	body := n.ChildByFieldName("body")
	if body == nil {
		return
	}
	phpVisit(body, filePath, blobSHA, src, imports, className, out)
}

func phpModifiers(n *sitter.Node, src []byte) []string {
	var mods []string
	for i := 0; i < int(n.ChildCount()); i++ {
		child := n.Child(i)
		if child == nil {
			continue
		}
		switch child.Type() {
		case "visibility_modifier", "static_modifier", "abstract_modifier", "final_modifier":
			mods = append(mods, child.Content(src))
		}
	}
	return mods
}

func phpIsExported(n *sitter.Node, src []byte) bool {
	for _, m := range phpModifiers(n, src) {
		if m == "public" {
			return true
		}
	}
	// Top-level functions (no class parent) are always accessible.
	return true
}

// ─── Swift ────────────────────────────────────────────────────────────────────
//
// The vendored Swift grammar models class/struct/enum/extension/actor under
// one node type, class_declaration, discriminated by its "declaration_kind"
// field (the keyword token itself). Protocols get their own node type.
// Function/init/deinit bodies are walked only for call sites, never
// recursed into for nested declarations — property_declaration also covers
// local `let`/`var` bindings inside a function body, and descending would
// misreport every local variable as a field.

func extractSwiftNodes(root *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	swiftVisit(root, filePath, blobSHA, src, imports, "", &out)
	extConf := swiftExtensionConformances(root, src)
	for i := range out {
		switch out[i].Kind {
		case astkit.KindClass, astkit.KindStruct, astkit.KindEnum:
		default:
			continue
		}
		for _, p := range extConf[out[i].Name] {
			out[i].Annotations = append(out[i].Annotations, "implements:"+p)
		}
	}
	return out
}

// swiftExtensionConformances records protocol names an `extension X: P {}`
// adds to X. Unlike a class's own declaration (whose conformance list is
// part of its Signature, parsed downstream by Grove), an extension's
// conformances live in a separate declaration entirely and would otherwise
// be invisible — the Rust-strategy analog of rustImplTraits.
func swiftExtensionConformances(root *sitter.Node, src []byte) map[string][]string {
	out := map[string][]string{}
	internalast.WalkTree(root, func(n *sitter.Node) {
		if n == nil || n.Type() != "class_declaration" || swiftDeclarationKind(n, src) != "extension" {
			return
		}
		nameNode := n.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		name := nameNode.Content(src)
		if p := swiftInheritedNames(n, src); len(p) > 0 {
			out[name] = append(out[name], p...)
		}
	})
	return out
}

// swiftDeclarationKind returns the keyword distinguishing what a Swift
// class_declaration node represents ("class", "struct", "enum",
// "extension", "actor").
func swiftDeclarationKind(n *sitter.Node, src []byte) string {
	if k := n.ChildByFieldName("declaration_kind"); k != nil {
		return k.Content(src)
	}
	return "class"
}

// swiftInheritedNames returns the superclass/protocol names off a
// class_declaration or protocol_declaration's inheritance_specifier list.
func swiftInheritedNames(n *sitter.Node, src []byte) []string {
	var names []string
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c == nil || c.Type() != "inheritance_specifier" {
			continue
		}
		t := c.ChildByFieldName("inherits_from")
		if t == nil {
			continue
		}
		if name := swiftTypeLastName(t, src); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func swiftTypeLastName(n *sitter.Node, src []byte) string {
	text := strings.TrimSpace(n.Content(src))
	if i := strings.IndexAny(text, "<&"); i >= 0 {
		text = strings.TrimSpace(text[:i])
	}
	if i := strings.LastIndexByte(text, '.'); i >= 0 {
		text = text[i+1:]
	}
	return text
}

func swiftVisit(node *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, out *[]astkit.Symbol) {
	for i := 0; i < int(node.ChildCount()); i++ {
		n := node.Child(i)
		if n == nil {
			continue
		}
		switch n.Type() {
		case "class_declaration":
			swiftClassLikeDecl(n, filePath, blobSHA, src, imports, implType, out)
		case "protocol_declaration":
			swiftProtocolDecl(n, filePath, blobSHA, src, imports, implType, out)
		case "function_declaration":
			swiftFunctionDecl(n, filePath, blobSHA, src, imports, implType, out)
		case "init_declaration":
			swiftInitDecl(n, filePath, blobSHA, src, imports, implType, out)
		case "deinit_declaration":
			swiftDeinitDecl(n, filePath, blobSHA, src, imports, implType, out)
		case "property_declaration":
			swiftPropertyDecl(n, filePath, blobSHA, src, imports, implType, out)
		case "typealias_declaration":
			swiftNamedItem(n, astkit.KindType, filePath, blobSHA, src, imports, out)
		case "subscript_declaration":
			swiftSubscriptDecl(n, filePath, blobSHA, src, imports, implType, out)
		}
	}
}

// swiftClassLikeDecl handles class/struct/enum/actor declarations directly,
// and extensions by recursing into the body with no new symbol of its own
// (an extension declares no type; its members attach to the extended type).
func swiftClassLikeDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentChain string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	kindWord := swiftDeclarationKind(n, src)
	body := n.ChildByFieldName("body")

	if kindWord == "extension" {
		// No new type is declared; members attach to the extended type. The
		// extended type's own name is looked up (not qualJoin'd) because a
		// top-level extension of a nested type still names it unqualified
		// (extension Outer.Inner), which qualLast already reduces correctly.
		if body != nil {
			swiftVisit(body, filePath, blobSHA, src, imports, qualLast(name), out)
		}
		return
	}

	kind := astkit.KindClass
	switch kindWord {
	case "struct":
		kind = astkit.KindStruct
	case "enum":
		kind = astkit.KindEnum
	}
	modifiers := swiftModifiers(n, src)
	if kindWord == "actor" {
		modifiers = append(modifiers, "actor")
	}
	*out = append(*out, astkit.Symbol{
		Kind:           kind,
		Name:           name,
		QualifiedName:  qualJoin(parentChain, name),
		Signature:      internalast.SignatureBeforeBody(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       swiftIsExported(modifiers),
		Body:           n.Content(src),
		ParentName:     qualLast(parentChain),
		Modifiers:      modifiers,
		TypeParameters: swiftTypeParameters(n, src),
		Annotations:    swiftAttributes(n, src),
	})
	if body == nil {
		return
	}
	chain := qualJoin(parentChain, name)
	if body.Type() == "enum_class_body" {
		swiftEnumCases(body, src, name, out)
	}
	swiftVisit(body, filePath, blobSHA, src, imports, chain, out)
}

func swiftEnumCases(body *sitter.Node, src []byte, enumName string, out *[]astkit.Symbol) {
	for i := 0; i < int(body.ChildCount()); i++ {
		e := body.Child(i)
		if e == nil || e.Type() != "enum_entry" {
			continue
		}
		// A single `case a, b, c` entry repeats the "name" field per case.
		for j := 0; j < int(e.ChildCount()); j++ {
			if e.FieldNameForChild(j) != "name" {
				continue
			}
			c := e.Child(j)
			if c == nil {
				continue
			}
			name := c.Content(src)
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindConst, Name: name, QualifiedName: qualJoin(enumName, name),
				Signature: name, Span: internalast.NodeSpan(e), Exported: true,
				Body: e.Content(src), ParentName: enumName,
			})
		}
	}
}

func swiftProtocolDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentChain string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	modifiers := swiftModifiers(n, src)
	*out = append(*out, astkit.Symbol{
		Kind:          astkit.KindInterface,
		Name:          name,
		QualifiedName: qualJoin(parentChain, name),
		Signature:     internalast.SignatureBeforeBody(n, src),
		Span:          internalast.NodeSpan(n),
		Exported:      swiftIsExported(modifiers),
		Body:          n.Content(src),
		ParentName:    qualLast(parentChain),
		Modifiers:     modifiers,
		Annotations:   swiftAttributes(n, src),
	})
	body := n.ChildByFieldName("body")
	if body == nil {
		return
	}
	for i := 0; i < int(body.ChildCount()); i++ {
		m := body.Child(i)
		if m == nil {
			continue
		}
		switch m.Type() {
		case "protocol_function_declaration":
			nameNode := m.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindMethod, Name: nameNode.Content(src), QualifiedName: nameNode.Content(src),
				Signature: internalast.FirstLineSig(m, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(m),
				Exported: true, Body: m.Content(src), ParentName: name,
			})
		case "protocol_property_declaration":
			swiftPropertyDecl(m, filePath, blobSHA, src, imports, name, out)
		case "associatedtype_declaration":
			// `associatedtype Item: Equatable`: a type member of the
			// protocol, Repository.Item.
			if itemName := m.ChildByFieldName("name"); itemName != nil {
				item := itemName.Content(src)
				*out = append(*out, astkit.Symbol{
					Kind: astkit.KindType, Name: item, QualifiedName: qualJoin(name, item),
					Signature: strings.Join(strings.Fields(m.Content(src)), " "), Span: internalast.NodeSpan(m),
					Exported: true, Body: m.Content(src), ParentName: name,
				})
			}
		}
	}
}

// swiftPropertyNames returns every bound identifier a property declaration
// names (usually one; `var a, b: Int` declares several under repeated
// "name" fields, mirroring swiftEnumCases).
func swiftPropertyNames(n *sitter.Node, src []byte) []string {
	var names []string
	for i := 0; i < int(n.ChildCount()); i++ {
		if n.FieldNameForChild(i) != "name" {
			continue
		}
		c := n.Child(i)
		if c == nil {
			continue
		}
		names = append(names, swiftPatternName(c, src))
	}
	return names
}

func swiftPatternName(n *sitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	if bi := n.ChildByFieldName("bound_identifier"); bi != nil {
		return bi.Content(src)
	}
	if n.Type() == "simple_identifier" {
		return n.Content(src)
	}
	return strings.TrimSpace(n.Content(src))
}

func swiftPropertyDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, out *[]astkit.Symbol) {
	names := swiftPropertyNames(n, src)
	if len(names) == 0 {
		return
	}
	modifiers := swiftModifiers(n, src)
	raw := n.Content(src)
	kind := astkit.KindField
	if implType == "" && n.Type() == "property_declaration" {
		// A top-level binding is a global, not a member: `let` is a
		// constant, `var` a variable.
		kind = astkit.KindVariable
		if vb := internalast.FindChildByType(n, "value_binding_pattern"); vb != nil {
			if m := vb.ChildByFieldName("mutability"); m != nil && m.Content(src) == "let" {
				kind = astkit.KindConst
			}
		}
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		*out = append(*out, astkit.Symbol{
			Kind: kind, Name: name, QualifiedName: name,
			Signature: internalast.FirstLineSig(n, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(n),
			Exported: swiftIsExported(modifiers), Body: raw, ParentName: qualLast(implType),
			Modifiers: modifiers, Annotations: swiftAttributes(n, src),
		})
	}
}

func swiftFunctionDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	kind := astkit.KindFunction
	if implType != "" {
		kind = astkit.KindMethod
	}
	modifiers := swiftModifiers(n, src)
	body := n.ChildByFieldName("body")
	*out = append(*out, astkit.Symbol{
		Kind:           kind,
		Name:           name,
		QualifiedName:  name,
		Signature:      funcSig(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       swiftIsExported(modifiers),
		Body:           n.Content(src),
		ParentName:     qualLast(implType),
		Modifiers:      modifiers,
		TypeParameters: swiftTypeParameters(n, src),
		Annotations:    swiftAttributes(n, src),
		CallSites:      sharedNavCallSites(body, src, true),
	})
}

// swiftInitDecl names the symbol after the enclosing type, not literally
// "init" — Swift constructs an instance by calling the type name
// (`Person(name: "x")`), never `init(...)` directly, so a caller's bare
// callee is the type name. Naming every overload identically to its type,
// the same convention astkit's Java/C# strategies already use for their
// own constructors, is what lets Grove's name-indexed candidate lookup
// (idx.byName[typeName]) find them at all; every overload keeping the
// SAME name is also what makes arity-based overload narrowing
// (declParamCount/filterByArgc, from each Symbol's own Signature) the
// right and sufficient disambiguator downstream — no astkit-side change
// needed there.
func swiftInitDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, out *[]astkit.Symbol) {
	modifiers := swiftModifiers(n, src)
	body := n.ChildByFieldName("body")
	name := qualLast(implType)
	// The qualified name is the one written in source, Type.init, so
	// `lookup Cache.init` finds the initializer (not Cache.deinit, which
	// it fell back to while every init was stored as Cache.Cache).
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindConstructor, Name: name, QualifiedName: qualJoin(name, "init"),
		Signature: funcSig(n, src), Span: internalast.NodeSpan(n),
		Exported: swiftIsExported(modifiers), Body: n.Content(src), ParentName: name,
		Modifiers: modifiers, Annotations: swiftAttributes(n, src),
		CallSites: sharedNavCallSites(body, src, true),
	})
}

func swiftDeinitDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, out *[]astkit.Symbol) {
	body := n.ChildByFieldName("body")
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindMethod, Name: "deinit", QualifiedName: "deinit",
		Signature: "deinit", Span: internalast.NodeSpan(n),
		Body: n.Content(src), ParentName: qualLast(implType), CallSites: sharedNavCallSites(body, src, true),
	})
}

func swiftSubscriptDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, out *[]astkit.Symbol) {
	modifiers := swiftModifiers(n, src)
	// A subscript's code lives in its get/set accessor blocks, not a single
	// "body" field; walking the whole declaration reaches both.
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindMethod, Name: "subscript", QualifiedName: qualJoin(qualLast(implType), "subscript"),
		Signature: internalast.FirstLineSig(n, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(n),
		Exported: swiftIsExported(modifiers), Body: n.Content(src), ParentName: qualLast(implType), Modifiers: modifiers,
		CallSites: sharedNavCallSites(n, src, true),
	})
}

func swiftNamedItem(n *sitter.Node, kind astkit.SymbolKind, filePath, blobSHA string, src []byte, imports []string, out *[]astkit.Symbol) {
	nameNode := n.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	modifiers := swiftModifiers(n, src)
	*out = append(*out, astkit.Symbol{
		Kind: kind, Name: name, QualifiedName: name,
		Signature: internalast.FirstLineSig(n, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(n),
		Exported: swiftIsExported(modifiers), Body: n.Content(src), Modifiers: modifiers,
		Annotations: swiftAttributes(n, src),
	})
}

func swiftModifiers(n *sitter.Node, src []byte) []string {
	var out []string
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c == nil || c.Type() != "modifiers" {
			continue
		}
		for j := 0; j < int(c.ChildCount()); j++ {
			m := c.Child(j)
			if m == nil || !m.IsNamed() || m.Type() == "attribute" || internalast.IsComment(m) {
				continue
			}
			out = append(out, strings.TrimSpace(m.Content(src)))
		}
	}
	return out
}

func swiftIsExported(modifiers []string) bool {
	for _, m := range modifiers {
		switch m {
		case "public", "open":
			return true
		}
	}
	return false
}

func swiftAttributes(n *sitter.Node, src []byte) []string {
	var out []string
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c != nil && c.Type() == "attribute" {
			out = append(out, strings.TrimSpace(c.Content(src)))
		}
	}
	return out
}

func swiftTypeParameters(n *sitter.Node, src []byte) []string {
	tp := internalast.FindChildByType(n, "type_parameters")
	if tp == nil {
		return nil
	}
	var out []string
	for i := 0; i < int(tp.ChildCount()); i++ {
		c := tp.Child(i)
		if c != nil && c.Type() == "type_parameter" {
			out = append(out, strings.TrimSpace(c.Content(src)))
		}
	}
	return out
}

// ─── Kotlin ───────────────────────────────────────────────────────────────────
//
// Unlike every other grammar astkit supports, the vendored Kotlin grammar
// exposes no field names at all — every relationship (declaration name,
// body, superclass list) is purely positional, so every helper here walks
// by node type instead of ChildByFieldName.

func extractKotlinNodes(root *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	var out []astkit.Symbol
	if kotlinFunInterfaceRe.Match(src) {
		// The grammar predates `fun interface` (Kotlin 1.4) and recovers
		// from it unpredictably — the interface vanishes and its method can
		// surface as a bogus top-level function. Re-parse with each `fun`
		// of `fun interface` blanked (same length, so every byte offset and
		// line is unchanged) and read node text from the original source.
		if tree, err := astkit.NewEngine().Parse(context.Background(), astkit.LangKotlin, kotlinBlankFunInterface(src)); err == nil && tree != nil {
			defer tree.Close()
			root = tree.RootNode()
		}
	}
	kotlinVisit(root, filePath, blobSHA, src, imports, "", &out)
	return out
}

var kotlinFunInterfaceRe = regexp.MustCompile(`\bfun\s+interface\b`)

func kotlinBlankFunInterface(src []byte) []byte {
	patched := append([]byte(nil), src...)
	for _, loc := range kotlinFunInterfaceRe.FindAllIndex(src, -1) {
		copy(patched[loc[0]:loc[0]+3], "   ")
	}
	return patched
}

// kotlinIsFunInterface reports whether the interface keyword of class
// declaration n is preceded by `fun` in the original source. The grammar
// has no `fun interface` (kotlinBlankFunInterface re-parses with the `fun`
// blanked), so the token is read from the gap between the keyword and the
// node before it — the preceding modifiers, or the previous sibling, which
// is a comment node when one precedes the declaration: `// just for fun`
// is not the modifier.
func kotlinIsFunInterface(n *sitter.Node, src []byte) bool {
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c == nil || c.IsNamed() || c.Type() != "interface" {
			continue
		}
		var gapStart uint32 // file start unless a node precedes
		if i > 0 {
			gapStart = n.Child(i - 1).EndByte()
		} else {
			for a := n; a != nil; a = a.Parent() {
				if prev := a.PrevSibling(); prev != nil {
					gapStart = prev.EndByte()
					break
				}
			}
		}
		if gapStart > c.StartByte() {
			return false
		}
		// The tree has no comment nodes (see kotlinCommentCuts); the gap
		// starts in code, so masking it alone is exact.
		gap := strings.Fields(textmask.MaskComments(string(astkit.LangKotlin), string(src[gapStart:c.StartByte()])))
		return len(gap) > 0 && gap[len(gap)-1] == "fun"
	}
	return false
}

// kotlinTypeName returns a class/interface/object declaration's name: the
// grammar's only direct type_identifier child (a superclass's type_identifier
// is nested inside a delegation_specifier, one level deeper).
func kotlinTypeName(n *sitter.Node) *sitter.Node {
	return internalast.FindChildByType(n, "type_identifier")
}

// kotlinDeclarationKeyword distinguishes class/interface/enum: the grammar
// reuses class_declaration for all three, discriminated by an anonymous
// leading keyword token rather than a field.
func kotlinDeclarationKeyword(n *sitter.Node) string {
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c == nil || c.IsNamed() {
			continue
		}
		switch c.Type() {
		case "class", "interface", "enum":
			return c.Type()
		}
	}
	return "class"
}

func kotlinVisit(node *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, out *[]astkit.Symbol) {
	for i := 0; i < int(node.ChildCount()); i++ {
		n := node.Child(i)
		if n == nil {
			continue
		}
		switch n.Type() {
		case "class_declaration":
			kotlinClassDecl(n, filePath, blobSHA, src, imports, implType, out)
		case "object_declaration":
			kotlinObjectDecl(n, filePath, blobSHA, src, imports, implType, out)
		case "companion_object":
			// An anonymous singleton nested in a class; its members are
			// accessible as ClassName.member, so attribute them directly to
			// the enclosing class rather than modeling a separate type.
			if body := internalast.FindChildByType(n, "class_body"); body != nil {
				kotlinVisit(body, filePath, blobSHA, src, imports, implType, out)
			}
		case "function_declaration":
			kotlinFunctionDecl(n, filePath, blobSHA, src, imports, implType, out)
		case "property_declaration":
			kotlinPropertyDecl(n, filePath, blobSHA, src, imports, implType, out)
		case "secondary_constructor":
			kotlinSecondaryConstructor(n, src, implType, out)
		case "type_alias":
			kotlinTypeAlias(n, src, implType, out)
		case "ERROR":
			// A one-line body (`class A { val s = 1 }`) parses its member
			// inside an ERROR node; the declarations in it are still real.
			// Only inside a class body: a top-level ERROR spans arbitrary
			// recovered text.
			if implType != "" {
				kotlinVisit(n, filePath, blobSHA, src, imports, implType, out)
			}
		}
	}
}

// kotlinTypeAlias emits `typealias Callback = (String) -> Unit` as a type.
func kotlinTypeAlias(n *sitter.Node, src []byte, implType string, out *[]astkit.Symbol) {
	nameNode := internalast.FindChildByType(n, "type_identifier")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	modifiers := kotlinModifiers(n, src)
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindType, Name: name, QualifiedName: qualJoin(implType, name),
		Signature: strings.Join(strings.Fields(kotlinHeaderText(n, src, n.StartByte(), n.EndByte())), " "), Span: internalast.NodeSpan(n),
		Exported: kotlinIsExported(modifiers), Body: n.Content(src), ParentName: qualLast(implType),
		Modifiers: modifiers, TypeParameters: kotlinTypeParameters(n, src), Annotations: kotlinAnnotations(n, src),
	})
}

// kotlinConstructorSymbol emits a constructor named after its class (the
// Java/C#/Swift convention: `Person(...)` is what a caller writes), with a
// Signature of the form `Person(params)` so parameter parsing and arity
// narrowing read it like any callable.
func kotlinConstructorSymbol(className, qualified, params string, span astkit.LineRange, body string, modifiers []string, sites []astkit.CallSite, out *[]astkit.Symbol) {
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindConstructor, Name: className, QualifiedName: qualified,
		Signature: className + strings.Join(strings.Fields(params), " "), Span: span,
		Exported: kotlinIsExported(modifiers), Body: body, ParentName: className,
		Modifiers: modifiers, CallSites: sites,
	})
}

func kotlinPrimaryConstructorSites(pc, body *sitter.Node, src []byte) []astkit.CallSite {
	var sites []astkit.CallSite
	if pc != nil {
		sites = append(sites, sharedNavCallSites(pc, src, false)...)
	}
	if body == nil {
		return sites
	}
	for i := 0; i < int(body.NamedChildCount()); i++ {
		c := body.NamedChild(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "anonymous_initializer":
			sites = append(sites, sharedNavCallSites(c, src, false)...)
		case "property_declaration":
			if internalast.FindChildByType(c, "getter") == nil && internalast.FindChildByType(c, "setter") == nil {
				sites = append(sites, sharedNavCallSites(c, src, false)...)
			}
		}
	}
	return sites
}

func kotlinSecondaryConstructor(n *sitter.Node, src []byte, implType string, out *[]astkit.Symbol) {
	params := "()"
	if p := internalast.FindChildByType(n, "function_value_parameters"); p != nil {
		params = kotlinHeaderText(p, src, p.StartByte(), p.EndByte())
	}
	kotlinConstructorSymbol(qualLast(implType), implType, params, internalast.NodeSpan(n), n.Content(src),
		kotlinModifiers(n, src), sharedNavCallSites(n, src, false), out)
}

func kotlinClassDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentChain string, out *[]astkit.Symbol) {
	nameNode := kotlinTypeName(n)
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	keyword := kotlinDeclarationKeyword(n)
	kind := astkit.KindClass
	switch keyword {
	case "interface":
		kind = astkit.KindInterface
	case "enum":
		kind = astkit.KindEnum
	}
	modifiers := kotlinModifiers(n, src)
	if kind == astkit.KindInterface && kotlinIsFunInterface(n, src) {
		modifiers = append(modifiers, "fun")
	}
	*out = append(*out, astkit.Symbol{
		Kind:           kind,
		Name:           name,
		QualifiedName:  qualJoin(parentChain, name),
		Signature:      kotlinSignatureBeforeBody(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       kotlinIsExported(modifiers),
		Body:           n.Content(src),
		ParentName:     qualLast(parentChain),
		Modifiers:      modifiers,
		TypeParameters: kotlinTypeParameters(n, src),
		Annotations:    kotlinAnnotations(n, src),
	})
	pc := internalast.FindChildByType(n, "primary_constructor")
	if pc != nil {
		kotlinPrimaryConstructorFields(pc, src, name, out)
	}
	body := internalast.FindChildByType(n, "class_body")
	if body == nil {
		body = internalast.FindChildByType(n, "enum_class_body")
	}
	if kind == astkit.KindClass {
		// Every class has a constructor kotlinc emits and callers invoke as
		// `Name(...)`: the primary one (its parameter list), or the implicit
		// no-arg one when the class declares neither a primary nor a
		// secondary constructor. Its span is the header, not the body, so
		// a constructor site inside the class binds the constructor, not
		// the class.
		//
		// kotlinc compiles parameter defaults, property initializers and
		// `init` blocks into that constructor, so their calls are its
		// call sites (property getters/setters run their own code).
		sites := kotlinPrimaryConstructorSites(pc, body, src)
		switch {
		case pc != nil:
			kotlinConstructorSymbol(name, qualJoin(parentChain, name), kotlinHeaderText(pc, src, pc.StartByte(), pc.EndByte()), internalast.NodeSpan(pc), pc.Content(src), modifiers, sites, out)
		case body == nil || internalast.FindChildByType(body, "secondary_constructor") == nil:
			kotlinConstructorSymbol(name, qualJoin(parentChain, name), "()", internalast.NodeSpan(nameNode), name+"()", modifiers, sites, out)
		}
	}
	if body == nil {
		return
	}
	chain := qualJoin(parentChain, name)
	if body.Type() == "enum_class_body" {
		kotlinEnumEntries(body, src, name, out)
	}
	kotlinVisit(body, filePath, blobSHA, src, imports, chain, out)
}

func kotlinObjectDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, parentChain string, out *[]astkit.Symbol) {
	nameNode := kotlinTypeName(n)
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	modifiers := append(kotlinModifiers(n, src), "object")
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindClass, Name: name, QualifiedName: qualJoin(parentChain, name),
		Signature: kotlinSignatureBeforeBody(n, src), Span: internalast.NodeSpan(n),
		Exported: kotlinIsExported(modifiers), Body: n.Content(src), ParentName: qualLast(parentChain),
		Modifiers: modifiers, Annotations: kotlinAnnotations(n, src),
	})
	if body := internalast.FindChildByType(n, "class_body"); body != nil {
		kotlinVisit(body, filePath, blobSHA, src, imports, qualJoin(parentChain, name), out)
	}
}

func kotlinPrimaryConstructorFields(pc *sitter.Node, src []byte, className string, out *[]astkit.Symbol) {
	for i := 0; i < int(pc.ChildCount()); i++ {
		p := pc.Child(i)
		if p == nil || p.Type() != "class_parameter" {
			continue
		}
		if internalast.FindChildByType(p, "binding_pattern_kind") == nil {
			continue // a plain constructor argument, not a val/var property
		}
		nameNode := internalast.FindChildByType(p, "simple_identifier")
		if nameNode == nil {
			continue
		}
		modifiers := kotlinModifiers(p, src)
		*out = append(*out, astkit.Symbol{
			Kind: astkit.KindField, Name: nameNode.Content(src), QualifiedName: nameNode.Content(src),
			Signature: strings.TrimSpace(p.Content(src)), Span: internalast.NodeSpan(p),
			Exported: kotlinIsExported(modifiers), Body: p.Content(src), ParentName: className,
			Modifiers: modifiers,
		})
	}
}

func kotlinEnumEntries(body *sitter.Node, src []byte, enumName string, out *[]astkit.Symbol) {
	for i := 0; i < int(body.ChildCount()); i++ {
		e := body.Child(i)
		if e == nil || e.Type() != "enum_entry" {
			continue
		}
		nameNode := internalast.FindChildByType(e, "simple_identifier")
		if nameNode == nil {
			continue
		}
		name := nameNode.Content(src)
		*out = append(*out, astkit.Symbol{
			Kind: astkit.KindConst, Name: name, QualifiedName: qualJoin(enumName, name),
			Signature: name, Span: internalast.NodeSpan(e), Exported: true,
			Body: e.Content(src), ParentName: enumName,
		})
	}
}

// kotlinPropertyDecl handles a val/var member declaration. Only invoked as a
// direct child of a class_body (via kotlinVisit) — property_declaration also
// covers local bindings inside a function body, which are never visited
// here, avoiding misreporting locals as fields.
func kotlinPropertyDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, out *[]astkit.Symbol) {
	vd := internalast.FindChildByType(n, "variable_declaration")
	if vd == nil {
		return
	}
	nameNode := internalast.FindChildByType(vd, "simple_identifier")
	if nameNode == nil {
		return
	}
	modifiers := kotlinModifiers(n, src)
	kind := astkit.KindField
	if implType == "" {
		// A top-level property is a package-level variable, not a member;
		// `const val` is a compile-time constant.
		kind = astkit.KindVariable
		if internalast.HasModifier(modifiers, "const") {
			kind = astkit.KindConst
		}
	}
	*out = append(*out, astkit.Symbol{
		Kind: kind, Name: nameNode.Content(src), QualifiedName: nameNode.Content(src),
		Signature: kotlinFirstLineSig(n, src, internalast.IsAttributeSection), Span: internalast.NodeSpan(n),
		Exported: kotlinIsExported(modifiers), Body: n.Content(src), ParentName: qualLast(implType),
		Modifiers: modifiers, Annotations: kotlinAnnotations(n, src),
	})
}

func kotlinFunctionDecl(n *sitter.Node, filePath, blobSHA string, src []byte, imports []string, implType string, out *[]astkit.Symbol) {
	nameNode := internalast.FindChildByType(n, "simple_identifier")
	if nameNode == nil {
		return
	}
	name := nameNode.Content(src)
	kind := astkit.KindFunction
	if implType != "" {
		kind = astkit.KindMethod
	}
	modifiers := kotlinModifiers(n, src)
	body := internalast.FindChildByType(n, "function_body")
	*out = append(*out, astkit.Symbol{
		Kind:           kind,
		Name:           name,
		QualifiedName:  name,
		Signature:      kotlinFuncSig(n, src),
		Span:           internalast.NodeSpan(n),
		Exported:       kotlinIsExported(modifiers),
		Body:           n.Content(src),
		ParentName:     qualLast(implType),
		Modifiers:      modifiers,
		TypeParameters: kotlinTypeParameters(n, src),
		Annotations:    kotlinAnnotations(n, src),
		CallSites:      sharedNavCallSites(body, src, false),
	})
}

// kotlinFuncSig returns a function declaration's header (through its
// parameter list and return type) without the body — funcSig cannot be
// reused here since it looks up the body via ChildByFieldName("body"), and
// this grammar carries no field names.
func kotlinFuncSig(n *sitter.Node, src []byte) string {
	body := internalast.FindChildByType(n, "function_body")
	if body == nil {
		return kotlinFirstLineSig(n, src, nil)
	}
	start := n.StartByte()
	bodyStart := body.StartByte()
	if bodyStart <= start {
		return kotlinFirstLineSig(n, src, nil)
	}
	sig := strings.TrimSpace(kotlinHeaderText(n, src, start, bodyStart))
	sig = strings.TrimRight(sig, " \t\n{=")
	return strings.TrimSpace(sig)
}

// kotlinSignatureBeforeBody returns a class/interface/object declaration's
// header (through its superclass list) without the body — analogous to
// internalast.SignatureBeforeBody, which cannot be reused here since it
// locates the body via ChildByFieldName("body") and this grammar carries no
// field names.
func kotlinSignatureBeforeBody(n *sitter.Node, src []byte) string {
	body := internalast.FindChildByType(n, "class_body")
	if body == nil {
		body = internalast.FindChildByType(n, "enum_class_body")
	}
	if body == nil {
		return kotlinFirstLineSig(n, src, nil)
	}
	start := n.StartByte()
	bodyStart := body.StartByte()
	if bodyStart <= start {
		return kotlinFirstLineSig(n, src, nil)
	}
	return strings.Join(strings.Fields(kotlinHeaderText(n, src, start, bodyStart)), " ")
}

func kotlinModifiers(n *sitter.Node, src []byte) []string {
	mods := internalast.FindChildByType(n, "modifiers")
	if mods == nil {
		return nil
	}
	var out []string
	for i := 0; i < int(mods.ChildCount()); i++ {
		c := mods.Child(i)
		if c == nil || !c.IsNamed() || c.Type() == "annotation" || internalast.IsComment(c) {
			continue
		}
		out = append(out, strings.TrimSpace(c.Content(src)))
	}
	return out
}

func kotlinIsExported(modifiers []string) bool {
	for _, m := range modifiers {
		switch m {
		case "private", "internal":
			return false
		}
	}
	// Kotlin's default visibility (no modifier present) is public.
	return true
}

func kotlinAnnotations(n *sitter.Node, src []byte) []string {
	mods := internalast.FindChildByType(n, "modifiers")
	if mods == nil {
		return nil
	}
	var out []string
	for i := 0; i < int(mods.ChildCount()); i++ {
		c := mods.Child(i)
		if c != nil && c.Type() == "annotation" {
			out = append(out, strings.TrimSpace(c.Content(src)))
		}
	}
	return out
}

func kotlinTypeParameters(n *sitter.Node, src []byte) []string {
	tp := internalast.FindChildByType(n, "type_parameters")
	if tp == nil {
		return nil
	}
	var out []string
	for i := 0; i < int(tp.ChildCount()); i++ {
		c := tp.Child(i)
		if c != nil && c.Type() == "type_parameter" {
			out = append(out, strings.TrimSpace(c.Content(src)))
		}
	}
	return out
}

// kotlinCommentCuts returns the byte ranges of the comments in
// src[start:end], which must start in code. astkit parses Kotlin without
// its comments (astkit.Engine.Parse), so the tree has no comment nodes for
// internalast.HeaderText to cut; the text is masked instead. Comments
// separated only by whitespace form one range.
func kotlinCommentCuts(src []byte, start, end uint32) [][2]uint32 {
	if int(end) > len(src) {
		end = uint32(len(src))
	}
	if start >= end {
		return nil
	}
	seg := src[start:end]
	masked := textmask.MaskComments(string(astkit.LangKotlin), string(seg))
	var cuts [][2]uint32
	for i := 0; i < len(seg); i++ {
		if masked[i] == seg[i] {
			continue
		}
		j := i + 1
		for j < len(seg) && masked[j] != seg[j] {
			j++
		}
		lo, hi := start+uint32(i), start+uint32(j)
		if n := len(cuts); n > 0 && strings.TrimSpace(string(src[cuts[n-1][1]:lo])) == "" {
			cuts[n-1][1] = hi
		} else {
			cuts = append(cuts, [2]uint32{lo, hi})
		}
		i = j - 1
	}
	return cuts
}

// kotlinHeaderText is internalast.HeaderText for the comment-free Kotlin
// tree: src[start:end] without its comments.
func kotlinHeaderText(n *sitter.Node, src []byte, start, end uint32) string {
	return internalast.HeaderTextCut(n, src, start, end, nil, kotlinCommentCuts(src, start, end))
}

// kotlinFirstLineSig is internalast.FirstLineSig for the comment-free
// Kotlin tree.
func kotlinFirstLineSig(n *sitter.Node, src []byte, drop func(*sitter.Node) bool) string {
	return internalast.FirstLineSigCut(n, src, drop, kotlinCommentCuts(src, n.StartByte(), n.EndByte()))
}

// ─── Objective-C ────────────────────────────────────────────────────────────
//
// Objective-C is a strict superset of C: astkit's existing C extractor
// (extractCNodes) already covers every plain C top-level construct a .m
// file may contain (functions, structs, enums, typedefs, #if-guarded
// regions) unchanged when passed "objc" as its language parameter — its
// only two `language == "cpp"` branches simply never fire for it. This
// walker layers the Objective-C-specific constructs
// (@interface/@protocol/@implementation and their members) on top.
//
// Unlike every class-based grammar astkit supports, an
// @interface/@protocol/@implementation has no enclosing "body" node — its
// member declarations are flat siblings of the header tokens (name,
// superclass, category parens, protocol list) between the opening keyword
// and @end. objcHeaderText locates the header/member boundary itself
// instead of reading a body field.

func extractObjCNodes(root *sitter.Node, filePath, blobSHA string, src []byte, imports []string) []astkit.Symbol {
	out := extractCNodes(root, filePath, blobSHA, "objc", src, imports)
	objcContainers(root, src, &out)
	out = objcBlockTypedefs(root, src, out)
	return objcMacroEnums(src, out)
}

// objcContainers emits the @interface/@protocol/@implementation blocks
// among n's children, descending into conditional regions and `extern "C"`
// blocks as extractCNodes does: AFNetworking's UIKit headers wrap their
// whole @interface in `#if TARGET_OS_IOS`, and only a parse that broke
// around the #if had let the class surface (as flat recovery junk).
func objcContainers(n *sitter.Node, src []byte, out *[]astkit.Symbol) {
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "protocol_declaration":
			objcProtocolDecl(c, src, out)
		case "class_interface":
			objcInterfaceDecl(c, src, out)
		case "class_implementation":
			objcImplementationDecl(c, src, out)
		case "preproc_if", "preproc_ifdef", "preproc_elif", "preproc_else":
			if cPreprocDisabled(c, src) {
				alt := c.ChildByFieldName("alternative")
				for alt != nil && cPreprocDisabled(alt, src) {
					alt = alt.ChildByFieldName("alternative")
				}
				if alt != nil {
					objcContainers(alt, src, out)
				}
				continue
			}
			objcContainers(c, src, out)
		case "linkage_specification":
			if body := c.ChildByFieldName("body"); body != nil && body.Type() == "declaration_list" {
				objcContainers(body, src, out)
			}
		}
	}
}

// objcBlockTypedefs emits `typedef void (^Handler)(int);` as a type named
// Handler. The C typedef path finds no plain type_identifier under the
// block declarator and emits nothing. A name already emitted on the same
// line is left alone.
func objcBlockTypedefs(root *sitter.Node, src []byte, out []astkit.Symbol) []astkit.Symbol {
	internalast.WalkTree(root, func(n *sitter.Node) {
		if n == nil || n.Type() != "type_definition" {
			return
		}
		decl := n.ChildByFieldName("declarator")
		if decl == nil || decl.Type() != "function_declarator" {
			return
		}
		var name string
		internalast.WalkTree(decl, func(x *sitter.Node) {
			if name != "" || x == nil || x.Type() != "block_pointer_declarator" {
				return
			}
			if id := x.ChildByFieldName("declarator"); id != nil && id.Type() == "type_identifier" {
				name = id.Content(src)
			}
		})
		if name == "" {
			return
		}
		span := internalast.NodeSpan(n)
		for _, s := range out {
			if s.Name == name && s.Span.Start == span.Start {
				return
			}
		}
		raw := n.Content(src)
		out = append(out, astkit.Symbol{
			Kind: astkit.KindType, Name: name, QualifiedName: name,
			Signature: strings.TrimSuffix(strings.Join(strings.Fields(raw), " "), ";"),
			Span:      span, Exported: true, Body: raw,
		})
	})
	return out
}

// objcMacroEnumRe matches `typedef NS_ENUM(NSInteger, Mode) { ... }` and its
// NS_OPTIONS / NS_CLOSED_ENUM / NS_ERROR_ENUM / CF_* siblings in source
// with comments, string literals and `#if 0` branches masked. Group 2 is the enum name, group 3 the members.
var objcMacroEnumRe = regexp.MustCompile(`\btypedef\s+((?:NS|CF)_(?:ENUM|OPTIONS|CLOSED_ENUM|ERROR_ENUM))\s*\(\s*[^,(){};]+?\s*,\s*([A-Za-z_]\w*)\s*\)\s*\{([^{}]*)\}`)

var objcEnumMemberRe = regexp.MustCompile(`^\s*([A-Za-z_]\w*)`)

// objcMacroEnums emits `typedef NS_ENUM(NSInteger, Mode) { ModeFast, ModeSlow };`
// as enum Mode with const members Mode.ModeFast and Mode.ModeSlow. The C
// grammar does not know the macro: it parses the members as the typedef's
// declarators, so the C path emitted a type named ModeFast and no Mode —
// those misnamed types are dropped. Matching runs on the source text
// because the grammar's error recovery around the macro is unstable (one
// NS_OPTIONS with an attribute can swallow the rest of a header).
func objcMacroEnums(src []byte, out []astkit.Symbol) []astkit.Symbol {
	if !strings.Contains(string(src), "_ENUM") && !strings.Contains(string(src), "_OPTIONS") {
		return out
	}
	// A typedef inside a string literal, a comment or an `#if 0` branch
	// declares nothing.
	text := textmask.Mask("objc", textmask.MaskInactivePreprocessor("objc", string(src)))
	type memberAt struct {
		name string
		line int
	}
	misparsed := map[string]astkit.LineRange{}
	var added []astkit.Symbol
	for _, m := range objcMacroEnumRe.FindAllStringSubmatchIndex(text, -1) {
		name := text[m[4]:m[5]]
		startLine := 1 + strings.Count(text[:m[0]], "\n")
		end := m[1]
		if rest := text[end:]; strings.HasPrefix(strings.TrimLeft(rest, " \t"), ";") {
			end += strings.Index(rest, ";") + 1
		}
		endLine := 1 + strings.Count(text[:end], "\n")
		raw := string(src[m[0]:end])
		span := astkit.LineRange{Start: startLine, End: endLine}
		added = append(added, astkit.Symbol{
			Kind: astkit.KindEnum, Name: name, QualifiedName: name,
			Signature: strings.Join(strings.Fields(text[m[0]:m[6]-1]), " "),
			Span:      span, Exported: true, Body: raw,
		})
		var members []memberAt
		bodyStart := m[6]
		depth, itemStart := 0, bodyStart
		flush := func(itemEnd int) {
			// A conditional around a member (`#if X\n  ModeB,\n#endif`)
			// puts directive lines in the item; they are not members.
			item := objcBlankDirectiveLines(text[itemStart:itemEnd])
			if mm := objcEnumMemberRe.FindStringSubmatchIndex(item); mm != nil {
				members = append(members, memberAt{
					name: item[mm[2]:mm[3]],
					line: 1 + strings.Count(text[:itemStart+mm[2]], "\n"),
				})
			}
		}
		for i := bodyStart; i < m[7]; i++ {
			switch text[i] {
			case '(':
				depth++
			case ')':
				depth--
			case ',':
				if depth == 0 {
					flush(i)
					itemStart = i + 1
				}
			}
		}
		flush(m[7])
		for _, mem := range members {
			misparsed[mem.name] = span
			itemSpan := astkit.LineRange{Start: mem.line, End: mem.line}
			added = append(added, astkit.Symbol{
				Kind: astkit.KindConst, Name: mem.name, QualifiedName: mem.name,
				Signature: mem.name, Span: itemSpan, Exported: true,
				Body: objcLine(src, mem.line), ParentName: name,
			})
		}
	}
	if len(added) == 0 {
		return out
	}
	kept := out[:0]
	for _, s := range out {
		if span, ok := misparsed[s.Name]; ok && s.Kind == astkit.KindType && s.Span.Start >= span.Start && s.Span.Start <= span.End {
			continue
		}
		kept = append(kept, s)
	}
	return append(kept, added...)
}

// objcBlankDirectiveLines blanks every line of s whose first non-blank
// character is '#' (a preprocessor directive), keeping offsets.
func objcBlankDirectiveLines(s string) string {
	if !strings.Contains(s, "#") {
		return s
	}
	b := []byte(s)
	for ls := 0; ls < len(b); {
		le := strings.IndexByte(s[ls:], '\n')
		if le < 0 {
			le = len(b)
		} else {
			le += ls
		}
		if strings.HasPrefix(strings.TrimLeft(s[ls:le], " \t"), "#") {
			for k := ls; k < le; k++ {
				if b[k] != '\r' {
					b[k] = ' '
				}
			}
		}
		ls = le + 1
	}
	return string(b)
}

// objcLine returns the 1-based line of src, trimmed.
func objcLine(src []byte, line int) string {
	lines := strings.SplitN(string(src), "\n", line+1)
	if line-1 < len(lines) {
		return strings.TrimSpace(lines[line-1])
	}
	return ""
}

var objcMemberNodeTypes = map[string]bool{
	"property_declaration": true,
	"method_declaration":   true,
	"instance_variables":   true,
	"@end":                 true,
}

// objcHeaderText returns n's text from its start up to its first member
// declaration (or the whole node, if it declares none) — the
// name/superclass/protocol-list text buildExtendsImplements's "objc" case
// (Grove-side) parses.
func objcHeaderText(n *sitter.Node, src []byte) string {
	start := n.StartByte()
	end := n.EndByte()
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c != nil && objcMemberNodeTypes[c.Type()] {
			end = c.StartByte()
			break
		}
	}
	if end > uint32(len(src)) {
		end = uint32(len(src))
	}
	if start >= end {
		return internalast.FirstLineSig(n, src, nil)
	}
	// Comments are cut so `@interface M : Sup /* <Old> */ <P>` names
	// only P as a protocol.
	return strings.Join(strings.Fields(internalast.HeaderText(n, src, start, end, nil)), " ")
}

// objcCategoryName returns the category name of `@interface Foo (Bar)` — a
// category adds methods to an existing class, so it declares no new type —
// or "" for an ordinary (non-category) interface, recognized by having no
// "superclass" field.
func objcCategoryName(n *sitter.Node, src []byte) string {
	if n.ChildByFieldName("superclass") != nil {
		return ""
	}
	sawOpenParen := false
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c == nil {
			continue
		}
		switch {
		case c.Type() == "(":
			sawOpenParen = true
		case sawOpenParen && c.Type() == "identifier":
			return c.Content(src)
		}
	}
	return ""
}

func objcInterfaceDecl(n *sitter.Node, src []byte, out *[]astkit.Symbol) {
	nameNode := n.NamedChild(0)
	if nameNode == nil || nameNode.Type() != "identifier" {
		return
	}
	className := nameNode.Content(src)
	if objcCategoryName(n, src) == "" {
		*out = append(*out, astkit.Symbol{
			Kind: astkit.KindClass, Name: className, QualifiedName: className,
			Signature: objcHeaderText(n, src), Span: internalast.NodeSpan(n),
			Exported: true, Body: n.Content(src),
		})
	}
	objcMembers(n, className, src, out)
}

func objcProtocolDecl(n *sitter.Node, src []byte, out *[]astkit.Symbol) {
	nameNode := n.NamedChild(0)
	if nameNode == nil || nameNode.Type() != "identifier" {
		return
	}
	name := nameNode.Content(src)
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindInterface, Name: name, QualifiedName: name,
		Signature: objcHeaderText(n, src), Span: internalast.NodeSpan(n),
		Exported: true, Body: n.Content(src),
	})
	objcMembers(n, name, src, out)
}

// objcMembers emits property and (bodyless) method-declaration symbols for
// the direct children of an @interface/@protocol node.
func objcMembers(n *sitter.Node, parentName string, src []byte, out *[]astkit.Symbol) {
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "property_declaration":
			objcPropertyDecl(c, parentName, src, out)
		case "method_declaration":
			objcMethodDeclSym(c, parentName, src, out)
		case "instance_variables":
			objcInstanceVariables(c, parentName, src, out)
		case "qualified_protocol_interface_declaration":
			// @protocol members after @required / @optional are nested
			// one level down.
			objcMembers(c, parentName, src, out)
		}
	}
}

// objcInstanceVariables emits one field per declarator of an @interface's
// or @implementation's `{ Type *a, *b; }` block.
func objcInstanceVariables(block *sitter.Node, parentName string, src []byte, out *[]astkit.Symbol) {
	for i := 0; i < int(block.NamedChildCount()); i++ {
		iv := block.NamedChild(i)
		if iv == nil || iv.Type() != "instance_variable" {
			continue
		}
		if decl := internalast.FindChildByType(iv, "struct_declaration"); decl != nil {
			objcFieldSymbols(decl, "", parentName, src, internalast.NodeSpan(iv), iv.Content(src), out)
		}
	}
}

// objcFieldSymbols emits one KindField per declarator of a
// struct_declaration (`Type *a, *b;`), each with a single-declarator
// Signature (`prefix Type *a;`) that Grove's ivar/property typing reads.
func objcFieldSymbols(decl *sitter.Node, prefix, parentName string, src []byte, span astkit.LineRange, body string, out *[]astkit.Symbol) {
	var typeParts []string
	for i := 0; i < int(decl.ChildCount()); i++ {
		c := decl.Child(i)
		if c == nil {
			continue
		}
		if c.Type() == "struct_declarator" {
			var nameNode *sitter.Node
			internalast.WalkTree(c, func(x *sitter.Node) {
				if x != nil && x.Type() == "identifier" {
					nameNode = x
				}
			})
			if nameNode == nil {
				continue
			}
			sig := strings.TrimSpace(prefix + " " + strings.Join(typeParts, " ") + " " + strings.Join(strings.Fields(c.Content(src)), "") + ";")
			*out = append(*out, astkit.Symbol{
				Kind: astkit.KindField, Name: nameNode.Content(src), QualifiedName: nameNode.Content(src),
				Signature: sig, Span: span, Exported: true, Body: body, ParentName: parentName,
			})
			continue
		}
		if c.IsNamed() {
			typeParts = append(typeParts, strings.Join(strings.Fields(c.Content(src)), " "))
		}
	}
}

func objcPropertyDecl(n *sitter.Node, parentName string, src []byte, out *[]astkit.Symbol) {
	// A @property line's "Type *name;" tail parses as a struct_declaration
	// (this grammar reuses the C field-declaration shape for it); each
	// declarator (`T *a, *b;`) is a property.
	decl := internalast.FindChildByType(n, "struct_declaration")
	if decl == nil {
		return
	}
	prefix := "@property"
	if attrs := internalast.FindChildByType(n, "property_attributes_declaration"); attrs != nil {
		prefix += " " + strings.Join(strings.Fields(attrs.Content(src)), " ")
	}
	objcFieldSymbols(decl, prefix, parentName, src, internalast.NodeSpan(n), n.Content(src), out)
}

func objcMethodDeclSym(n *sitter.Node, parentName string, src []byte, out *[]astkit.Symbol) {
	sel := objcDeclSelector(n, src)
	if sel == "" {
		return
	}
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindMethod, Name: sel, QualifiedName: sel,
		Signature: strings.Join(strings.Fields(n.Content(src)), " "), Span: internalast.NodeSpan(n),
		Exported: true, Body: n.Content(src), ParentName: parentName,
		Modifiers: objcMethodModifiers(n),
	})
}

func objcMethodModifiers(n *sitter.Node) []string {
	if objcIsClassMethod(n) {
		return []string{"class"}
	}
	return nil
}

// objcImplementationDecl emits the real (bodied, call-site-bearing) method
// symbols from an @implementation block. It emits no class symbol of its
// own: @implementation restates no superclass/protocol information the
// @interface declaration (commonly in a separate .h file) doesn't already
// carry, and Grove's ParentName-based resolution finds these methods
// against the interface's class symbol across files without one.
func objcImplementationDecl(n *sitter.Node, src []byte, out *[]astkit.Symbol) {
	nameNode := n.NamedChild(0)
	if nameNode == nil || nameNode.Type() != "identifier" {
		return
	}
	className := nameNode.Content(src)
	for i := 0; i < int(n.ChildCount()); i++ {
		c := n.Child(i)
		if c != nil && c.Type() == "instance_variables" {
			objcInstanceVariables(c, className, src, out)
			continue
		}
		if c == nil || c.Type() != "implementation_definition" {
			continue
		}
		for j := 0; j < int(c.ChildCount()); j++ {
			m := c.Child(j)
			if m != nil && m.Type() == "method_definition" {
				objcMethodDefSym(m, className, src, out)
			}
		}
	}
}

func objcMethodDefSym(n *sitter.Node, parentName string, src []byte, out *[]astkit.Symbol) {
	sel := objcDeclSelector(n, src)
	if sel == "" {
		return
	}
	body := internalast.FindChildByType(n, "compound_statement")
	*out = append(*out, astkit.Symbol{
		Kind: astkit.KindMethod, Name: sel, QualifiedName: sel,
		Signature: objcMethodSigBeforeBody(n, src), Span: internalast.NodeSpan(n),
		Exported: true, Body: n.Content(src), ParentName: parentName,
		Modifiers: objcMethodModifiers(n),
		CallSites: objcCallSites(body, src),
	})
}

// objcMethodSigBeforeBody returns a method_definition's header (through its
// parameter list and return type) without the body.
func objcMethodSigBeforeBody(n *sitter.Node, src []byte) string {
	body := internalast.FindChildByType(n, "compound_statement")
	if body == nil {
		return internalast.FirstLineSig(n, src, nil)
	}
	start := n.StartByte()
	bodyStart := body.StartByte()
	if bodyStart <= start {
		return internalast.FirstLineSig(n, src, nil)
	}
	return strings.Join(strings.Fields(internalast.HeaderText(n, src, start, bodyStart, nil)), " ")
}

// ─── Shared helpers ───────────────────────────────────────────────────────────

// funcSig returns the function/method signature without the body, its
// comments, or its C#/PHP attribute sections (those are on Annotations).
func funcSig(n *sitter.Node, src []byte) string {
	body := n.ChildByFieldName("body")
	if body == nil {
		return strings.TrimSpace(internalast.HeaderText(n, src, n.StartByte(), n.EndByte(), internalast.IsAttributeSection))
	}
	start := n.StartByte()
	bodyStart := body.StartByte()
	if bodyStart <= start {
		return internalast.FirstLineSig(n, src, internalast.IsAttributeSection)
	}
	sig := strings.TrimSpace(internalast.HeaderText(n, src, start, bodyStart, internalast.IsAttributeSection))
	sig = strings.TrimRight(sig, " \t\n{")
	return strings.TrimSpace(sig)
}

// jsFunctionLike reports the JS/TS nodes that open a function body.
func jsFunctionLike(t string) bool {
	switch t {
	case "function_declaration", "generator_function_declaration", "function_expression", "function",
		"generator_function", "arrow_function", "method_definition", "class_static_block":
		return true
	}
	return false
}

// jsNestedFunctionDecl reports a function declaration written inside a
// function body (`function encodeOne(packet) {...}` inside encodePayload):
// it is a symbol of its own, so its calls are not its encloser's.
func jsNestedFunctionDecl(n *sitter.Node) bool {
	if n.Type() != "function_declaration" && n.Type() != "generator_function_declaration" {
		return false
	}
	for p := n.Parent(); p != nil; p = p.Parent() {
		if jsFunctionLike(p.Type()) {
			return true
		}
	}
	return false
}

// jsNestedClassDecl reports a class declaration written inside a function
// body; the top-level visitor does not descend into function bodies.
func jsNestedClassDecl(n *sitter.Node) bool {
	if n.Type() != "class_declaration" && n.Type() != "abstract_class_declaration" {
		return false
	}
	for p := n.Parent(); p != nil; p = p.Parent() {
		if jsFunctionLike(p.Type()) {
			return true
		}
	}
	return false
}

// jsLocalFunctions emits every nested function declaration as a function
// symbol marked "local": visible only inside the function that declares it
// (consumers scope bare calls by that). socket.io's parser-v3 encodeOne
// was unindexed and its calls were credited to encodePayload.
func jsLocalFunctions(root *sitter.Node, filePath, blobSHA, language string, src []byte, imports []string, out *[]astkit.Symbol) {
	var walk func(n *sitter.Node)
	walk = func(n *sitter.Node) {
		if n == nil {
			return
		}
		if jsNestedClassDecl(n) {
			// A class declared in a function body (a test's describe
			// callback, a factory) is indexed with its methods, marked
			// local: hono's `class ExtendedHono extends Hono` inside
			// describe(() => ...) overrides basePath, and the override
			// was missing from Hono.basePath's family (2026-11-28).
			start := len(*out)
			jsClassDecl(n, filePath, blobSHA, language, src, imports, "", false, out)
			if len(*out) > start {
				(*out)[start].Modifiers = append((*out)[start].Modifiers, "local")
			}
		}
		if jsNestedFunctionDecl(n) {
			if sym := jsNamedSym(n, "name", filePath, blobSHA, language, src, imports, astkit.KindFunction, "", false); sym != nil {
				// Named like the TypeScript pass's declaration of it:
				// qualified by the enclosing declarations, no parent type.
				sym.QualifiedName = qualJoin(jsEnclosingQualifier(n, src), sym.Name)
				sym.Modifiers = append(sym.Modifiers, "local")
				*out = append(*out, *sym)
			}
		}
		for i := 0; i < int(n.ChildCount()); i++ {
			walk(n.Child(i))
		}
	}
	walk(root)
}

// jsEnclosingQualifier names the declarations enclosing n, outermost first:
// functions, classes, methods and `const f = () => ...` bindings
// ("Socket.onClose" for a function declared inside that method). Anonymous
// enclosers add nothing.
func jsEnclosingQualifier(n *sitter.Node, src []byte) string {
	var parts []string
	for p := n.Parent(); p != nil; p = p.Parent() {
		name := ""
		switch p.Type() {
		case "function_declaration", "generator_function_declaration", "class_declaration", "abstract_class_declaration",
			"method_definition", "internal_module", "module":
			if nn := p.ChildByFieldName("name"); nn != nil {
				name = nn.Content(src)
			}
		case "arrow_function", "function_expression", "function", "generator_function":
			if d := p.Parent(); d != nil && d.Type() == "variable_declarator" {
				if nn := d.ChildByFieldName("name"); nn != nil && nn.Type() == "identifier" {
					name = nn.Content(src)
				}
			}
		}
		if name != "" {
			parts = append([]string{name}, parts...)
		}
	}
	return strings.Join(parts, ".")
}
