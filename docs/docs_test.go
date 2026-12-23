package docs_test

import (
	"cmp"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/ecospec/go-ckom"

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func readDoc(t *testing.T, root, name string, optional bool) ([]string, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name))
	if optional && errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n"), true
}

func TestDocGoFencesCompile(t *testing.T) {
	root := repoRoot(t)
	tmp := t.TempDir()
	writeFile(t, filepath.Join(tmp, "go.mod"), fmt.Sprintf(
		"module docsnippets\n\ngo 1.27\n\nrequire %s v0.0.0\nreplace %s => %s\n",
		module, module, strconv.Quote(filepath.ToSlash(root))))

	snippets := make(map[string]string)
	for _, corpus := range []struct {
		files []string
		glob  string
	}{
		{[]string{"README.md", "docs/architecture.md"}, "docs/src/en/*.md"},
		{[]string{"README.zh-CN.md"}, "docs/src/zh-hans/*.md"},
	} {
		files, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(corpus.glob)))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			rel, err := filepath.Rel(root, file)
			if err != nil {
				t.Fatal(err)
			}
			corpus.files = append(corpus.files, rel)
		}
		seen := make(map[string]string)
		for _, name := range corpus.files {
			lines, ok := readDoc(t, root, name, name == "README.zh-CN.md")
			if !ok {
				continue
			}
			scanDoc(lines, func(start, end int, info string) {
				if info == "" || strings.Fields(info)[0] != "go" {
					return
				}
				location := fmt.Sprintf("%s:%d", filepath.ToSlash(name), start+1)
				id, valid := fenceAttribute(info, "id")
				if !valid || strings.TrimSpace(id) == "" {
					t.Fatalf("%s: Go fence lacks id=\"...\"", location)
				}
				location += fmt.Sprintf(" (Go fence %q)", id)
				if previous, ok := seen[id]; ok {
					t.Fatalf("%s: duplicate ID, first used at %s", location, previous)
				}
				seen[id] = location
				if kind, valid := fenceAttribute(info, "kind"); !valid || (kind != "" && kind != "program" && kind != "package") {
					t.Fatalf("%s: invalid kind %q", location, kind)
				} else if end == len(lines) {
					t.Fatalf("%s: unclosed Go fence", location)
				} else {
					indent := leadingSpaces(lines[start])
					var code strings.Builder
					fmt.Fprintf(&code, "//line %s:%d\n", filepath.Join(root, name), start+2)
					for _, line := range lines[start+1 : end] {
						code.WriteString(line[min(indent, leadingSpaces(line)):])
						code.WriteByte('\n')
					}
					parsed, err := parser.ParseFile(token.NewFileSet(), name, code.String(), parser.AllErrors)
					if err != nil {
						t.Fatalf("%s: %v", location, err)
					}
					if kind == "package" && parsed.Name.Name == "main" {
						t.Fatalf("%s: kind=%q must declare a non-main package", location, kind)
					}
					if (kind == "" || kind == "program") && parsed.Name.Name != "main" {
						t.Fatalf("%s: kind=%q must declare package main, got %q", location, kind, parsed.Name.Name)
					}
					for _, spec := range parsed.Imports {
						importPath, err := strconv.Unquote(spec.Path.Value)
						if err != nil {
							t.Fatalf("%s: invalid import path %s", location, spec.Path.Value)
						}
						for segment := range strings.SplitSeq(importPath, "/") {
							if segment == "internal" {
								t.Fatalf("%s: internal import %q", location, importPath)
							}
						}
					}
					dir := fmt.Sprintf("snippet%03d", len(snippets))
					writeFile(t, filepath.Join(tmp, dir, "snippet.go"), code.String())
					snippets[dir] = location
				}
			}, nil)
		}
	}
	if len(snippets) == 0 {
		t.Fatal("no Go code fences found to compile")
	}

	// Keep the executable name away from the source directory when there is only one snippet.
	outputDir := filepath.Join(tmp, "bin") + string(filepath.Separator)
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", outputDir, "./...")
	cmd.Dir = tmp
	cmd.Env = append(cmd.Environ(), "GOWORK=off")
	if output, err := cmd.CombinedOutput(); err != nil {
		var failed []string
		for _, dir := range snippetPath.FindAllStringSubmatch(string(output), -1) {
			key := cmp.Or(dir[1], dir[2])
			if location, ok := snippets[key]; ok {
				failed = append(failed, location)
				delete(snippets, key)
			}
		}
		t.Fatalf("go build ./...: %v\n%s\n%s", err, strings.Join(failed, "\n"), output)
	}
}

