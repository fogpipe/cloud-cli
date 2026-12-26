package migrate

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/pmezard/go-difflib/difflib"
	"golang.org/x/mod/semver"
)

type Kind int

const (
	ResourceKind Kind = iota
	DataKind
)

type TypeRename struct {
	From string
	To   string
}

type AttributeRename struct {
	Kind Kind
	Type string
	From string
	To   string
}

type ValueRename struct {
	Type      string
	Attribute string
	From      string
	To        string
	Prefix    bool
}

type CommandRename struct {
	From []string
	To   []string
}

type AttributeRemoval struct {
	Kind Kind
	Type string
	Name string
	Note string
}

type FlagRemoval struct {
	Commands [][]string
	Flags    []string
	Note     string
}

type Migration struct {
	Release     string
	Summary     string
	Resources   []TypeRename
	DataSources []TypeRename
	Attributes  []AttributeRename
	Removed     []AttributeRemoval
	Values      []ValueRename
	Commands    []CommandRename
	Flags       []FlagRemoval
}

type Options struct {
	CLIVersion string
	Write      bool
	Registry   []Migration
}

type FileChange struct {
	Path   string
	Before []byte
	After  []byte
}

type Finding struct {
	Path        string
	Line        int
	Found       string
	Replacement string
	Release     string
	Note        string
}

type Result struct {
	Stance       string
	StanceSource string
	Applied      []Migration
	Changes      []FileChange
	Findings     []Finding
	Unread       []string
	Bumped       bool
	LockVersion  string
}

type parsed struct {
	path  string
	src   []byte
	file  *hclwrite.File
	extra []byte
}

const lockFile = ".terraform.lock.hcl"

var skipDirs = map[string]bool{".git": true, ".terraform": true, "node_modules": true}

func Run(dir string, opts Options) (Result, error) {
	registry := opts.Registry
	if registry == nil {
		registry = Registry
	}
	var res Result
	modules, unread, err := readModules(dir)
	if err != nil {
		return res, err
	}
	res.Unread = unread

	lock, err := lockedVersion(filepath.Join(dir, lockFile))
	if err != nil {
		return res, err
	}
	res.LockVersion = lock
	floor := constraintFloor(modules[dir])
	res.Stance, res.StanceSource = stance(lock, floor)

	for _, m := range sorted(registry) {
		if res.Stance == "" || semver.Compare(m.Release, "v"+res.Stance) > 0 {
			res.Applied = append(res.Applied, m)
		}
	}

	for _, files := range modules {
		res.Findings = append(res.Findings, removalFindings(files, res.Applied)...)
		for _, m := range res.Applied {
			apply(files, m)
		}
		if len(res.Applied) > 0 && semver.IsValid(opts.CLIVersion) {
			if bumpConstraints(files, strings.TrimPrefix(opts.CLIVersion, "v")) {
				res.Bumped = true
			}
		}
	}

	paths := make([]string, 0)
	all := map[string]*parsed{}
	for _, files := range modules {
		for _, f := range files {
			paths = append(paths, f.path)
			all[f.path] = f
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		f := all[p]
		after := render(f)
		if !bytes.Equal(after, f.src) {
			res.Changes = append(res.Changes, FileChange{Path: p, Before: f.src, After: after})
		}
	}

	sort.SliceStable(res.Findings, func(i, j int) bool {
		if res.Findings[i].Path != res.Findings[j].Path {
			return res.Findings[i].Path < res.Findings[j].Path
		}
		return res.Findings[i].Line < res.Findings[j].Line
	})
	scripts, err := scanScripts(dir, registry)
	if err != nil {
		return res, err
	}
	res.Findings = append(res.Findings, scripts...)

	if opts.Write {
		for _, c := range res.Changes {
			info, err := os.Stat(c.Path)
			if err != nil {
				return res, err
			}
			if err := os.WriteFile(c.Path, c.After, info.Mode().Perm()); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

func render(f *parsed) []byte {
	out := f.file.Bytes()
	if len(f.extra) == 0 {
		return out
	}
	if len(out) > 0 && !bytes.HasSuffix(out, []byte("\n")) {
		out = append(out, '\n')
	}
	return append(out, f.extra...)
}

func Diff(c FileChange, base string) string {
	rel, err := filepath.Rel(base, c.Path)
	if err != nil {
		rel = c.Path
	}
	text, _ := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(string(c.Before)),
		B:        difflib.SplitLines(string(c.After)),
		FromFile: "a/" + filepath.ToSlash(rel),
		ToFile:   "b/" + filepath.ToSlash(rel),
		Context:  3,
	})
	return text
}

func sorted(registry []Migration) []Migration {
	out := append([]Migration(nil), registry...)
	sort.SliceStable(out, func(i, j int) bool { return semver.Compare(out[i].Release, out[j].Release) < 0 })
	return out
}

func readModules(dir string) (map[string][]*parsed, []string, error) {
	modules := map[string][]*parsed{dir: nil}
	var unread []string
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
		switch {
		case strings.HasSuffix(path, ".tf.json"):
			unread = append(unread, path)
		case strings.HasSuffix(path, ".tf"):
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			file, diags := hclwrite.ParseConfig(src, path, hcl.InitialPos)
			if diags.HasErrors() {
				return fmt.Errorf("%s: %s", path, diags.Error())
			}
			modDir := filepath.Dir(path)
			modules[modDir] = append(modules[modDir], &parsed{path: path, src: src, file: file})
		}
		return nil
	})
	return modules, unread, err
}

