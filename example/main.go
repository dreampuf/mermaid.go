// Command example renders a diagram to example.svg, example.png and
// example_scaled.png with the backend the -backend flag names.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/dreampuf/mermaid.go"
	"github.com/dreampuf/mermaid.go/domless"
)

// newRenderer starts the named backend.
func newRenderer(ctx context.Context, backend string) (mermaid_go.Renderer, error) {
	switch backend {
	case "mermaid":
		// mermaid.js in a headless chrome
		return mermaid_go.NewRenderEngine(ctx, nil)
	case "domless":
		// mermaid.js without a browser, SVG only
		return domless.New(ctx)
	case "merman":
		// the merman-cli binary on PATH
		return mermaid_go.NewMermanEngine(ctx)
	default:
		return nil, fmt.Errorf("unknown backend %q, want mermaid, domless or merman", backend)
	}
}

func main() {
	backend := flag.String("backend", "mermaid", "render backend: mermaid, domless or merman")
	flag.Parse()

	ctx := context.Background()
	re, err := newRenderer(ctx, *backend)
	if err != nil {
		panic(err)
	}
	defer re.Cancel()

	content := `graph TD;
    A-->B;
    A-->C;
    B-->D;
    C-->D;`

	// get the render result in SVG/XML string
	svg_content, err := re.Render(content, mermaid_go.WithBundle())
	if err != nil {
		panic(err)
	}
	err = os.WriteFile("example.svg", []byte(svg_content), 0644)
	if err != nil {
		panic(err)
	}

	// get the result as PNG bytes
	png_in_bytes, _, err := re.RenderAsPng(content)
	if errors.Is(err, mermaid_go.ErrUnsupportedFormat) {
		fmt.Printf("the %s backend renders SVG only, skipping the PNGs\n", *backend)
		return
	}
	if err != nil {
		panic(err)
	}
	err = os.WriteFile("example.png", png_in_bytes, 0644)
	if err != nil {
		panic(err)
	}

	scaled_png_in_bytes, _, err := re.RenderAsScaledPng(content, 2.0)
	if err != nil {
		panic(err)
	}
	err = os.WriteFile("example_scaled.png", scaled_png_in_bytes, 0644)
	if err != nil {
		panic(err)
	}
}
