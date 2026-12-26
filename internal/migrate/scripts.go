package migrate

import (
	"bufio"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

var valueFlags = map[string]bool{"--org": true, "--project": true, "--api-key": true, "--api-url": true, "--output": true, "-o": true}

func scanScripts(dir string, registry []Migration) ([]Finding, error) {
	var renames []CommandRename
	for _, m := range sorted(registry) {
		renames = append(renames, m.Commands...)
	}
	if len(renames) == 0 {
		return nil, nil
	}
	var out []Finding
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != dir && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		src, ok, err := script(dir, path)
		if err != nil || !ok {
			return err
		}
		scanner := bufio.NewScanner(bytes.NewReader(src))
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		line := 0
		for scanner.Scan() {
			line++
			for _, f := range scanLine(scanner.Text(), renames) {
				f.Path, f.Line = path, line
				out = append(out, f)
			}
		}
		return scanner.Err()
	})
	return out, err
}

func script(dir, path string) ([]byte, bool, error) {
	name := filepath.Base(path)
	rel, _ := filepath.Rel(dir, path)
	rel = filepath.ToSlash(rel)
	ext := filepath.Ext(name)
	known := false
	switch {
	case ext == ".sh" || ext == ".bash" || ext == ".zsh" || ext == ".just" || ext == ".mk":
		known = true
	case name == "justfile" || name == "Justfile" || name == ".justfile" || name == "Makefile" || name == "makefile" || name == "GNUmakefile":
		known = true
	case (ext == ".yml" || ext == ".yaml") && (strings.HasPrefix(rel, ".github/workflows/") || strings.Contains(rel, "/.github/workflows/")):
		known = true
	}
	if !known && ext != "" {
		return nil, false, nil
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	if !known {
		first, _, _ := bytes.Cut(src, []byte("\n"))
		if !bytes.HasPrefix(first, []byte("#!")) || !bytes.Contains(first, []byte("sh")) {
			return nil, false, nil
		}
	}
	return src, true, nil
}

func scanLine(line string, renames []CommandRename) []Finding {
	words := strings.FieldsFunc(line, func(r rune) bool {
		return r == ' ' || r == '\t' || strings.ContainsRune(";|&()`\"'{}", r)
	})
	var out []Finding
	for i, w := range words {
		if w != "fpcloud" && !strings.HasSuffix(w, "/fpcloud") {
			continue
		}
		j := i + 1
		for j < len(words) && strings.HasPrefix(words[j], "-") {
			if !strings.Contains(words[j], "=") && valueFlags[words[j]] {
				j++
			}
			j++
		}
		for _, r := range renames {
			if j+len(r.From) <= len(words) && equal(words[j:j+len(r.From)], r.From) {
				out = append(out, Finding{
					Found:       "fpcloud " + strings.Join(r.From, " "),
					Replacement: "fpcloud " + strings.Join(r.To, " "),
				})
				break
			}
		}
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