func stance(lock, floor string) (string, string) {
	switch {
	case lock == "" && floor == "":
		return "", ""
	case lock == "":
		return floor, "the provider's version constraint"
	case floor == "" || semver.Compare("v"+lock, "v"+floor) >= 0:
		return lock, lockFile
	default:
		return floor, "the provider's version constraint"
	}
}

func lockedVersion(path string) (string, error) {
	src, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	file, diags := hclwrite.ParseConfig(src, path, hcl.InitialPos)
	if diags.HasErrors() {
		return "", fmt.Errorf("%s: %s", path, diags.Error())
	}
	for _, b := range file.Body().Blocks() {
		if b.Type() != "provider" || len(b.Labels()) != 1 || !isFpcloudSource(b.Labels()[0]) {
			continue
		}
		if a := b.Body().GetAttribute("version"); a != nil {
			if lit := quotedLiteral(a.Expr().BuildTokens(nil)); lit != nil {
				return normalize(string(lit.Bytes)), nil
			}
		}
	}
	return "", nil
}

func isFpcloudSource(s string) bool {
	parts := strings.Split(strings.ToLower(s), "/")
	return len(parts) >= 2 && parts[len(parts)-2] == "fogpipe" && parts[len(parts)-1] == "fpcloud" && len(parts) <= 3
}

func quotedLiteral(tokens hclwrite.Tokens) *hclwrite.Token {
	if len(tokens) == 3 && tokens[0].Type == hclsyntax.TokenOQuote && tokens[1].Type == hclsyntax.TokenQuotedLit && tokens[2].Type == hclsyntax.TokenCQuote {
		return tokens[1]
	}
	return nil
}

func normalize(v string) string {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if strings.Count(v, ".") == 1 {
		v += ".0"
	}
	return v
}

func providerVersions(files []*parsed) []*hclwrite.Token {
	var out []*hclwrite.Token
	for _, f := range files {
		for _, tf := range f.file.Body().Blocks() {
			if tf.Type() != "terraform" {
				continue
			}
			for _, rp := range tf.Body().Blocks() {
				if rp.Type() != "required_providers" {
					continue
				}
				for _, a := range rp.Body().Attributes() {
					if v := fpcloudVersionToken(a.Expr().BuildTokens(nil)); v != nil {
						out = append(out, v)
					}
				}
			}
		}
	}
	return out
}

