package docs_test

import (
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

var (
	urlScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
	mdLink    = regexp.MustCompile(`!?\[[^\]]*\]\(([^)\s]+)(?:[ \t]+"[^"]*")?\)`)
)

func TestDocGoFencesCompileAndLinksResolve(t *testing.T) {
	root, err := filepath.Abs("..")
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	var modBuf strings.Builder
	fmt.Fprintf(&modBuf, "module docsnippets\n\ngo 1.27\n\nrequire github.com/ecospec/go-ckom v0.0.0\nreplace github.com/ecospec/go-ckom => %s\n", strconv.Quote(filepath.ToSlash(root)))
	if raw, err := os.ReadFile(filepath.Join(root, "go.mod")); err == nil {
		for line := range strings.SplitSeq(string(raw), "\n") {
			if tr := strings.TrimSpace(line); tr != "" && !strings.HasPrefix(tr, "module ") && !strings.HasPrefix(tr, "go ") && !strings.HasPrefix(tr, "toolchain ") {
				modBuf.WriteString(line + "\n")
			}
		}
	}
	_ = os.WriteFile(filepath.Join(tmp, "go.mod"), []byte(modBuf.String()), 0o644)
	if sum, err := os.ReadFile(filepath.Join(root, "go.sum")); err == nil {
		_ = os.WriteFile(filepath.Join(tmp, "go.sum"), sum, 0o644)
	}

	files := []string{"README.md", "README.zh-CN.md"}
	_ = filepath.WalkDir(filepath.Join(root, "docs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".md" {
			if rel, rErr := filepath.Rel(root, p); rErr == nil {
				files = append(files, filepath.ToSlash(rel))
			}
		}
		return err
	})
	count := 0
	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		for i := 0; i < len(lines); i++ {
			tr := strings.TrimLeft(lines[i], " ")
			if !strings.HasPrefix(tr, "```") {
				for _, m := range mdLink.FindAllStringSubmatch(lines[i], -1) {
					target := strings.Trim(m[1], "<>")
					if target == "" || strings.HasPrefix(target, "/") || urlScheme.MatchString(target) {
						continue
					}
					if idx := strings.IndexAny(target, "?#"); idx >= 0 {
						target = target[:idx]
					}
					if target == "" {
						continue
					}
					if dec, err := url.PathUnescape(target); err != nil {
						t.Errorf("%s:%d: link %q: %v", name, i+1, target, err)
					} else if file := filepath.Join(root, filepath.Dir(name), filepath.FromSlash(dec)); !filepath.IsLocal(mustRel(root, file)) {
						t.Errorf("%s:%d: link %q leaves repo", name, i+1, target)
					} else if _, err := os.Stat(file); err != nil {
						t.Errorf("%s:%d: link %q missing", name, i+1, target)
					}
				}
				continue
			}
			info, start := strings.TrimSpace(strings.TrimLeft(tr, "`")), i
			for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```"); i++ {
			}
			if f := strings.Fields(info); len(f) == 0 || f[0] != "go" {
				continue
			}
			if i >= len(lines) {
				t.Fatalf("%s:%d: unclosed Go fence", name, start+1)
			}
			code := fmt.Sprintf("//line %s:%d\n%s\n", filepath.Join(root, name), start+2, strings.Join(lines[start+1:i], "\n"))
			parsed, err := parser.ParseFile(token.NewFileSet(), name, code, parser.AllErrors)
			if err != nil {
				t.Fatalf("%s:%d: %v", name, start+1, err)
			}
			for _, spec := range parsed.Imports {
				if imp, err := strconv.Unquote(spec.Path.Value); err != nil || strings.Contains("/"+imp+"/", "/internal/") {
					t.Fatalf("%s:%d: disallowed import %s", name, start+1, spec.Path.Value)
				}
			}
			dir := filepath.Join(tmp, fmt.Sprintf("snippet%03d", count))
			_ = os.MkdirAll(dir, 0o755)
			_ = os.WriteFile(filepath.Join(dir, "snippet.go"), []byte(code), 0o644)
			count++
		}
	}
	if count == 0 {
		t.Fatal("no Go code fences found")
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "./...")
	cmd.Dir, cmd.Env = tmp, append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("doc snippets build failed: %v\n%s", err, out)
	}
}

func mustRel(root, p string) string { rel, _ := filepath.Rel(root, p); return rel }
