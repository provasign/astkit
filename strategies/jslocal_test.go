package strategies_test

import (
	"strings"
	"testing"

	"github.com/provasign/astkit"
)

// A function declared inside a function body is its own symbol, marked
// local and qualified by its enclosers; its calls are not its encloser's.
func TestJS_NestedFunctionDeclarationIsLocalSymbol(t *testing.T) {
	src := `export function encodePayload(packets, callback) {
  function encodeOne(packet, done) {
    encodePacket(packet, done);
  }
  map(packets, encodeOne, callback);
}
class Socket {
  onClose() {
    function cleanup() { clearTimeout(this.t); }
    cleanup();
  }
}`
	for _, lang := range []astkit.LanguageKey{astkit.LangTypeScript, astkit.LangJavaScript} {
		syms, _ := extract(t, lang, src)
		byQual := map[string]astkit.Symbol{}
		for _, s := range syms {
			byQual[s.QualifiedName] = s
		}
		one, ok := byQual["encodePayload.encodeOne"]
		if !ok || one.ParentName != "" || !contains(one.Modifiers, "local") {
			t.Fatalf("%s: encodeOne = %+v (symbols %v)", lang, one, byQual)
		}
		if len(one.CallSites) != 1 || one.CallSites[0].Callee != "encodePacket" {
			t.Errorf("%s: encodeOne calls %v", lang, one.CallSites)
		}
		for _, cs := range byQual["encodePayload"].CallSites {
			if cs.Callee == "encodePacket" {
				t.Errorf("%s: encodePayload must not own encodeOne's call", lang)
			}
		}
		if _, ok := byQual["Socket.onClose.cleanup"]; !ok {
			t.Errorf("%s: nested function in a method missing: %v", lang, byQual)
		}
	}
}

// A class declared inside a function body (a test's describe callback, a
// factory) is indexed with its methods, so an override it declares is in
// the overridden method's family: hono's `class ExtendedHono extends Hono {
// basePath(...) }` inside describe(() => ...) was not indexed at all, and a
// rename of Hono.basePath missed it (2026-11-28).
func TestJS_ClassInsideFunctionIsLocalSymbol(t *testing.T) {
	src := `class Hono {
  basePath(path: string) { return this }
}
describe('extend', () => {
  class ExtendedHono extends Hono {
    basePath(path: string) { return helper(path) }
  }
})
function factory() {
  abstract class Base { abstract run(): void }
  return Base
}`
	for _, lang := range []astkit.LanguageKey{astkit.LangTypeScript, astkit.LangJavaScript} {
		if lang == astkit.LangJavaScript {
			src = strings.NewReplacer(": string", "", "abstract class Base { abstract run(): void }", "class Base { run() {} }").Replace(src)
		}
		syms, _ := extract(t, lang, src)
		byQual := map[string]astkit.Symbol{}
		for _, s := range syms {
			byQual[s.QualifiedName] = s
		}
		cls, ok := byQual["ExtendedHono"]
		if !ok || cls.Kind != astkit.KindClass || !contains(cls.Modifiers, "local") || !strings.Contains(cls.Signature, "extends Hono") {
			t.Fatalf("%s: ExtendedHono = %+v (symbols %v)", lang, cls, keys(byQual))
		}
		m, ok := byQual["ExtendedHono.basePath"]
		if !ok || m.ParentName != "ExtendedHono" || m.Kind != astkit.KindMethod {
			t.Fatalf("%s: ExtendedHono.basePath = %+v", lang, m)
		}
		if len(m.CallSites) != 1 || m.CallSites[0].Callee != "helper" {
			t.Errorf("%s: ExtendedHono.basePath calls %v", lang, m.CallSites)
		}
		if _, ok := byQual["Base"]; !ok {
			t.Errorf("%s: class inside a named function missing: %v", lang, keys(byQual))
		}
		n := 0
		for _, s := range syms {
			if s.QualifiedName == "ExtendedHono.basePath" {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: ExtendedHono.basePath emitted %d times", lang, n)
		}
	}
}

func keys(m map[string]astkit.Symbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