func fpcloudVersionToken(tokens hclwrite.Tokens) *hclwrite.Token {
	values := map[string]*hclwrite.Token{}
	for i := 0; i+4 < len(tokens); i++ {
		if tokens[i].Type == hclsyntax.TokenIdent && tokens[i+1].Type == hclsyntax.TokenEqual &&
			tokens[i+2].Type == hclsyntax.TokenOQuote && tokens[i+3].Type == hclsyntax.TokenQuotedLit && tokens[i+4].Type == hclsyntax.TokenCQuote {
			values[string(tokens[i].Bytes)] = tokens[i+3]
		}
	}
	source, ok := values["source"]
	if !ok || !isFpcloudSource(string(source.Bytes)) {
		return nil
	}
	return values["version"]
}

var operators = []string{"~>", ">=", "<=", "!=", "=", ">", "<"}

func splitClause(c string) (string, string) {
	c = strings.TrimSpace(c)
	for _, op := range operators {
		if strings.HasPrefix(c, op) {
			return op, strings.TrimSpace(strings.TrimPrefix(c, op))
		}
	}
	return "", c
}

func constraintFloor(files []*parsed) string {
	floor := ""
	for _, tok := range providerVersions(files) {
		for _, clause := range strings.Split(string(tok.Bytes), ",") {
			op, v := splitClause(clause)
			switch op {
			case "", "=", ">=", "~>", ">":
				v = normalize(v)
				if semver.IsValid("v"+v) && (floor == "" || semver.Compare("v"+v, "v"+floor) > 0) {
					floor = v
				}
			}
		}
	}
	return floor
}

func bumpConstraints(files []*parsed, version string) bool {
	changed := false
	for _, tok := range providerVersions(files) {
		next := bumped(string(tok.Bytes), version)
		if next != string(tok.Bytes) {
			tok.Bytes = []byte(next)
			changed = true
		}
	}
	return changed
}

func bumped(constraint, version string) string {
	clauses := strings.Split(constraint, ",")
	if len(clauses) == 1 {
		op, v := splitClause(clauses[0])
		switch op {
		case "":
			return version
		case "=", ">=":
			return op + " " + version
		case "~>":
			if strings.Count(v, ".") == 1 {
				return "~> " + semver.MajorMinor("v" + version)[1:]
			}
			return "~> " + version
		}
	}
	return "= " + version
}

type ref struct {
	file  *parsed
	block *hclwrite.Block
}

func blocks(files []*parsed, kind string) []ref {
	var out []ref
	for _, f := range files {
		for _, b := range f.file.Body().Blocks() {
			if b.Type() == kind {
				out = append(out, ref{f, b})
			}
		}
	}
	return out
}

func apply(files []*parsed, m Migration) {
	for _, a := range m.Removed {
		kind := "resource"
		if a.Kind == DataKind {
			kind = "data"
		}
		for _, r := range blocks(files, kind) {
			labels := r.block.Labels()
			if len(labels) == 2 && labels[0] == a.Type {
				r.block.Body().RemoveAttribute(a.Name)
			}
		}
	}

	for _, a := range m.Attributes {
		kind := "resource"
		if a.Kind == DataKind {
			kind = "data"
		}
		for _, r := range blocks(files, kind) {
			labels := r.block.Labels()
			if len(labels) == 2 && labels[0] == a.Type && r.block.Body().GetAttribute(a.To) == nil {
				r.block.Body().RenameAttribute(a.From, a.To)
			}
		}
	}

	for _, v := range m.Values {
		for _, r := range blocks(files, "resource") {
			labels := r.block.Labels()
			if len(labels) != 2 || labels[0] != v.Type {
				continue
			}
			if attr := r.block.Body().GetAttribute(v.Attribute); attr != nil {
				rewriteValue(attr.Expr().BuildTokens(nil), v)
			}
		}
	}

	for _, f := range files {
		for _, b := range f.file.Body().Blocks() {
			skip := map[string]bool{}
			switch b.Type() {
			case "moved":
				skip = map[string]bool{"from": true, "to": true}
			case "removed":
				skip = map[string]bool{"from": true}
			}
			renameReferences(b.Body(), skip, m)
		}
	}

	existing := movedPairs(files)
	for _, t := range m.Resources {
		for _, r := range blocks(files, "resource") {
			labels := r.block.Labels()
			if len(labels) != 2 || labels[0] != t.From {
				continue
			}
			r.block.SetLabels([]string{t.To, labels[1]})
			from, to := t.From+"."+labels[1], t.To+"."+labels[1]
			if existing[from+" "+to] {
				continue
			}
			existing[from+" "+to] = true
			r.file.extra = append(r.file.extra, []byte(fmt.Sprintf("\nmoved {\n  from = %s\n  to   = %s\n}\n", from, to))...)
		}
	}
	for _, t := range m.DataSources {
		for _, r := range blocks(files, "data") {
			labels := r.block.Labels()
			if len(labels) == 2 && labels[0] == t.From {
				r.block.SetLabels([]string{t.To, labels[1]})
			}
		}
	}
}

