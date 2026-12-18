// Package domless renders diagrams with mermaid.js itself, without a browser
// and without a DOM.
//
// mermaid 13 can lay out and serialise a diagram with no document: in its
// deterministic mode it measures text against font metric tables built into
// the bundle instead of a canvas, and returns the SVG as a string. This
// package runs the mermaid.js bundle embedded in the root package in [goja], a
// JavaScript engine written in pure Go, in that mode. It needs neither Chrome
// nor a merman binary nor cgo, and unlike the merman backends its output is
// mermaid's own.
//
// Two things set it apart from the chrome backend. Text is measured from the
// bundled tables, not from fonts installed on the machine, so the layout is the
// same everywhere but can differ slightly from what a browser would measure.
// And it renders SVG only: with no browser to rasterise the SVG, the PNG
// methods return [mermaid_go.ErrUnsupportedFormat].
//
// It is a separate package so that only programs which use it link goja.
//
// [goja]: https://github.com/dop251/goja
package domless

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"

	mermaid_go "github.com/dreampuf/mermaid.go"
	"github.com/dreampuf/mermaid.go/internal/render"
)

// Engine renders diagrams with mermaid.js in pooled goja runtimes. It satisfies
// [mermaid_go.Renderer].
//
// A goja runtime is single-threaded, so the engine keeps a pool of them, built
// on demand, and runs up to [WithConcurrency] renders at once. A runtime whose
// render was abandoned is discarded, since mermaid may have been left part-way
// through.
type Engine struct {
	program *goja.Program
	// setup initialises mermaid in a fresh runtime: the initialize call, then
	// the caller's statements.
	setup []string

	// sem bounds how many renders run at once; idle holds runtimes between
	// renders, at most as many as sem allows to run.
	sem  chan struct{}
	idle chan *instance

	ctx    context.Context
	cancel context.CancelFunc

	renderTimeout  atomic.Int64
	startupTimeout time.Duration
}

var _ mermaid_go.Renderer = (*Engine)(nil)

type engineConfig struct {
	source         string
	config         []byte
	theme          string
	statements     []string
	concurrency    int
	startupTimeout time.Duration
}

// Option configures an Engine at construction.
type Option func(*engineConfig)

// WithSource supplies a mermaid.js bundle to run instead of the one embedded
// in the root package, which [mermaid_go.MermaidJS] returns. It must be mermaid
// 13 or later, the first release able to render without a DOM, and a build that
// defines the mermaid global, such as mermaid.min.js.
func WithSource(js string) Option {
	return func(c *engineConfig) { c.source = js }
}

// WithConfig supplies a mermaid configuration object as JSON, passed to
// mermaid.initialize in every runtime. New fails with
// [mermaid_go.ErrMermaidNotReady] if it is not a JSON object. The engine
// always sets startOnLoad to false and deterministic to true over it: there is
// no document to scan, and no canvas to measure text with.
func WithConfig(config []byte) Option {
	return func(c *engineConfig) { c.config = config }
}

// WithTheme selects a mermaid theme. It takes precedence over a theme in
// WithConfig.
func WithTheme(theme string) Option {
	return func(c *engineConfig) { c.theme = theme }
}

// WithStatements runs JavaScript statements in every runtime once mermaid has
// been initialised, as the statements passed to [mermaid_go.NewRenderEngine]
// do. The runtime has no DOM, no timers and no network. A statement that throws
// fails New with [mermaid_go.ErrMermaidNotReady].
func WithStatements(statements ...string) Option {
	return func(c *engineConfig) { c.statements = append(c.statements, statements...) }
}

// WithConcurrency bounds how many renders run at once, and so how many
// runtimes the engine keeps, defaulting to GOMAXPROCS. Each runtime holds its
// own copy of mermaid's heap. A value <= 0 restores the default.
func WithConcurrency(n int) Option {
	return func(c *engineConfig) { c.concurrency = n }
}

