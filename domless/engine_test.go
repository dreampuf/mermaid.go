package domless

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dop251/goja"

	mermaid_go "github.com/dreampuf/mermaid.go"
	"github.com/dreampuf/mermaid.go/internal/fixtures"
)

func newEngine(t *testing.T, opts ...Option) *Engine {
	t.Helper()
	e, err := New(context.Background(), opts...)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(e.Cancel)
	return e
}

func mustRender(t *testing.T, e *Engine, diagram string, opts ...mermaid_go.RenderOption) string {
	t.Helper()
	svg, err := e.Render(diagram, opts...)
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	return svg
}

// wrapRender is a statement that makes a render of the diagram trigger run
// body instead of mermaid.
func wrapRender(trigger, body string) string {
	return `const original = mermaid.render;
mermaid.render = (id, text, ...rest) => {
	if (text === "` + trigger + `") { ` + body + ` }
	return original(id, text, ...rest);
};`
}

func TestRenderFixtures(t *testing.T) {
	e := newEngine(t)
	for name, diagram := range fixtures.Diagrams {
		t.Run(name, func(t *testing.T) {
			svg := mustRender(t, e, diagram)
			if !strings.HasPrefix(svg, "<svg") || !strings.HasSuffix(svg, "</svg>") {
				t.Errorf("Render() = %.80q..., want an SVG document", svg)
			}
			if !strings.Contains(svg, `id="mermaid"`) {
				t.Errorf("Render() root lacks id=\"mermaid\": %.200q", svg)
			}
		})
	}
}

func TestRenderIsDeterministic(t *testing.T) {
	e := newEngine(t)
	diagram := fixtures.Diagrams["Flowchart"]
	first := mustRender(t, e, diagram)
	other := newEngine(t)
	second := mustRender(t, other, diagram)
	if first != second {
		t.Errorf("two engines rendered the same diagram differently")
	}
}

func TestRenderException(t *testing.T) {
	e := newEngine(t)
	_, err := e.Render("graph TD; A-->")
	if !errors.Is(err, mermaid_go.ErrRenderException) {
		t.Fatalf("Render() error = %v, want ErrRenderException", err)
	}
	var detail *RenderError
	if !errors.As(err, &detail) || !strings.Contains(detail.Message, "line 1") {
		t.Errorf("Render() error = %#v, want a RenderError naming the position", err)
	}
	// The runtime that rejected the diagram is still good.
	if _, err := e.Render(fixtures.Diagrams["Pie"]); err != nil {
		t.Errorf("Render() after a rejected diagram error = %v", err)
	}
}

func TestWithBundle(t *testing.T) {
	e := newEngine(t)
	source := "graph TD; A-->B[\"a < b\"]"
	svg := mustRender(t, e, source, mermaid_go.WithBundle())
	if !strings.Contains(svg, "<desc>graph TD; A--&gt;B[&#34;a &lt; b&#34;]</desc>") {
		t.Errorf("Render(WithBundle) lacks the escaped source in <desc>: %.300q", svg)
	}
}

func TestPngUnsupported(t *testing.T) {
	e := newEngine(t)
	if _, _, err := e.RenderAsPng(fixtures.Diagrams["Pie"]); !errors.Is(err, mermaid_go.ErrUnsupportedFormat) {
		t.Errorf("RenderAsPng() error = %v, want ErrUnsupportedFormat", err)
	}
	if _, _, err := e.RenderAsScaledPngContext(context.Background(), fixtures.Diagrams["Pie"], 2); !errors.Is(err, mermaid_go.ErrUnsupportedFormat) {
		t.Errorf("RenderAsScaledPngContext() error = %v, want ErrUnsupportedFormat", err)
	}
}

func TestConfigAndTheme(t *testing.T) {
	plain := newEngine(t)
	dark := newEngine(t, WithConfig([]byte(`{"theme":"forest"}`)), WithTheme("dark"))
	diagram := fixtures.Diagrams["Flowchart"]
	a := mustRender(t, plain, diagram)
	b := mustRender(t, dark, diagram)
	if a == b {
		t.Errorf("the dark theme rendered the same SVG as the default")
	}
	forest := newEngine(t, WithConfig([]byte(`{"theme":"forest"}`)))
	c := mustRender(t, forest, diagram)
	if b == c {
		t.Errorf("WithTheme did not take precedence over the theme in WithConfig")
	}
}

func TestStartupFailures(t *testing.T) {
	for name, opts := range map[string][]Option{
		"ConfigNotObject": {WithConfig([]byte(`[1]`))},
		"StatementThrows": {WithStatements("throw new Error('boom')")},
		"NoMermaid":       {WithSource("var notMermaid = 1;")},
		"SyntaxError":     {WithSource("function (")},
	} {
		t.Run(name, func(t *testing.T) {
			e, err := New(context.Background(), opts...)
			if err == nil {
				e.Cancel()
				t.Fatal("New() succeeded, want ErrMermaidNotReady")
			}
			if !errors.Is(err, mermaid_go.ErrMermaidNotReady) {
				t.Errorf("New() error = %v, want ErrMermaidNotReady", err)
			}
		})
	}
}

// spin makes a render of the diagram "LOOP" run forever, so a deadline has
// something to interrupt.
var spin = wrapRender("LOOP", "for (;;) {}")

