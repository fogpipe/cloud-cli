package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const orgWideOrg = "5f0c1d2e-3a4b-4c5d-8e6f-7a8b9c0d1e2f"

// orgWideLists is every list of a project resource, by the segment its
// organization-wide read is served under.
var orgWideLists = map[string]string{
	"app list":            "apps",
	"postgres list":       "postgres",
	"storage bucket list": "buckets",
	"website list":        "buckets",
	"job list":            "jobs",
	"runner list":         "runners",
	"domain list":         "domains",
	"firewall list":       "firewalls",
	"registry repos list": "repositories",
	"sa list":             "service-accounts",
	"federation list":     "federation",
	"secret list":         "secrets",
}

func findCommand(t *testing.T, path string) *cobra.Command {
	t.Helper()
	cmd, rest, err := rootCmd.Find(strings.Fields(path))
	require.NoError(t, err)
	require.Empty(t, rest, "no command %q", path)
	return cmd
}

// Every list reads the organization's own route once with --org-wide and says
// which project each row is in, by name.
func TestOrgWideListsReadTheOrganizationAndNameEachProject(t *testing.T) {
	for path, segment := range orgWideLists {
		t.Run(path, func(t *testing.T) {
			var asked []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.URL.RequestURI())
				switch r.URL.Path {
				case "/api/v1/orgs/" + orgWideOrg + "/projects":
					_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "p-1", "name": "shop"}, {"id": "p-2", "name": "blog"}})
				case "/api/v1/orgs/" + orgWideOrg + "/" + segment:
					row := func(project, name string) map[string]any {
						return map[string]any{"id": name, "name": name, "domain": name, "labels": []string{name},
							"subject_pattern": name, "project_id": project, "website_enabled": true}
					}
					_ = json.NewEncoder(w).Encode([]map[string]any{row("p-1", "in-shop"), row("p-2", "in-blog")})
				default:
					http.Error(w, `{"error":{"code":"NOT_FOUND","message":"no route"}}`, http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			t.Setenv("FPCLOUD_API_URL", srv.URL)
			t.Setenv("FPCLOUD_API_KEY", "fp-test")
			t.Setenv("HOME", t.TempDir())

			cmd := findCommand(t, path)
			require.NoError(t, rootCmd.PersistentFlags().Set("org", orgWideOrg))
			require.NoError(t, cmd.Flags().Set("org-wide", "true"))
			t.Cleanup(func() {
				_ = rootCmd.PersistentFlags().Set("org", "")
				_ = cmd.Flags().Set("org-wide", "false")
			})
			cmd.SetContext(t.Context())
			var err error
			out := captureStdout(t, func() { err = cmd.RunE(cmd, nil) })
			require.NoError(t, err)

			want := "/api/v1/orgs/" + orgWideOrg + "/" + segment
			if segment == "secrets" || segment == "service-accounts" {
				want += "?include=projects"
			}
			assert.ElementsMatch(t, []string{want, "/api/v1/orgs/" + orgWideOrg + "/projects"}, asked)
			assert.Contains(t, out, "PROJECT")
			assert.Regexp(t, regexp.MustCompile(`(?s)blog.*in-blog.*shop.*in-shop`), out, "rows come by project name")
		})
	}
}

// A row of the organization itself says so, and one of a project the caller
// cannot name keeps its id rather than reading as the organization's.
func TestOrgWideRowsSayWhoHoldsThem(t *testing.T) {
	list := scopedList[string]{projectID: func(s string) string { return s }, row: func(s string) []string { return []string{"row"} }}
	rows := list.rows([]string{"", "p-1", "p-9"}, map[string]string{"p-1": "shop"})
	assert.Contains(t, rows[0][0], "organization")
	assert.Equal(t, "shop", rows[1][0])
	assert.Equal(t, "p-9", rows[2][0])
}

// projectListsWithoutOrgWide are the lists under a project that list no
// resource kind.
var projectListsWithoutOrgWide = map[string]string{
	"registry retention list": "a repository's policies, a setting",
	"iam list":                "--on organization, the bindings on the organization",
	"project list":            "the organization's projects",
	"org list":                "the caller's organizations",
	"template list":           "the platform's catalog",
	"sign-in-method list":     "the caller's own sign-in methods",
}

// A list command that takes no parent resource lists a project, so it has an
// organization-wide form or says here why not.
func TestEveryProjectListHasAnOrgWideForm(t *testing.T) {
	found := 0
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		path := strings.TrimPrefix(c.CommandPath(), rootCmd.Name()+" ")
		if c.Use == "list" {
			switch {
			case c.Flags().Lookup("org-wide") != nil:
				found++
				assert.Contains(t, orgWideLists, path, "--org-wide is not covered by the test above")
			default:
				assert.Contains(t, projectListsWithoutOrgWide, path, "give it addOrgWideFlag and a scopedList")
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
	assert.Equal(t, len(orgWideLists), found)
}