// WithStartupTimeout bounds compiling the bundle and building the first
// runtime when the supplied context has no deadline of its own, defaulting to
// [mermaid_go.DefaultStartupTimeout]. It also bounds building a replacement
// runtime during a render.
func WithStartupTimeout(d time.Duration) Option {
	return func(c *engineConfig) { c.startupTimeout = d }
}

// New compiles the mermaid.js bundle and builds one runtime from it, so a bundle
// that does not define mermaid, a configuration mermaid rejects or a statement
// that throws is reported here, with [mermaid_go.ErrMermaidNotReady], rather
// than on the first render. The runtime is kept for that render.
//
// ctx governs the engine's whole lifetime, as it does for
// [mermaid_go.NewRenderEngine]: when it is done the engine closes and every
// later render fails with [mermaid_go.ErrEngineClosed]. For a long-lived engine
// prefer context.Background() and let each render carry its own deadline; to
// bound only start-up, pass WithStartupTimeout.
func New(ctx context.Context, opts ...Option) (_ *Engine, err error) {
	cfg := &engineConfig{startupTimeout: mermaid_go.DefaultStartupTimeout}
	for _, opt := range opts {
		opt(cfg)
	}
	if cfg.concurrency <= 0 {
		cfg.concurrency = runtime.GOMAXPROCS(0)
	}

	initialize, err := initializeCall(cfg.config, cfg.theme)
	if err != nil {
		return nil, err
	}

	startCtx, cancel := render.StartupContext(ctx, cfg.startupTimeout)
	defer cancel()

	program, err := compile(startCtx, cfg.source)
	if err != nil {
		return nil, err
	}

	e := &Engine{
		program:        program,
		setup:          append([]string{initialize}, cfg.statements...),
		sem:            make(chan struct{}, cfg.concurrency),
		idle:           make(chan *instance, cfg.concurrency),
		startupTimeout: cfg.startupTimeout,
	}
	e.ctx, e.cancel = context.WithCancel(ctx)
	e.renderTimeout.Store(int64(mermaid_go.DefaultRenderTimeout))
	defer func() {
		if err != nil {
			e.Cancel()
		}
	}()

	inst, err := e.newInstance(startCtx)
	if err != nil {
		return nil, err
	}
	e.put(inst)
	return e, nil
}

// initializeCall builds the mermaid.initialize call every runtime starts with.
func initializeCall(config []byte, theme string) (string, error) {
	site := map[string]json.RawMessage{}
	if len(config) > 0 {
		if err := json.Unmarshal(config, &site); err != nil || site == nil {
			return "", fmt.Errorf("%w: mermaid configuration is not a JSON object", mermaid_go.ErrMermaidNotReady)
		}
	}
	if theme != "" {
		// A string always marshals.
		site["theme"], _ = json.Marshal(theme)
	}
	site["startOnLoad"] = json.RawMessage("false")
	site["deterministic"] = json.RawMessage("true")
	// Values decoded as raw JSON marshal back unchanged.
	encoded, _ := json.Marshal(site)
	return fmt.Sprintf("mermaid.initialize(%s)", encoded), nil
}

var (
	embeddedOnce    sync.Once
	embeddedProgram *goja.Program
	embeddedErr     error
)