func movedPairs(files []*parsed) map[string]bool {
	out := map[string]bool{}
	for _, r := range blocks(files, "moved") {
		from, to := r.block.Body().GetAttribute("from"), r.block.Body().GetAttribute("to")
		if from == nil || to == nil {
			continue
		}
		out[address(from.Expr().BuildTokens(nil))+" "+address(to.Expr().BuildTokens(nil))] = true
	}
	for _, f := range files {
		if len(f.extra) > 0 {
			parsedExtra, diags := hclwrite.ParseConfig(f.extra, f.path, hcl.InitialPos)
			if diags.HasErrors() {
				continue
			}
			for k := range movedPairs([]*parsed{{file: parsedExtra}}) {
				out[k] = true
			}
		}
	}
	return out
}

func address(tokens hclwrite.Tokens) string {
	var b strings.Builder
	for _, t := range tokens {
		b.Write(t.Bytes)
	}
	return b.String()
}

func rewriteValue(tokens hclwrite.Tokens, v ValueRename) {
	if len(tokens) < 3 || tokens[0].Type != hclsyntax.TokenOQuote || tokens[1].Type != hclsyntax.TokenQuotedLit {
		return
	}
	lit := string(tokens[1].Bytes)
	switch {
	case v.Prefix && strings.HasPrefix(lit, v.From):
		tokens[1].Bytes = []byte(v.To + strings.TrimPrefix(lit, v.From))
	case !v.Prefix && len(tokens) == 3 && tokens[2].Type == hclsyntax.TokenCQuote && lit == v.From:
		tokens[1].Bytes = []byte(v.To)
	}
}

func renameReferences(body *hclwrite.Body, skip map[string]bool, m Migration) {
	for name, attr := range body.Attributes() {
		if skip[name] {
			continue
		}
		renameTraversals(attr.Expr(), m)
	}
	for _, b := range body.Blocks() {
		renameReferences(b.Body(), nil, m)
	}
}

func renameTraversals(expr *hclwrite.Expression, m Migration) {
	for _, t := range expr.Variables() {
		names := names(t.BuildTokens(nil))
		if len(names) < 2 {
			continue
		}
		root := string(names[0].Bytes)
		if root == "data" {
			if len(names) < 3 {
				continue
			}
			typ := string(names[1].Bytes)
			if len(names) > 3 {
				renameAttributeToken(names[3], DataKind, typ, m)
			}
			for _, r := range m.DataSources {
				if r.From == typ {
					names[1].Bytes = []byte(r.To)
				}
			}
			continue
		}
		if len(names) > 2 {
			renameAttributeToken(names[2], ResourceKind, root, m)
		}
		for _, r := range m.Resources {
			if r.From == root {
				names[0].Bytes = []byte(r.To)
			}
		}
	}
}

func renameAttributeToken(tok *hclwrite.Token, kind Kind, typ string, m Migration) {
	for _, a := range m.Attributes {
		if a.Kind == kind && a.Type == typ && string(tok.Bytes) == a.From {
			tok.Bytes = []byte(a.To)
			return
		}
	}
}

func names(tokens hclwrite.Tokens) []*hclwrite.Token {
	var out []*hclwrite.Token
	depth := 0
	for _, t := range tokens {
		switch t.Type {
		case hclsyntax.TokenOBrack:
			depth++
		case hclsyntax.TokenCBrack:
			depth--
		case hclsyntax.TokenIdent:
			if depth == 0 {
				out = append(out, t)
			}
		}
	}
	return out
}