var (
	snippetPath    = regexp.MustCompile(`\bdocsnippets/(snippet[0-9]+)\b|\b(snippet[0-9]+)/snippet\.go\b`)
	fenceAttrs     = regexp.MustCompile(`[ \t]+([A-Za-z]+)=("[^"]*"[^ \t]*|[^ \t]*)`)
	urlScheme      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
	linkEnd        = regexp.MustCompile(`^(?:[ \t\n]+(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|\((?:[^)\\]|\\.)*\)))?[ \t\n]*\)`)
	markdownEscape = regexp.MustCompile(`\\([[:punct:]])`)
)

func fenceAttribute(info, key string) (string, bool) {
	for _, attribute := range fenceAttrs.FindAllStringSubmatch(info, -1) {
		if attribute[1] == key {
			value, opening := strings.CutPrefix(attribute[2], `"`)
			value, closing := strings.CutSuffix(value, `"`)
			return value, opening && closing && !strings.ContainsRune(value, '"')
		}
	}
	return "", true
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDocRelativeLinksResolve(t *testing.T) {
	root := repoRoot(t)
	check := func(name string, optional bool) {
		lines, ok := readDoc(t, root, name, optional)
		if !ok {
			return
		}
		scanDoc(lines, nil, func(first int, text string) {
			visitLinks(text, func(start int, target string) {
				if err := checkLink(root, name, target); err != nil {
					t.Errorf("%s:%d: link %q: %v", filepath.ToSlash(name), first+strings.Count(text[:start], "\n")+1, target, err)
				}
			})
		})
	}
	check("README.md", false)
	check("README.zh-CN.md", true)
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && filepath.Ext(file) == ".md" {
			name, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			check(name, false)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func checkLink(root, name, target string) error {
	if target == "" || strings.HasPrefix(target, "/") || urlScheme.MatchString(target) {
		return nil
	}
	if end := strings.IndexAny(target, "?#"); end >= 0 {
		target = target[:end]
	}
	if target == "" {
		return nil
	}
	decoded, err := url.PathUnescape(markdownEscape.ReplaceAllString(target, "$1"))
	if err != nil {
		return err
	}
	file := filepath.Join(root, filepath.Dir(name), filepath.FromSlash(decoded))
	rel, err := filepath.Rel(root, file)
	if err != nil || !filepath.IsLocal(rel) || filepath.IsAbs(filepath.FromSlash(decoded)) {
		return errors.New("path leaves the repository")
	}
	if _, err := os.Stat(file); err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(file)
	if err != nil {
		return err
	}
	rel, err = filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(rel) {
		return errors.New("path resolves outside the repository")
	}
	return nil
}

func TestDocgenCheckAndI18n(t *testing.T) {
	root := repoRoot(t)
	executable := filepath.Join(t.TempDir(), "docgen")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", executable, "./cmd/docgen")
	cmd.Dir = root
	cmd.Env = append(cmd.Environ(), "GOWORK=off")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build docgen: %v\n%s", err, output)
	}
	for _, flag := range []string{"--check", "--check-i18n"} {
		t.Run(flag, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), executable, "--root", root, flag)
			cmd.Dir = root
			cmd.Env = append(cmd.Environ(), "GOWORK=off")
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("docgen %s: %v\n%s", flag, err, output)
			}
		})
	}
}

func TestGeneratedV2APIGenericMethods(t *testing.T) {
	root := repoRoot(t)
	data, err := os.ReadFile(filepath.Join(root, "docs", "api.md"))
	if err != nil {
		t.Fatalf("read docs/api.md: %v", err)
	}
	content := string(data)
	for _, want := range []string{
		"github.com/ecospec/go-ckom/cktype",
		"github.com/ecospec/go-ckom/expr",
		"github.com/ecospec/go-ckom/schema",
		"github.com/ecospec/go-ckom/query",
		"github.com/ecospec/go-ckom/cksql",
		"github.com/ecospec/go-ckom/ckadmin",
		"github.com/ecospec/go-ckom/ckexec",
		"github.com/ecospec/go-ckom/ckexec/ckotel",
		"github.com/ecospec/go-ckom/ckexec/native",
		"github.com/ecospec/go-ckom/ckexec/ckhttp",
		"github.com/ecospec/go-ckom/ckexec/stdsql",
		"github.com/ecospec/go-ckom/contrib/otel",
		"github.com/ecospec/go-ckom/contrib/clickhousev2",
		"github.com/ecospec/go-ckom/contrib/chgo",
		"func (q Query[C]) Pipe[A any](",
		"func (e Expr[T]) Cast[U any](",
		"func (e Expr[T]) TryCast[U any](",
		"func (d *Def[C]) Col[T any](",
		"func (b *InsertBlock) Col[T any](",
		"func (b *Binder[R]) Bind[T any](",
		"func (c TableCTE) Col[T any](",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("docs/api.md missing %q", want)
		}
	}
}