// compile compiles source, or the embedded bundle when source is empty. The
// embedded bundle is compiled once per process, since that takes the better
// part of a second and the result is shared safely between runtimes. goja
// cannot interrupt a compilation, so one that outlives ctx is left to finish in
// the background and New reports the context's error.
func compile(ctx context.Context, source string) (*goja.Program, error) {
	program, err := await(ctx, func() (*goja.Program, error) {
		if source != "" {
			return goja.Compile("mermaid.min.js", source, false)
		}
		embeddedOnce.Do(func() {
			embeddedProgram, embeddedErr = goja.Compile("mermaid.min.js", mermaid_go.MermaidJS(), false)
		})
		return embeddedProgram, embeddedErr
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: compile mermaid.js: %w", mermaid_go.ErrMermaidNotReady, err)
	}
	return program, nil
}

// maxCallStackSize bounds a runtime's JavaScript call stack. Without it goja
// grows the stack without limit, and runaway recursion through a built-in such
// as forEach would overflow the Go stack, which no recover can catch.
const maxCallStackSize = 10000

// prelude stands in for the timers mermaid's bundle races its work against.
// The runtime has no event loop, so they never fire: a render simply waits on
// its own work.
var prelude = goja.MustCompile("prelude.js", `(() => {
	let timer = 0;
	globalThis.setTimeout ??= () => ++timer;
	globalThis.clearTimeout ??= () => {};
})();`, false)

// await runs fn on a goroutine of its own and returns its result, or ctx's
// error as soon as ctx ends, whichever is first. When ctx wins, fn is left to
// finish in the background, and late, if not nil, receives what it returns.
func await[T any](ctx context.Context, fn func() (T, error), late func(T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := fn()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		if late != nil {
			go func() {
				r := <-done
				late(r.v, r.err)
			}()
		}
		var zero T
		return zero, ctx.Err()
	}
}

// guard runs fn, which drives vm, under await. Interrupt cannot stop goja's
// built-ins -- a backtracking regular expression, say -- so not waiting on fn
// past ctx is what keeps the caller's deadline and Cancel honest. A panic in
// goja is returned as an error rather than taking the process down.
//
// ok reports that fn returned normally; when it is false vm has been
// interrupted and must not be used again.
func guard[T any](ctx context.Context, vm *goja.Runtime, fn func() (T, error)) (v T, ok bool, err error) {
	type result struct {
		v  T
		ok bool
	}
	r, err := await(ctx, func() (r result, err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("goja panicked: %v", p)
			}
		}()
		r.v, err = fn()
		r.ok = true
		return r, err
	}, nil)
	if !r.ok {
		vm.Interrupt(err)
	}
	return r.v, r.ok, err
}

// instance is one goja runtime with mermaid loaded and initialised.
type instance struct {
	vm      *goja.Runtime
	mermaid *goja.Object
	render  goja.Callable
}

