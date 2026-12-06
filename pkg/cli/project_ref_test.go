package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fogpipe/cloud-cli/pkg/client"
)

// fakeProjectAPI answers what resolving a project reference asks: a project
// by its organization and name, who the caller is, and the caller's orgs.
// Two orgs, aaa and bbb, each hold a project called shop.
type fakeProjectAPI struct {
	me    client.MeResponse
	orgs  []*client.Organization
	asked []string
}

func newFakeProjectAPI(t *testing.T) *fakeProjectAPI {
	t.Helper()
	f := &fakeProjectAPI{
		me:   client.MeResponse{Type: "user", User: &client.User{Email: "a@example.test"}},
		orgs: []*client.Organization{{ID: "org-aaa", ShortID: "aaa"}, {ID: "org-bbb", ShortID: "bbb"}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.asked = append(f.asked, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(f.me)
		case r.URL.Path == "/api/v1/orgs":
			_ = json.NewEncoder(w).Encode(f.orgs)
		case len(parts) == 2 && parts[0] == "orgs":
			for _, o := range f.orgs {
				if o.ID == parts[1] || o.ShortID == parts[1] {
					_ = json.NewEncoder(w).Encode(o)
					return
				}
			}
			http.NotFound(w, r)
		case len(parts) == 4 && parts[0] == "orgs" && parts[2] == "projects" && parts[3] == "shop":
			org := strings.TrimPrefix(parts[1], "org-")
			_ = json.NewEncoder(w).Encode(client.Project{ID: "shop-in-" + org, Name: "shop", OrganizationID: "org-" + org})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"project not found","code":"NOT_FOUND"}`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("FPCLOUD_API_URL", srv.URL)
	t.Setenv("FPCLOUD_API_KEY", "fpk_test")
	return f
}

// setFlag sets a root flag for one test, as the command line would, and puts
// it back after. The org and project flags default to the developer's own
// saved context, so a test that means "not given" says so.
func setFlag(t *testing.T, name, value string, changed bool) {
	t.Helper()
	f := rootCmd.Flag(name)
	prev, prevChanged := f.Value.String(), f.Changed
	require.NoError(t, f.Value.Set(value))
	f.Changed = changed
	t.Cleanup(func() {
		_ = f.Value.Set(prev)
		f.Changed = prevChanged
	})
}

func TestAProjectNameIsLookedUpInOneOrganization(t *testing.T) {
	cases := []struct {
		name, org, project, want string
		sa                       bool
		orgs                     int
		err                      string
	}{
		{name: "org/project names its organization", project: "bbb/shop", want: "shop-in-bbb"},
		{name: "--org names the organization", org: "bbb", project: "shop", want: "shop-in-bbb"},
		{name: "the org/project spelling wins over --org", org: "aaa", project: "bbb/shop", want: "shop-in-bbb"},
		{name: "a service account looks in its own organization", sa: true, project: "shop", want: "shop-in-bbb"},
		{name: "a person in one organization looks there", orgs: 1, project: "shop", want: "shop-in-aaa"},
		{name: "a person in several is asked to name one", orgs: 2, project: "shop", err: "--org"},
		{name: "a project that is not there says so", org: "aaa", project: "nope", err: "not found"},
		{name: "a half-written pair is refused", project: "/shop", err: "<org>/<project>"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isolateState(t)
			f := newFakeProjectAPI(t)
			if c.sa {
				f.me = client.MeResponse{Type: "serviceAccount", ServiceAccount: &client.ServiceAccount{Email: "ci@sa.test"}, Organization: f.orgs[1]}
			}
			if c.orgs > 0 {
				f.orgs = f.orgs[:c.orgs]
			}
			setFlag(t, "org", c.org, c.org != "")
			setFlag(t, "project", c.project, true)

			id, err := requireProject()
			if c.err != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), c.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.want, id)
		})
	}
}

// A project id is already what every project route takes, so it is sent as it
// is, with nothing asked first.
func TestAProjectIDIsNotLookedUp(t *testing.T) {
	isolateState(t)
	f := newFakeProjectAPI(t)
	const id = "2a11900f-4773-47ce-8b6e-7182e628fdbf"
	setFlag(t, "project", id, true)
	got, err := requireProject()
	require.NoError(t, err)
	assert.Equal(t, id, got)
	assert.Empty(t, f.asked)
}

// --org without --project would look the saved project's name up in another
// organization, where it is another project or none.
func TestOrgWithoutProjectIsRefusedWhenTheSavedProjectIsElsewhere(t *testing.T) {
	isolateState(t)
	newFakeProjectAPI(t)
	require.NoError(t, saveConfig(&Config{CurrentOrg: "aaa", CurrentProject: "shop"}))
	setFlag(t, "project", "shop", false)

	setFlag(t, "org", "bbb", true)
	_, err := requireProject()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "aaa/shop")

	setFlag(t, "org", "org-aaa", true)
	id, err := requireProject()
	require.NoError(t, err, "the saved organization named another way is the same one")
	assert.Equal(t, "shop-in-aaa", id)

	setFlag(t, "project", "shop", true)
	setFlag(t, "org", "bbb", true)
	id, err = requireProject()
	require.NoError(t, err, "with --project given, --org says where it is")
	assert.Equal(t, "shop-in-bbb", id)
}

// A project saved as current is saved with its organization.
func TestTheSavedProjectCarriesItsOrganization(t *testing.T) {
	isolateState(t)
	newFakeProjectAPI(t)
	cfg := &Config{CurrentOrg: "aaa"}
	require.NoError(t, setContextProject(t.Context(), cfg, &client.Project{ID: "shop-in-bbb", Name: "shop", OrganizationID: "org-bbb"}))
	assert.Equal(t, "bbb", cfg.CurrentOrg)
	assert.Equal(t, "shop", cfg.CurrentProject)
}