func TestTimeoutInterruptsRender(t *testing.T) {
	e := newEngine(t, WithStatements(spin), WithConcurrency(1))
	start := time.Now()
	_, err := e.Render("LOOP", mermaid_go.WithTimeout(100*time.Millisecond))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Render() error = %v, want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Render() took %v to give up", elapsed)
	}
	// The interrupted runtime is replaced, and the engine renders on.
	if _, err := e.Render(fixtures.Diagrams["Pie"]); err != nil {
		t.Errorf("Render() after a timeout error = %v", err)
	}
}

func TestCallerCancellation(t *testing.T) {
	e := newEngine(t, WithStatements(spin))
	ctx, cancel := context.WithCancelCause(context.Background())
	cause := errors.New("caller gave up")
	time.AfterFunc(50*time.Millisecond, func() { cancel(cause) })
	_, err := e.RenderContext(ctx, "LOOP")
	if !errors.Is(err, cause) {
		t.Errorf("RenderContext() error = %v, want the caller's cause", err)
	}
	if errors.Is(err, mermaid_go.ErrEngineClosed) {
		t.Errorf("RenderContext() error = %v, the engine is not closed", err)
	}
}

func TestCancelClosesEngine(t *testing.T) {
	e := newEngine(t, WithStatements(spin))
	done := make(chan error, 1)
	go func() {
		_, err := e.Render("LOOP", mermaid_go.WithTimeout(0))
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	e.Cancel()
	select {
	case err := <-done:
		if !errors.Is(err, mermaid_go.ErrEngineClosed) {
			t.Errorf("in-flight Render() error = %v, want ErrEngineClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Cancel did not interrupt the render in flight")
	}
	if _, err := e.Render(fixtures.Diagrams["Pie"]); !errors.Is(err, mermaid_go.ErrEngineClosed) {
		t.Errorf("Render() after Cancel error = %v, want ErrEngineClosed", err)
	}
}

func TestConcurrentRenders(t *testing.T) {
	e := newEngine(t, WithConcurrency(4))
	want := map[string]string{}
	for name, diagram := range fixtures.Diagrams {
		svg, err := e.Render(diagram)
		if err != nil {
			t.Fatalf("Render(%s) error = %v", name, err)
		}
		want[name] = svg
	}
	var wg sync.WaitGroup
	for range 4 {
		for name, diagram := range fixtures.Diagrams {
			wg.Go(func() {
				svg, err := e.Render(diagram)
				if err != nil {
					t.Errorf("Render(%s) error = %v", name, err)
				} else if svg != want[name] {
					t.Errorf("Render(%s) differed when run concurrently", name)
				}
			})
		}
	}
	wg.Wait()
}

func BenchmarkRender(b *testing.B) {
	e, err := New(context.Background(), WithConcurrency(1))
	if err != nil {
		b.Fatal(err)
	}
	defer e.Cancel()
	diagram := fixtures.Diagrams["Sequence"]
	for b.Loop() {
		if _, err := e.Render(diagram); err != nil {
			b.Fatal(err)
		}
	}
}

func TestLabelsAreEscaped(t *testing.T) {
	e := newEngine(t)
	for _, label := range []string{`<img src=x onerror=alert(1)>`, `<script>alert(1)</script>`} {
		svg := mustRender(t, e, `graph TD; A["`+label+`"]`)
		if low := strings.ToLower(svg); strings.Contains(low, "<img") || strings.Contains(low, "<script") {
			t.Errorf("Render() let markup from a label through: %q", svg)
		}
	}
}

func TestGuard(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	// Interrupt cannot stop native code; guard must not wait for it.
	_, ok, err := guard(ctx, goja.New(), func() (int, error) {
		time.Sleep(2 * time.Second)
		return 0, nil
	})
	if ok || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Errorf("guard() = ok %v, err %v after %v; want DeadlineExceeded at once", ok, err, time.Since(start))
	}

	_, ok, err = guard(context.Background(), goja.New(), func() (int, error) { panic("boom") })
	if ok || err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("guard() of a panic = ok %v, err %v; want the panic as an error", ok, err)
	}
}

func TestStackOverflowIsAnError(t *testing.T) {
	e := newEngine(t, WithStatements(wrapRender("RECURSE", "const f = () => [0].map(f); f();")))
	if _, err := e.Render("RECURSE"); !errors.Is(err, mermaid_go.ErrRenderException) {
		t.Errorf("Render() error = %v, want ErrRenderException for a stack overflow", err)
	}
	if _, err := e.Render(fixtures.Diagrams["Pie"]); err != nil {
		t.Errorf("Render() after a stack overflow error = %v", err)
	}
}

func TestDeadlineCoversBuildingARuntime(t *testing.T) {
	// Every runtime takes a second to build, and the only one is busy.
	e := newEngine(t, WithConcurrency(2), WithStatements(spin, `const t = Date.now(); while (Date.now() - t < 1000) {}`))
	go func() { _, _ = e.Render("LOOP", mermaid_go.WithTimeout(0)) }()
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	_, err := e.Render(fixtures.Diagrams["Pie"], mermaid_go.WithTimeout(100*time.Millisecond))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Render() error = %v, want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 700*time.Millisecond {
		t.Errorf("Render() waited %v for a runtime to be built, past its 100ms deadline", elapsed)
	}
}