// scanDoc keeps fence bodies separate from prose and reports zero-based source lines.
func scanDoc(lines []string, fence func(start, end int, info string), prose func(first int, text string)) {
	for i := 0; i < len(lines); {
		marker, info := fencePrefix(lines[i])
		if marker == "" || (marker[0] == '`' && strings.ContainsRune(info, '`')) {
			start := i
			for i++; i < len(lines) && strings.TrimSpace(lines[i]) != ""; i++ {
				next, info := fencePrefix(lines[i])
				if next != "" && (next[0] != '`' || !strings.ContainsRune(info, '`')) {
					break
				}
			}
			if prose != nil {
				prose(start, strings.Join(lines[start:i], "\n"))
			}
			continue
		}
		start := i
		for i++; i < len(lines); i++ {
			close, info := fencePrefix(lines[i])
			if len(close) >= len(marker) && close[0] == marker[0] && info == "" {
				break
			}
		}
		if fence != nil {
			fence(start, i, info)
		}
		i++
	}
}

func leadingSpaces(line string) int {
	return len(line) - len(strings.TrimLeft(line, " "))
}

func fencePrefix(line string) (string, string) {
	indent := leadingSpaces(line)
	text := line[indent:]
	if indent > 3 || len(text) < 3 || (text[0] != '`' && text[0] != '~') {
		return "", ""
	}
	n := len(text) - len(strings.TrimLeft(text, text[:1]))
	if n < 3 {
		return "", ""
	}
	return text[:n], strings.TrimSpace(text[n:])
}

func visitLinks(text string, visit func(start int, target string)) {
	brackets := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\\':
			if i+1 < len(text) && markdownEscape.MatchString(text[i:i+2]) {
				i++
			}
		case '`':
			i = codeSpanEnd(text, i) - 1
		case '[':
			brackets++
		case ']':
			if brackets == 0 {
				continue
			}
			brackets--
			if i+1 < len(text) && text[i+1] == '(' {
				start, end, next, ok := linkDestination(text, i+2)
				if ok {
					visit(start, text[start:end])
					i = next - 1
				}
			}
		}
	}
}

func linkDestination(text string, from int) (start, end, next int, ok bool) {
	start = from + len(text[from:]) - len(strings.TrimLeft(text[from:], " \t\n"))
	if start == len(text) {
		return 0, 0, 0, false
	}
	end = start
	if text[start] == '<' {
		start++
		close := strings.IndexAny(text[start:], "<>\n")
		if close < 0 || text[start+close] != '>' {
			return 0, 0, 0, false
		}
		end = start + close
		next = end + 1
	} else {
		depth := 0
		for end < len(text) {
			c := text[end]
			if c == '\\' && end+1 < len(text) && strings.ContainsRune(`\()<>`, rune(text[end+1])) {
				end += 2
				continue
			}
			if (c == ')' && depth == 0) || strings.ContainsRune(" \t\n", rune(c)) {
				break
			}
			if c == '(' {
				depth++
			} else if c == ')' {
				depth--
			}
			end++
		}
		if depth != 0 {
			return 0, 0, 0, false
		}
		next = end
	}
	length := len(linkEnd.FindString(text[next:]))
	return start, end, next + length, length != 0
}

func codeSpanEnd(text string, start int) int {
	size := len(text[start:]) - len(strings.TrimLeft(text[start:], "`"))
	for next := start + size; next < len(text); {
		offset := strings.IndexByte(text[next:], '`')
		if offset < 0 {
			break
		}
		next += offset
		run := len(text[next:]) - len(strings.TrimLeft(text[next:], "`"))
		if run == size {
			return next + run
		}
		next += run
	}
	return start + size
}