// newInstance builds a runtime and initialises mermaid in it, giving up if ctx
// ends first.
func (e *Engine) newInstance(ctx context.Context) (*instance, error) {
	vm := goja.New()
	vm.SetMaxCallStackSize(maxCallStackSize)
	inst, _, err := guard(ctx, vm, func() (*instance, error) {
		// The browser bundle publishes mermaid on window.
		if err := vm.Set("window", vm.GlobalObject()); err != nil {
			return nil, err
		}
		if _, err := vm.RunProgram(prelude); err != nil {
			return nil, fmt.Errorf("install prelude: %w", err)
		}
		if _, err := vm.RunProgram(e.program); err != nil {
			return nil, fmt.Errorf("load mermaid.js: %w", err)
		}
		mermaid, ok := vm.Get("mermaid").(*goja.Object)
		if !ok {
			return nil, errors.New("load mermaid.js: the bundle did not define a mermaid object")
		}
		for _, stmt := range e.setup {
			if _, err := vm.RunString(stmt); err != nil {
				return nil, fmt.Errorf("initialise mermaid: %w", err)
			}
		}
		// Looked up after the statements, which may wrap it.
		render, ok := goja.AssertFunction(mermaid.Get("render"))
		if !ok {
			return nil, errors.New("initialise mermaid: mermaid.render is not a function")
		}
		return &instance{vm: vm, mermaid: mermaid, render: render}, nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", mermaid_go.ErrMermaidNotReady, err)
	}
	return inst, nil
}

// RenderError is the detail of an [mermaid_go.ErrRenderException] from this
// backend: what mermaid threw or rejected the render with. errors.As finds it.
type RenderError struct {
	// Message is the thrown value as a string, such as mermaid's parse error
	// with its position in the source.
	Message string
	// Stack is the JavaScript stack, when the thrown value carried one.
	Stack string
}

func (e *RenderError) Error() string { return e.Message }

func renderError(v goja.Value) error {
	re := &RenderError{Message: v.String()}
	if obj, ok := v.(*goja.Object); ok {
		if stack := obj.Get("stack"); stack != nil && !goja.IsUndefined(stack) && !goja.IsNull(stack) {
			re.Stack = stack.String()
		}
	}
	return fmt.Errorf("%w: %w", mermaid_go.ErrRenderException, re)
}

// execute renders content to SVG in this runtime. reusable reports whether the
// runtime may serve another render: it may after a success or after mermaid
// rejected the diagram, but not after a render that was abandoned, panicked,
// overflowed the stack or never settled, which may have left mermaid part-way
// through.
func (inst *instance) execute(ctx context.Context, content string) (svg string, reusable bool, err error) {
	type rendered struct {
		svg      string
		reusable bool
	}
	rejected := func(err error) (rendered, error) { return rendered{reusable: true}, err }
	vm := inst.vm
	r, ok, err := guard(ctx, vm, func() (rendered, error) {
		// goja settles the promise before the outermost call returns, running
		// every job mermaid queued: with no timers or I/O there is nothing to
		// wait for afterwards.
		result, err := inst.render(inst.mermaid, vm.ToValue(mermaid_go.DefaultMermanSvgID), vm.ToValue(content))
		if err != nil {
			if exception, ok := errors.AsType[*goja.Exception](err); ok {
				return rejected(renderError(exception.Value()))
			}
			// The diagram's fault, as V8's RangeError is under chrome.
			if _, overflow := errors.AsType[*goja.StackOverflowError](err); overflow {
				return rendered{}, fmt.Errorf("%w: %w", mermaid_go.ErrRenderException, err)
			}
			return rendered{}, err
		}
		promise, ok := result.Export().(*goja.Promise)
		if !ok {
			return rejected(fmt.Errorf("%w: mermaid.render returned %s, not a promise", mermaid_go.ErrRenderException, result))
		}
		switch promise.State() {
		case goja.PromiseStateRejected:
			return rejected(renderError(promise.Result()))
		case goja.PromiseStatePending:
			return rendered{}, fmt.Errorf("%w: mermaid.render did not settle; the diagram needs something only a browser provides", mermaid_go.ErrRenderException)
		}
		obj, ok := promise.Result().(*goja.Object)
		if !ok {
			return rejected(fmt.Errorf("%w: mermaid.render resolved to %s, not a result object", mermaid_go.ErrRenderException, promise.Result()))
		}
		svg := obj.Get("svg")
		if svg == nil || goja.IsUndefined(svg) {
			return rejected(fmt.Errorf("%w: mermaid.render returned no svg", mermaid_go.ErrRenderException))
		}
		return rendered{svg.String(), true}, nil
	})
	return r.svg, ok && r.reusable, err
}

// SetRenderTimeout overrides [mermaid_go.DefaultRenderTimeout] for subsequent
// renders. A value <= 0 disables the per-render deadline.
func (e *Engine) SetRenderTimeout(d time.Duration) {
	e.renderTimeout.Store(int64(d))
}

// Cancel closes the engine. Renders in flight are interrupted, and every later
// render fails with [mermaid_go.ErrEngineClosed]. Calling it more than once is
// harmless.
func (e *Engine) Cancel() { e.cancel() }

// Render renders content to SVG. It is equivalent to RenderContext with a
// background context.
func (e *Engine) Render(content string, opts ...mermaid_go.RenderOption) (string, error) {
	return e.RenderContext(context.Background(), content, opts...)
}

// RenderContext renders content to SVG, giving up if ctx is cancelled. The
// context covers the wait for a free runtime as well as the render itself, and
// its deadline applies if it is sooner than the engine's render timeout. Only
// cancellation and the deadline are taken from ctx; its values are not.
func (e *Engine) RenderContext(ctx context.Context, content string, opts ...mermaid_go.RenderOption) (string, error) {
	renderOpts := render.NewOptions(opts)
	svg, err := e.run(ctx, renderOpts, content)
	if err != nil {
		return "", err
	}
	if renderOpts.Bundle {
		return render.BundleSource(svg, content)
	}
	return svg, nil
}

// errNoPng is what the PNG methods return.
var errNoPng = fmt.Errorf("%w: the domless backend renders SVG only, having no browser to rasterise it", mermaid_go.ErrUnsupportedFormat)

// RenderAsPng returns [mermaid_go.ErrUnsupportedFormat].
func (e *Engine) RenderAsPng(string, ...mermaid_go.RenderOption) ([]byte, *mermaid_go.BoxModel, error) {
	return nil, nil, errNoPng
}

// RenderAsPngContext returns [mermaid_go.ErrUnsupportedFormat].
func (e *Engine) RenderAsPngContext(context.Context, string, ...mermaid_go.RenderOption) ([]byte, *mermaid_go.BoxModel, error) {
	return nil, nil, errNoPng
}

// RenderAsScaledPng returns [mermaid_go.ErrUnsupportedFormat].
func (e *Engine) RenderAsScaledPng(string, float64, ...mermaid_go.RenderOption) ([]byte, *mermaid_go.BoxModel, error) {
	return nil, nil, errNoPng
}

// RenderAsScaledPngContext returns [mermaid_go.ErrUnsupportedFormat].
func (e *Engine) RenderAsScaledPngContext(context.Context, string, float64, ...mermaid_go.RenderOption) ([]byte, *mermaid_go.BoxModel, error) {
	return nil, nil, errNoPng
}

// run renders content on a pooled runtime.
func (e *Engine) run(caller context.Context, opts *render.Options, content string) (string, error) {
	release, err := render.AcquireSlot(caller, e.ctx, e.sem)
	if err != nil {
		return "", err
	}
	defer release()

	runCtx, cancel := render.DeriveContext(e.ctx, caller, opts.TimeoutOr(&e.renderTimeout))
	defer cancel()

	inst, err := e.instance(runCtx)
	if err != nil {
		return "", e.runErr(caller, runCtx, err)
	}
	// A render whose context ended while it waited for a runtime leaves the
	// runtime untouched for the next.
	if err := runCtx.Err(); err != nil {
		e.put(inst)
		return "", e.runErr(caller, runCtx, err)
	}
	svg, reusable, err := inst.execute(runCtx, content)
	if reusable {
		e.put(inst)
	}
	if err != nil {
		return "", e.runErr(caller, runCtx, err)
	}
	return svg, nil
}

// instance takes an idle runtime, or builds one if none is idle. The build runs
// under the engine's lifetime rather than the render's deadline: charged to a
// tight deadline it could be cut short every time and the pool would never
// refill. The render does not wait past its own context for it, though; a
// runtime it gave up on joins the pool when it is ready.
func (e *Engine) instance(ctx context.Context) (*instance, error) {
	select {
	case inst := <-e.idle:
		return inst, nil
	default:
	}
	return await(ctx, func() (*instance, error) {
		buildCtx, cancel := render.StartupContext(e.ctx, e.startupTimeout)
		defer cancel()
		return e.newInstance(buildCtx)
	}, func(inst *instance, err error) {
		if err == nil {
			e.put(inst)
		}
	})
}

// put returns a runtime to the pool, unless the engine is closed or the pool is
// already full, which a runtime built for a render that gave up on it can find.
func (e *Engine) put(inst *instance) {
	if e.ctx.Err() != nil {
		return
	}
	select {
	case e.idle <- inst:
	default:
	}
}

// runErr classifies a failed render. An interrupted render reports only that it
// was interrupted; the context knows whether the deadline passed, the caller
// gave up or the engine closed.
func (e *Engine) runErr(caller, runCtx context.Context, err error) error {
	if !errors.Is(err, mermaid_go.ErrRenderException) {
		if ctxErr := runCtx.Err(); ctxErr != nil {
			err = ctxErr
		}
	}
	return render.ClassifyErr(caller, e.ctx, err)
}
