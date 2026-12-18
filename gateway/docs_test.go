package gateway

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"
)

// TestDocsConfigExamples parses every YAML block in docs/*.md marked with
// <!-- config-example --> exactly as the gateway parses its config, so the
// documented examples cannot drift from the code.
func TestDocsConfigExamples(t *testing.T) {
	re := regexp.MustCompile("(?s)<!-- config-example -->\\s*```yaml\\n(.*?)```")
	files, _ := filepath.Glob("docs/*.md")
	n := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, m := range re.FindAllSubmatch(b, -1) {
			n++
			if _, err := ParseConfig(m[1], Overrides{}); err != nil {
				t.Errorf("%s: config example #%d: %v", f, i+1, err)
			}
		}
	}
	if n < 4 {
		t.Fatalf("found %d tagged config examples in docs/, want at least 4", n)
	}
}

// TestDocsLinks checks that relative links between the gateway's markdown
// files point to existing files and, for #anchors, to existing headings.
func TestDocsLinks(t *testing.T) {
	files, _ := filepath.Glob("docs/*.md")
	files = append(files, "README.md")
	linkRe := regexp.MustCompile(`\]\(([^)\s]+)\)`)
	fence := regexp.MustCompile("(?s)```.*?```")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text := fence.ReplaceAllString(string(b), "")
		for _, m := range linkRe.FindAllStringSubmatch(text, -1) {
			target := m[1]
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			path, anchor, _ := strings.Cut(target, "#")
			resolved := f
			if path != "" {
				resolved = filepath.Join(filepath.Dir(f), path)
				if _, err := os.Stat(resolved); err != nil {
					t.Errorf("%s: broken link %q", f, target)
					continue
				}
			}
			if anchor == "" || !strings.HasSuffix(resolved, ".md") {
				continue
			}
			if !headingAnchors(t, resolved)[anchor] {
				t.Errorf("%s: link %q: no heading with anchor #%s in %s", f, target, anchor, resolved)
			}
		}
	}
}

// headingAnchors returns the GitHub-style anchors of a markdown file's headings.
func headingAnchors(t *testing.T, path string) map[string]bool {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := regexp.MustCompile("(?s)```.*?```").ReplaceAllString(string(b), "")
	anchors := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "#") {
			continue
		}
		h := strings.TrimSpace(strings.TrimLeft(line, "#"))
		var sb strings.Builder
		for _, r := range strings.ToLower(h) {
			switch {
			case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-':
				sb.WriteRune(r)
			case r == ' ':
				sb.WriteRune('-')
			}
		}
		anchors[sb.String()] = true
	}
	return anchors
}
