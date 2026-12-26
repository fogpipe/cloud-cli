package migrate

import (
	"bufio"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var valueFlags = map[string]bool{"--org": true, "--project": true, "--api-key": true, "--api-url": true, "--output": true, "-o": true}

var sourceExts = map[string]bool{".ts": true, ".tsx": true, ".mts": true, ".cts": true, ".js": true, ".jsx": true, ".mjs": true, ".cjs": true, ".py": true, ".go": true}

const sourceReach = 3

type commands struct {
	renames []CommandRename
	flags   []flagRemoval
}

type flagRemoval struct {
	FlagRemoval
	release string
}

func commandsOf(registry []Migration) commands {
	ordered := sorted(registry)
	var c commands
	for i, m := range ordered {
		for _, r := range m.Commands {
			c.renames = append(c.renames, CommandRename{From: r.From, To: chained(r.To, ordered[i+1:])})
		}
		for _, f := range m.Flags {
			c.flags = append(c.flags, flagRemoval{f, m.Release})
		}
	}
	return c
}

func chained(to []string, later []Migration) []string {
	out := append([]string(nil), to...)
	for _, m := range later {
		for _, r := range m.Commands {
			if len(r.From) <= len(out) && equal(out[:len(r.From)], r.From) {
				out = append(append([]string(nil), r.To...), out[len(r.From):]...)
				break
			}
		}
	}
	return out
}

func scanScripts(dir string, registry []Migration) ([]Finding, error) {
	known := commandsOf(registry)
	if len(known.renames) == 0 && len(known.flags) == 0 {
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
		if sourceExts[filepath.Ext(path)] {
			found, err := scanSource(path, known)
			out = append(out, found...)
			return err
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
			for _, f := range scanWords(shellWords(scanner.Text()), known, true) {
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

var literal = regexp.MustCompile("\"((?:[^\"\\\\]|\\\\.)*)\"|'((?:[^'\\\\]|\\\\.)*)'|`([^`]*)`")

func literals(line string) []string {
	var out []string
	for _, m := range literal.FindAllStringSubmatch(line, -1) {
		out = append(out, m[1]+m[2]+m[3])
	}
	return out
}

func isFpcloud(w string) bool {
	return w == "fpcloud" || strings.HasSuffix(w, "/fpcloud")
}

func scanSource(path string, known commands) ([]Finding, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !bytes.Contains(src, []byte("fpcloud")) {
		return nil, nil
	}
	var out []Finding
	lines := strings.Split(string(src), "\n")
	since := -1
	for i, line := range lines {
		words := literals(line)
		var found []Finding
		for _, w := range words {
			if strings.ContainsAny(w, " \t") {
				found = append(found, scanWords(shellWords(w), known, true)...)
			}
		}
		at := -1
		for j, w := range words {
			if isFpcloud(w) {
				at = j
				break
			}
		}
		switch {
		case at >= 0:
			found = append(found, scanWords(words[at+1:], known, false)...)
			since = i
		case since >= 0 && i-since <= sourceReach && len(found) == 0:
			found = append(found, scanWords(words, known, false)...)
		}
		for _, f := range found {
			f.Path, f.Line = path, i+1
			out = append(out, f)
		}
	}
	return out, nil
}

func shellWords(line string) []string {
	return strings.FieldsFunc(line, func(r rune) bool {
		return r == ' ' || r == '\t' || strings.ContainsRune(";|&()`\"'{}", r)
	})
}

func scanWords(words []string, known commands, needsBinary bool) []Finding {
	var out []Finding
	starts := []int{}
	if needsBinary {
		for i, w := range words {
			if isFpcloud(w) {
				starts = append(starts, i+1)
			}
		}
	} else {
		starts = append(starts, 0)
	}
	for _, j := range starts {
		for j < len(words) && strings.HasPrefix(words[j], "-") {
			if !strings.Contains(words[j], "=") && valueFlags[words[j]] {
				j++
			}
			j++
		}
		for _, r := range known.renames {
			if j+len(r.From) <= len(words) && equal(words[j:j+len(r.From)], r.From) {
				out = append(out, Finding{
					Found:       "fpcloud " + strings.Join(r.From, " "),
					Replacement: "fpcloud " + strings.Join(r.To, " "),
				})
				break
			}
		}
		for _, f := range known.flags {
			for _, command := range f.Commands {
				if j+len(command) > len(words) || !equal(words[j:j+len(command)], command) {
					continue
				}
				for _, w := range words[j+len(command):] {
					for _, flag := range f.Flags {
						if w == flag || strings.HasPrefix(w, flag+"=") {
							out = append(out, Finding{
								Found:   "fpcloud " + strings.Join(command, " ") + " " + flag,
								Release: f.release,
								Note:    f.Note,
							})
						}
					}
				}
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
