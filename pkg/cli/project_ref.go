package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/fogpipe/cloud-cli/pkg/client"
)

// A project's name is unique only within its organization, so a project is
// named by the pair: `<org>/<project>`, the org being its short id (or any
// reference the API takes for an org). Every project reference the CLI is
// given, whether from --project, the saved context or an argument, is turned
// into the project's id here and nowhere else, and only the id is sent on to
// the routes under /projects/.
//
// A reference is resolved in one organization:
//
//   - the one it names itself, `<org>/<project>`;
//   - else --org, or the saved context's organization;
//   - else, for a service account, the organization it belongs to;
//   - else the caller's only organization. A person in several is asked to
//     name one rather than handed whichever answered first.
//
// A project id is taken as it is.

// requireProject returns the id of the project the command acts on: --project,
// or the saved context's project.
func requireProject() (string, error) {
	if ref := rootCmd.Flag("project").Value.String(); looksLikeUUID(ref) {
		return ref, nil
	}
	p, err := currentProject(commandContext())
	if err != nil {
		return "", err
	}
	return p.ID, nil
}

// currentProject is requireProject's project.
func currentProject(ctx context.Context) (*client.Project, error) {
	ref := rootCmd.Flag("project").Value.String()
	if ref == "" {
		return nil, fmt.Errorf("no project specified; use --project flag or `fpcloud switch`")
	}
	if err := savedProjectFitsOrg(ctx); err != nil {
		return nil, err
	}
	return resolveProjectRef(ctx, ref)
}

// savedProjectFitsOrg refuses --org given without --project when the saved
// project is in another organization: that project's name, looked up in the org
// just named, is a different project or none.
func savedProjectFitsOrg(ctx context.Context) error {
	orgFlag, projectFlag := rootCmd.Flag("org"), rootCmd.Flag("project")
	if !orgFlag.Changed || projectFlag.Changed {
		return nil
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if cfg.CurrentProject == "" || cfg.CurrentOrg == "" {
		return nil
	}
	named := orgFlag.Value.String()
	if named == cfg.CurrentOrg {
		return nil
	}
	if a, err := resolveOrgRef(ctx, named); err == nil {
		if b, err := resolveOrgRef(ctx, cfg.CurrentOrg); err == nil && a == b {
			return nil
		}
	}
	return fmt.Errorf("the saved project %s/%s is not in organization %s; name the project too: --project <name>, or --project %s/<name>",
		cfg.CurrentOrg, cfg.CurrentProject, named, named)
}

// resolveProjectRef turns a project reference into the project.
func resolveProjectRef(ctx context.Context, ref string) (*client.Project, error) {
	c := getClient()
	var (
		p   *client.Project
		err error
	)
	switch org, name, qualified := strings.Cut(ref, "/"); {
	case looksLikeUUID(ref):
		p, err = c.GetProject(ctx, ref)
	case qualified:
		if org == "" || name == "" {
			return nil, fmt.Errorf("project %q: write it as <org>/<project>", ref)
		}
		p, err = c.GetProjectInOrg(ctx, org, name)
	default:
		org, oerr := projectOrg(ctx)
		if oerr != nil {
			return nil, oerr
		}
		p, err = c.GetProjectInOrg(ctx, org, ref)
	}
	if err != nil {
		return nil, fmt.Errorf("project %s: %w", ref, err)
	}
	return p, nil
}

// projectOrg is the organization a bare project name is looked up in.
func projectOrg(ctx context.Context) (string, error) {
	if org := rootCmd.Flag("org").Value.String(); org != "" {
		return org, nil
	}
	if me, err := getClient().GetMe(ctx); err == nil && me.Type == "serviceAccount" && me.Organization != nil {
		return me.Organization.ID, nil
	}
	return resolveCurrentOrgID(ctx)
}

// commandContext is the running command's context, or a background one when
// a function is called outside a command (a test, a completion).
func commandContext() context.Context {
	if ctx := rootCmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// projectLabel is how a message names a project: `<org>/<project>`, the org by
// its short id, or the bare name when the organization cannot be read.
func projectLabel(ctx context.Context, p *client.Project) string {
	if org, err := getClient().GetOrg(ctx, p.OrganizationID); err == nil && org.ShortID != "" {
		return org.ShortID + "/" + p.Name
	}
	return p.Name
}

// setContextProject makes p the saved context's project, and its organization
// the saved organization with it: the saved project is a name, and a name means
// nothing without the organization it is in.
func setContextProject(ctx context.Context, cfg *Config, p *client.Project) error {
	org, err := getClient().GetOrg(ctx, p.OrganizationID)
	if err != nil {
		return fmt.Errorf("read the organization of project %s: %w", p.Name, err)
	}
	applyOrg(cfg, org)
	cfg.CurrentProject = p.Name
	return nil
}
