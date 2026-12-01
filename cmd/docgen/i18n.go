package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
)

var goID = regexp.MustCompile(`(?:^|[ \t])id="([^"]*)"(?:[ \t]|$)`)

type localeSource struct {
	marker   []string
	line     int
	goIDs    []string
	examples []string
}

func checkI18n(root string) error {
	english, err := markdownFiles(root, enSource)
	if err != nil {
		return err
	}
	chinese, err := markdownFiles(root, zhSource)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	issues := []error{checkTranslation(root, "README.md", "README.zh-CN.md")}
	for _, file := range english {
		source, translated := path.Join(enSource, file), path.Join(zhSource, file)
		if !slices.Contains(chinese, file) {
			issues = append(issues, fmt.Errorf("%s: missing translation of %s", translated, source))
		} else {
			issues = append(issues, checkTranslation(root, source, translated))
		}
	}
	for _, file := range chinese {
		if !slices.Contains(english, file) {
			issues = append(issues, fmt.Errorf("%s: surplus translation, no %s", path.Join(zhSource, file), path.Join(enSource, file)))
		}
	}
	return errors.Join(issues...)
}

func checkTranslation(root, english, chinese string) error {
	en, err := readMarkdown(root, english)
	if err != nil {
		return err
	}
	zh, err := readMarkdown(root, chinese)
	if err != nil {
		return err
	}
	canonical, err := inspectLocale(english, en, false)
	if err != nil {
		return err
	}
	translated, err := inspectLocale(chinese, zh, true)
	if err != nil {
		return err
	}

	var lines []string
	for _, line := range en {
		lines = append(lines, line.text)
	}
	hash := sha256.Sum256([]byte(strings.TrimSpace(strings.Join(lines, "\n"))))
	if translated.marker[1] != english {
		return fmt.Errorf("%s:%d: source marker names %q, want %q", chinese, translated.line, translated.marker[1], english)
	}
	if want := fmt.Sprintf("%x", hash[:4]); translated.marker[2] != want {
		return fmt.Errorf("%s:%d: source hash mismatch: got %s, want %s for %s", chinese, translated.line, translated.marker[2], want, english)
	}
	var issues []error
	if !slices.Equal(canonical.goIDs, translated.goIDs) {
		issues = append(issues, fmt.Errorf("%s: Go fence ID mismatch: got %q, want %q from %s", chinese, translated.goIDs, canonical.goIDs, english))
	}
	if !slices.Equal(canonical.examples, translated.examples) {
		issues = append(issues, fmt.Errorf("%s: example marker mismatch: got %q, want %q from %s", chinese, translated.examples, canonical.examples, english))
	}
	return errors.Join(issues...)
}

func inspectLocale(name string, lines []markdownLine, translated bool) (localeSource, error) {
	var result localeSource
	header := translated
	seen := make(map[string]int)
	for i, line := range lines {
		if info, ok := goFenceInfo(line); ok {
			id := goID.FindStringSubmatch(info)
			if id == nil || strings.TrimSpace(id[1]) == "" {
				return result, fmt.Errorf("%s:%d: Go fence lacks id=\"...\"", name, i+1)
			}
			if previous, ok := seen[id[1]]; ok {
				return result, fmt.Errorf("%s:%d: duplicate Go fence id %q (first at line %d)", name, i+1, id[1], previous)
			}
			seen[id[1]] = i + 1
			result.goIDs = append(result.goIDs, id[1])
		}
		if line.fenced {
			continue
		}
		if heading(line.text, 2) != "" {
			header = false
		}
		text := strings.TrimSpace(line.text)
		if header {
			if marker := sourceMarker.FindStringSubmatch(text); marker != nil {
				if result.marker != nil {
					return result, fmt.Errorf("%s:%d: duplicate source marker (first at line %d)", name, i+1, result.line)
				}
				result.marker, result.line = marker, i+1
			}
		}
		if marker := exampleMarker.FindStringSubmatch(text); marker != nil {
			result.examples = append(result.examples, marker[1])
		}
	}
	if translated && result.marker == nil {
		return result, fmt.Errorf("%s: missing <!-- src:... --> source marker before the first H2", name)
	}
	return result, nil
}
