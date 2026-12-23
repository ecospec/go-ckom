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

var (
	snippetPath    = regexp.MustCompile(`\bdocsnippets/(snippet[0-9]+)\b|\b(snippet[0-9]+)/snippet\.go\b`)
	fenceAttrs     = regexp.MustCompile(`[ \t]+([A-Za-z]+)=("[^"]*"[^ \t]*|[^ \t]*)`)
	urlScheme      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
	mdLink         = regexp.MustCompile(`!?\[[^\]]*\]\(([^)\s]+)(?:[ \t]+"[^"]*")?\)`)
	markdownEscape = regexp.MustCompile(`\\([[:punct:]])`)
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		t.Fatal(err)
	}
	return root
}

func readLines(t *testing.T, root, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
}

func docFiles(t *testing.T, root string) []string {
	t.Helper()
	files := []string{"README.md", "README.zh-CN.md"}
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".md" {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err == nil {
			files = append(files, filepath.ToSlash(rel))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestDocGoFencesCompile(t *testing.T) {
	root := repoRoot(t)
	tmp := t.TempDir()
	mustWrite(t, filepath.Join(tmp, "go.mod"), fmt.Sprintf(
		"module docsnippets\n\ngo 1.27\n\nrequire %s v0.0.0\nreplace %s => %s\n",
		module, module, strconv.Quote(filepath.ToSlash(root))))

	snippets := make(map[string]string)
	for _, name := range docFiles(t, root) {
		lines := readLines(t, root, name)
		scanFences(lines, func(start, end int, info string) {
			if info == "" || strings.Fields(info)[0] != "go" {
				return
			}
			loc := fmt.Sprintf("%s:%d", name, start+1)
			if end == len(lines) {
				t.Fatalf("%s: unclosed Go fence", loc)
			}
			kind, ok := fenceAttr(info, "kind")
			if !ok || (kind != "" && kind != "program" && kind != "package") {
				t.Fatalf("%s: invalid kind %q", loc, kind)
			}
			indent := leadingSpaces(lines[start])
			var code strings.Builder
			fmt.Fprintf(&code, "//line %s:%d\n", filepath.Join(root, name), start+2)
			for _, line := range lines[start+1 : end] {
				code.WriteString(line[min(indent, leadingSpaces(line)):])
				code.WriteByte('\n')
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), name, code.String(), parser.AllErrors)
			if err != nil {
				t.Fatalf("%s: %v", loc, err)
			}
			if (kind == "package") == (parsed.Name.Name == "main") {
				t.Fatalf("%s: kind=%q mismatches package %q", loc, kind, parsed.Name.Name)
			}
			for _, spec := range parsed.Imports {
				imp, err := strconv.Unquote(spec.Path.Value)
				if err != nil || strings.Contains("/"+imp+"/", "/internal/") {
					t.Fatalf("%s: disallowed import %s", loc, spec.Path.Value)
				}
			}
			dir := fmt.Sprintf("snippet%03d", len(snippets))
			mustWrite(t, filepath.Join(tmp, dir, "snippet.go"), code.String())
			snippets[dir] = loc
		}, nil)
	}
	if len(snippets) == 0 {
		t.Fatal("no Go code fences found")
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(tmp, "bin")+string(filepath.Separator), "./...")
	cmd.Dir = tmp
	cmd.Env = append(cmd.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		var failed []string
		for _, m := range snippetPath.FindAllStringSubmatch(string(out), -1) {
			if loc, ok := snippets[cmp.Or(m[1], m[2])]; ok {
				failed = append(failed, loc)
				delete(snippets, cmp.Or(m[1], m[2]))
			}
		}
		t.Fatalf("go build ./...: %v\n%s\n%s", err, strings.Join(failed, "\n"), out)
	}
}

func TestDocRelativeLinksResolve(t *testing.T) {
	root := repoRoot(t)
	for _, name := range docFiles(t, root) {
		scanFences(readLines(t, root, name), nil, func(lineIdx int, line string) {
			for _, m := range mdLink.FindAllStringSubmatch(stripInlineCode(line), -1) {
				if err := checkLink(root, name, m[1]); err != nil {
					t.Errorf("%s:%d: link %q: %v", name, lineIdx+1, m[1], err)
				}
			}
		})
	}
}

func checkLink(root, name, target string) error {
	target = strings.TrimSuffix(strings.TrimPrefix(target, "<"), ">")
	if target == "" || strings.HasPrefix(target, "/") || urlScheme.MatchString(target) {
		return nil
	}
	if i := strings.IndexAny(target, "?#"); i >= 0 {
		target = target[:i]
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
	if rel, err = filepath.Rel(root, resolved); err != nil || !filepath.IsLocal(rel) {
		return errors.New("path resolves outside the repository")
	}
	return nil
}

func scanFences(lines []string, onFence func(start, end int, info string), onProse func(idx int, line string)) {
	for i := 0; i < len(lines); i++ {
		marker, info := fencePrefix(lines[i])
		if marker == "" || (marker[0] == '`' && strings.ContainsRune(info, '`')) {
			if onProse != nil {
				onProse(i, lines[i])
			}
			continue
		}
		start := i
		for i++; i < len(lines); i++ {
			closeMarker, closeInfo := fencePrefix(lines[i])
			if len(closeMarker) >= len(marker) && closeMarker[0] == marker[0] && closeInfo == "" {
				break
			}
		}
		if onFence != nil {
			onFence(start, i, info)
		}
	}
}

func fenceAttr(info, key string) (string, bool) {
	for _, a := range fenceAttrs.FindAllStringSubmatch(info, -1) {
		if a[1] == key {
			v, ok1 := strings.CutPrefix(a[2], `"`)
			v, ok2 := strings.CutSuffix(v, `"`)
			return v, ok1 && ok2 && !strings.ContainsRune(v, '"')
		}
	}
	return "", true
}

func leadingSpaces(s string) int { return len(s) - len(strings.TrimLeft(s, " ")) }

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

func stripInlineCode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '`' {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		tick := s[i:j]
		if end := strings.Index(s[j:], tick); end >= 0 {
			i = j + end + len(tick)
		} else {
			b.WriteString(tick)
			i = j
		}
	}
	return b.String()
}

func mustWrite(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
