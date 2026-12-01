package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

type CapturedExample struct {
	Name       string              `json:"name"`
	Title      string              `json:"title"`
	Transport  string              `json:"transport"`
	Statements []CapturedStatement `json:"statements"`
	Summary    string              `json:"-"`
}

type CapturedStatement struct {
	Label    string         `json:"label"`
	SQL      string         `json:"sql"`
	Params   map[string]any `json:"params"`
	Settings map[string]any `json:"settings"`
	Format   string         `json:"format"`
}

func exampleDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "examples"))
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, entry.Name())
		}
	}
	return dirs, nil
}

func captureAllExamples(ctx context.Context, root string) ([]CapturedExample, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	dirs, err := exampleDirs(root)
	if err != nil {
		return nil, err
	}
	var runnable []string
	for _, dir := range dirs {
		mainFile := filepath.Join(root, "examples", dir, "main.go")
		info, err := os.Stat(mainFile)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			runnable = append(runnable, dir)
		}
	}

	examples := make([]CapturedExample, len(runnable))
	errs := make([]error, len(runnable))
	slots := make(chan struct{}, max(1, runtime.GOMAXPROCS(0)))
	var wg sync.WaitGroup
	for i, dir := range runnable {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			examples[i], errs[i] = captureExample(ctx, root, dir)
		})
	}
	wg.Wait()
	return examples, errors.Join(errs...)
}

func captureExample(ctx context.Context, root, dir string) (CapturedExample, error) {
	source := path.Join("examples", dir)
	readme, err := readMarkdown(root, path.Join(source, "README.md"))
	if err != nil {
		return CapturedExample{}, err
	}
	var summary string
	for i, line := range readme {
		if !line.fenced && heading(line.text, 1) != "" {
			summary = firstProse(readme[i+1:])
			break
		}
	}
	if summary == "" {
		return CapturedExample{}, fmt.Errorf("%s/README.md: missing prose after the H1", source)
	}
	for _, file := range []string{"example_test.go", "example_e2e_test.go"} {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(path.Join(source, file))))
		if err != nil {
			return CapturedExample{}, err
		}
		if !info.Mode().IsRegular() {
			return CapturedExample{}, fmt.Errorf("%s/%s: expected a regular file", source, file)
		}
	}

	cmd := exec.CommandContext(ctx, "go", "run", "./"+source, "-capture-json")
	cmd.Dir = root
	cmd.Env = append(cmd.Environ(), "GOWORK=off")
	output, err := cmd.Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return CapturedExample{}, fmt.Errorf("%s: capture failed: %w\n%s", source, err, bytes.TrimSpace(exit.Stderr))
		}
		return CapturedExample{}, fmt.Errorf("%s: capture failed: %w", source, err)
	}
	example, err := decodeCapture(output, dir)
	if err != nil {
		return CapturedExample{}, fmt.Errorf("%s: %w", source, err)
	}
	example.Summary = summary
	return example, nil
}

func decodeCapture(data []byte, dir string) (CapturedExample, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var example CapturedExample
	if err := decoder.Decode(&example); err != nil {
		return CapturedExample{}, fmt.Errorf("decode capture JSON: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return CapturedExample{}, errors.New("unexpected data after capture JSON")
	}
	if example.Name == "" || example.Name != dir {
		return CapturedExample{}, fmt.Errorf("capture name %q does not match directory %q", example.Name, dir)
	}
	if strings.TrimSpace(example.Title) == "" || strings.TrimSpace(example.Transport) == "" || len(example.Statements) == 0 {
		return CapturedExample{}, errors.New("capture requires a title, transport, and at least one statement")
	}
	for i, stmt := range example.Statements {
		if strings.TrimSpace(stmt.SQL) == "" {
			return CapturedExample{}, fmt.Errorf("capture statement %d has empty SQL", i+1)
		}
	}
	return example, nil
}

func renderStatements(example CapturedExample) string {
	var out strings.Builder
	for i, stmt := range example.Statements {
		if i > 0 {
			out.WriteByte('\n')
		}
		if stmt.Label != "" {
			fmt.Fprintf(&out, "**%s**\n\n", stmt.Label)
		}
		var sql strings.Builder
		sql.WriteString(strings.TrimRight(normalizeLF(stmt.SQL), "\n"))
		sql.WriteByte('\n')
		for _, group := range []struct {
			label  string
			values map[string]any
		}{{"param", stmt.Params}, {"setting", stmt.Settings}} {
			for _, key := range slices.Sorted(maps.Keys(group.values)) {
				value, ok := group.values[key].(string)
				if ok {
					value = strings.ReplaceAll(normalizeLF(value), "\n", `\n`)
				} else {
					// Values only come from the JSON decoder, so they can always be encoded.
					data, _ := json.Marshal(group.values[key])
					value = string(data)
				}
				fmt.Fprintf(&sql, "-- %s %s = %s\n", group.label, key, value)
			}
		}
		if stmt.Format != "" {
			fmt.Fprintf(&sql, "-- format = %s\n", stmt.Format)
		}
		fence := "~~~"
		for strings.Contains(sql.String(), fence) {
			fence += "~"
		}
		if fence == "~~~" && !strings.Contains(sql.String(), "```") {
			fence = "```"
		}
		fmt.Fprintf(&out, "%ssql\n%s%s\n", fence, sql.String(), fence)
	}
	return out.String()
}

func renderExampleIndex(examples []CapturedExample) string {
	var out strings.Builder
	out.WriteString(generated + "\n\n# go-ckom Examples\n")
	for _, example := range examples {
		source := path.Join("examples", example.Name)
		base := rebaseTarget(source+"/", ".", "docs/examples", nil)
		summary := rewriteInlineLinks(example.Summary, func(target string) string {
			return rebaseTarget(target, source, "docs/examples", nil)
		})
		fmt.Fprintf(&out, "\n## %s\n\n%s\n\nTransport: `%s`\n\n", example.Title, summary, example.Transport)
		fmt.Fprintf(&out, "[README](%[1]sREADME.md) · [Source](%[1]smain.go) · [Offline tests](%[1]sexample_test.go) · [E2E tests](%[1]sexample_e2e_test.go)\n\n", base)
		fmt.Fprintf(&out, "From the repository root:\n\n```sh\ngo run ./%[1]s\ngo run ./%[1]s -capture-json\ngo test -race ./%[1]s\nCKOM_E2E=1 go test -tags=e2e ./%[1]s\n```\n\n", source)
		out.WriteString(renderStatements(example))
	}
	return out.String()
}
