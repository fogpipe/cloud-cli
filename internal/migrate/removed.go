package migrate

import (
	"fmt"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

func removalFindings(files []*parsed, applied []Migration) []Finding {
	var out []Finding
	for i, m := range applied {
		for _, rm := range m.Removed {
			origins := originalTypes(rm, applied[:i])
			for _, f := range files {
				file, diags := hclsyntax.ParseConfig(f.src, f.path, hcl.InitialPos)
				if diags.HasErrors() {
					continue
				}
				body, ok := file.Body.(*hclsyntax.Body)
				if !ok {
					continue
				}
				for _, found := range removedIn(body, rm, origins) {
					out = append(out, Finding{Path: f.path, Line: found.line, Found: found.text, Release: m.Release, Note: rm.Note})
				}
			}
		}
	}
	return out
}

func originalTypes(rm AttributeRemoval, earlier []Migration) map[string]bool {
	name := rm.Type
	for i := len(earlier) - 1; i >= 0; i-- {
		renames := earlier[i].Resources
		if rm.Kind == DataKind {
			renames = earlier[i].DataSources
		}
		for _, r := range renames {
			if r.To == name {
				name = r.From
				break
			}
		}
	}
	return map[string]bool{name: true}
}

type located struct {
	line int
	text string
}

func removedIn(body *hclsyntax.Body, rm AttributeRemoval, origins map[string]bool) []located {
	var out []located
	kind := "resource"
	if rm.Kind == DataKind {
		kind = "data"
	}
	for _, b := range body.Blocks {
		if b.Type == kind && len(b.Labels) == 2 && origins[b.Labels[0]] {
			if a, ok := b.Body.Attributes[rm.Name]; ok {
				prefix := ""
				if kind == "data" {
					prefix = "data."
				}
				out = append(out, located{a.SrcRange.Start.Line, fmt.Sprintf("%s%s.%s.%s", prefix, b.Labels[0], b.Labels[1], rm.Name)})
			}
		}
	}
	var walk func(*hclsyntax.Body)
	walk = func(body *hclsyntax.Body) {
		for _, a := range body.Attributes {
			for _, t := range a.Expr.Variables() {
				if text, ok := referencesRemoved(t, rm, origins); ok {
					out = append(out, located{t.SourceRange().Start.Line, text})
				}
			}
		}
		for _, b := range body.Blocks {
			walk(b.Body)
		}
	}
	walk(body)
	return out
}

func referencesRemoved(t hcl.Traversal, rm AttributeRemoval, origins map[string]bool) (string, bool) {
	var names []string
	for _, step := range t {
		switch s := step.(type) {
		case hcl.TraverseRoot:
			names = append(names, s.Name)
		case hcl.TraverseAttr:
			names = append(names, s.Name)
		}
	}
	if rm.Kind == DataKind {
		if len(names) > 3 && names[0] == "data" && origins[names[1]] && names[3] == rm.Name {
			return strings.Join(names[:4], "."), true
		}
		return "", false
	}
	if len(names) > 2 && origins[names[0]] && names[2] == rm.Name {
		return strings.Join(names[:3], "."), true
	}
	return "", false
}
