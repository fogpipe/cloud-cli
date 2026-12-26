package cli

import (
	"context"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// scopedList is one kind's list at its two scopes: the current project, or
// with --org-wide every project of the organization, each row then saying
// which project it is in.
type scopedList[T any] struct {
	what    string
	project func(ctx context.Context, projectID string) ([]T, error)
	org     func(ctx context.Context, orgID string) ([]T, error)
	// projectID is the project a row belongs to, empty for one the
	// organization holds itself.
	projectID func(T) string
	headers   []string
	row       func(T) []string
}

func (l scopedList[T]) run(cmd *cobra.Command) error {
	if orgWide, _ := cmd.Flags().GetBool("org-wide"); orgWide {
		return l.runOrgWide(cmd)
	}
	projectID, err := requireProject()
	if err != nil {
		return err
	}
	var items []T
	withSpinner("Reading "+l.what+"...", func() { items, err = l.project(cmd.Context(), projectID) })
	if err != nil {
		return err
	}
	render(l.headers, l.rows(items, nil), items)
	return nil
}

func (l scopedList[T]) runOrgWide(cmd *cobra.Command) error {
	orgID, err := resolveOrgID(cmd)
	if err != nil {
		return err
	}
	names := map[string]string{}
	var items []T
	withSpinner("Reading "+l.what+"...", func() {
		if items, err = l.org(cmd.Context(), orgID); err != nil {
			return
		}
		projects, perr := getClient().ListProjectsInOrg(cmd.Context(), orgID)
		if err = perr; err != nil {
			return
		}
		for _, p := range projects {
			names[p.ID] = p.Name
		}
	})
	if err != nil {
		return err
	}
	slices.SortStableFunc(items, func(a, b T) int {
		return strings.Compare(names[l.projectID(a)], names[l.projectID(b)])
	})
	render(append([]string{"PROJECT"}, l.headers...), l.rows(items, names), items)
	return nil
}

// rows shapes the items for a table, each led by its project's name when names
// are given.
func (l scopedList[T]) rows(items []T, names map[string]string) [][]string {
	rows := make([][]string, len(items))
	for i, it := range items {
		rows[i] = l.row(it)
		if names == nil {
			continue
		}
		id := l.projectID(it)
		project := names[id]
		switch {
		case id == "":
			project = mutedStyle.Render("(organization)")
		case project == "":
			project = id
		}
		rows[i] = append([]string{project}, rows[i]...)
	}
	return rows
}

// addOrgWideFlag gives a project's list its organization-wide form.
func addOrgWideFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("org-wide", false, "Every project of the organization rather than the current project")
}
