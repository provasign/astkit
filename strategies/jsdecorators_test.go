package strategies_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/provasign/astkit"
)

func jsAnnotations(t *testing.T, src string) map[string][]string {
	t.Helper()
	syms, _ := extract(t, astkit.LangTypeScript, src)
	out := map[string][]string{}
	for _, s := range syms {
		out[s.QualifiedName] = s.Annotations
	}
	return out
}

func TestJSDecoratorsBelongToTheirMember(t *testing.T) {
	src := `@Controller('cats')
export class Cats {
  constructor(@Inject(DB) private db: DB) {}
  @Get('a')
  a() {}
  @Post('b')
  // why
  @Guard(Admin)
  async b() {}
  c() {}
  @Column() d = 1;
  @Column({ a: 1 })
  private readonly e: string;
  f = 2;
  @Get('g') static g() {}
}
@Injectable()
class Plain {}
export default @Late() class L {}
@Entity() abstract class Abs {
  @Hook() abstract h(): void;
  i() {}
}
class None { j() {} }
`
	want := map[string][]string{
		"Cats": {"Controller('cats')"}, "Cats.constructor": nil, "Cats.a": {"Get('a')"}, "Cats.b": {"Post('b')", "Guard(Admin)"}, "Cats.c": nil,
		"Cats.d": {"Column()"}, "Cats.e": {"Column({ a: 1 })"}, "Cats.f": nil, "Cats.g": {"Get('g')"},
		"Plain": {"Injectable()"}, "L": {"Late()"}, "Abs": {"Entity()"}, "Abs.h": {"Hook()"}, "Abs.i": nil, "None": nil, "None.j": nil,
	}
	got := jsAnnotations(t, src)
	for name, w := range want {
		g, ok := got[name]
		if !ok {
			t.Errorf("%s is not extracted", name)
		} else if len(g)+len(w) > 0 && !reflect.DeepEqual(g, w) {
			t.Errorf("%s: %q, want %q", name, g, w)
		}
	}
}

// One class of 8,000 methods took 20 seconds.
func TestJSLargeClass(t *testing.T) {
	var b strings.Builder
	b.WriteString("class A {\n")
	for i := 0; i < 8000; i++ {
		fmt.Fprintf(&b, "  m%d(a: number) { return this.m%d(a); }\n", i, i+1)
	}
	b.WriteString("}\n")
	began := time.Now()
	jsAnnotations(t, b.String())
	took := time.Since(began)
	t.Log(took)
	if took > 8*time.Second {
		t.Errorf("took %s", took)
	}
}
