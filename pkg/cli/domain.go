package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"github.com/fogpipe/cloud-cli/pkg/client"
)

var domainCmd = &cobra.Command{
	Use:     "domain",
	Aliases: []string{"domains"},
	Short:   "Manage custom domains",
}

var domainAddCmd = &cobra.Command{
	Use:   "create <domain>",
	Short: "Add a custom domain to an app",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		appRef, _ := cmd.Flags().GetString("app")
		if appRef == "" {
			return fmt.Errorf("--app is required")
		}

		mode, _ := cmd.Flags().GetString("mode")

		c := getClient()
		appID, err := resolveAppID(c, appRef)
		if err != nil {
			return err
		}
		d, err := c.AddDomain(context.Background(), appID, args[0], mode)
		if err != nil {
			return err
		}

		outputFormat := rootCmd.Flag("output").Value.String()

		// Fetch the verification breakdown so we can print the exact DNS
		// records (TXT ownership + CNAME/A pointing) the user must configure.
		vr, verr := c.VerifyDomain(context.Background(), appID, d.Domain)

		if isStructured(outputFormat) {
			if verr == nil {
				return renderData(vr)
			}
			return renderData(d)
		}

		status := d.Status
		if verr == nil && vr.Domain != nil {
			status = vr.Domain.Status
		}
		fmt.Println(renderInfoBox("Custom Domain Added", [][]string{
			{"Domain", d.Domain},
			{"Status", renderStatus(status)},
			{"TLS", tlsCell(d.TLSStatus, d.TLSReason, d.TLSNextAttempt)},
		}))
		fmt.Println()
		if verr == nil {
			renderDomainVerification(vr)
		} else {
			fmt.Println(mutedStyle.Render(fmt.Sprintf("  The DNS records to add could not be read: %v", verr)))
			fmt.Println(mutedStyle.Render(fmt.Sprintf("  fpcloud domain status %s --app %s prints them.", d.Domain, appRef)))
			fmt.Println()
		}
		fmt.Println(mutedStyle.Render("  Once active, this domain is the app's address: its fogpipe.cloud host"))
		fmt.Println(mutedStyle.Render("  is withdrawn, and comes back only when the last domain is removed."))
		fmt.Println()
		return nil
	},
}

var domainRemoveCmd = &cobra.Command{
	Use:     "delete <domain>",
	Aliases: []string{"rm"},
	Short:   "Remove a custom domain from an app",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		appRef, _ := cmd.Flags().GetString("app")
		if appRef == "" {
			return fmt.Errorf("--app is required")
		}

		c := getClient()
		appID, err := resolveAppID(c, appRef)
		if err != nil {
			return err
		}
		if err := c.RemoveDomain(context.Background(), appID, args[0]); err != nil {
			return err
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Domain %q removed from app %s.", args[0], appRef),
		))
		return nil
	},
}

var domainListCmd = &cobra.Command{
	Use:     "list",
	Short:   "List every hostname the project serves, every project's with --org-wide, or one app's domains with --app",
	Aliases: []string{"ls"},
	Long: `List the hostnames a project serves, whatever backs them.

Without --app this is the whole project in one table: every custom domain on
an app or a website, and every platform host, with what serves each — the
same list the console's Domains page shows (fogpipe/cloud-workspace#14). A
domain is a route table over apps (ADR-060), so the SERVES column names the
app or bucket the host lands on by default.

With --app it is that app's own domains, with their routing.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		appRef, _ := cmd.Flags().GetString("app")
		c := getClient()

		if appRef == "" {
			return scopedList[client.DomainStatus]{
				what: "domains", org: c.ListDomainsInOrg,
				project: func(ctx context.Context, projectID string) ([]client.DomainStatus, error) {
					status, _, err := c.ProjectStatus(ctx, projectID, "", client.LoadQuery{})
					if err != nil {
						return nil, err
					}
					return status.Domains, nil
				},
				projectID: func(d client.DomainStatus) string { return d.ProjectID },
				headers:   []string{"DOMAIN", "MODE", "STATUS", "TLS", "SERVES"},
				row:       domainStatusRow,
			}.run(cmd)
		}

		appID, err := resolveAppID(c, appRef)
		if err != nil {
			return err
		}
		domains, err := c.ListDomains(context.Background(), appID)
		if err != nil {
			return err
		}

		rows := make([][]string, len(domains))
		for i, d := range domains {
			routes := "—"
			if len(d.Routes) > 0 {
				routes = fmt.Sprintf("%d apps", len(d.Routes)+1)
			}
			rows[i] = []string{d.Domain, d.Mode, renderStatus(d.Status), tlsCell(d.TLSStatus, d.TLSReason, d.TLSNextAttempt), routes}
		}
		render(
			[]string{"DOMAIN", "MODE", "STATUS", "TLS", "ROUTING"},
			rows,
			domains,
		)

		return nil
	},
}

// domainStatusRow shapes one hostname for a table, app- and bucket-owned
// alike: a platform host shows its source where a custom one shows its mode,
// and the owner is kind/name.
func domainStatusRow(d client.DomainStatus) []string {
	owner := d.Owner
	if owner != "" && d.OwnerKind != "" {
		owner = d.OwnerKind + "/" + d.Owner
	}
	mode := d.Mode
	if mode == "" {
		mode = mutedStyle.Render(d.Source)
	}
	return []string{d.Domain, mode, renderStatus(d.Status), tlsLabel(d.TLSStatus), owner}
}

var domainStatusCmd = &cobra.Command{
	Use:   "status <domain>",
	Short: "Show status and DNS instructions for a domain",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		appRef, _ := cmd.Flags().GetString("app")
		if appRef == "" {
			return fmt.Errorf("--app is required")
		}

		c := getClient()
		appID, err := resolveAppID(c, appRef)
		if err != nil {
			return err
		}

		// The verify endpoint re-checks ownership + pointing live and advances
		// status; it returns the full breakdown and records still needed.
		vr, err := c.VerifyDomain(context.Background(), appID, args[0])
		if err != nil {
			return err
		}
		d := vr.Domain

		outputFormat := rootCmd.Flag("output").Value.String()
		if isStructured(outputFormat) {
			return renderData(vr)
		}

		fmt.Println(renderInfoBox("Domain Status", [][]string{
			{"Domain", d.Domain},
			{"Status", renderStatus(d.Status)},
			{"TLS", tlsCell(d.TLSStatus, d.TLSReason, d.TLSNextAttempt)},
		}))
		fmt.Println()
		if d.Status == "active" {
			fmt.Println(lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("  DNS is configured and the domain is active."))
			fmt.Println()
		} else {
			renderDomainVerification(vr)
		}
		return nil
	},
}

// renderDomainVerification prints the ownership/pointing/cert breakdown plus
// the exact DNS records the user still needs to configure.
func renderDomainVerification(vr *client.DomainVerification) {
	check := func(ok bool) string {
		if ok {
			return lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓")
		}
		return lipgloss.NewStyle().Bold(true).Foreground(colorDanger).Render("✗")
	}
	// A check this mode does not run is neither a tick nor a cross — printing
	// either claimed something about a lookup that never happened (#574).
	state := func(s client.CheckState, label string) string {
		if s == client.CheckNotRequired {
			return mutedStyle.Render("–  " + label + " — not required for this mode")
		}
		return check(s == client.CheckVerified) + " " + label
	}

	fmt.Println(lipgloss.NewStyle().Bold(true).Render("  Verification:"))
	fmt.Printf("    %s\n", state(vr.TXTOwnership, "Domain ownership (TXT)"))
	printDNSFinding(vr.TXTOwnership, vr.TXTReason, vr.TXTFound)
	fmt.Printf("    %s\n", state(vr.DNSPointing, fmt.Sprintf("DNS pointing (%s)", vr.PointingType)))
	printDNSFinding(vr.DNSPointing, vr.PointingReason, vr.PointingFound)
	certLine := "TLS certificate"
	if !vr.CertReady && vr.CertReason != "" {
		certLine += " (" + vr.CertReason + ")"
	}
	if vr.CertReady && vr.CertExpiry != "" {
		certLine += " — expires " + vr.CertExpiry
	}
	fmt.Printf("    %s %s\n", check(vr.CertReady), certLine)
	fmt.Println()

	viaDNS := vr.Domain != nil && vr.Domain.Mode == client.DomainModeDNS
	renderDomainRoutes(vr.Domain)

	txtPending := vr.TXTOwnership == client.CheckPending
	pointingPending := vr.DNSPointing == client.CheckPending

	if !txtPending && !pointingPending && !viaDNS {
		fmt.Println(mutedStyle.Render("  DNS verified. TLS certificate will be issued automatically."))
		fmt.Println()
		return
	}

	fmt.Println(lipgloss.NewStyle().Bold(true).Render("  Add these DNS records:"))
	fmt.Println()
	if txtPending {
		fmt.Println(mutedStyle.Render("  Ownership (TXT):"))
		fmt.Printf("    %s  TXT  → %q\n", vr.TXTRecordName, vr.TXTRecordValue)
		fmt.Println()
	}
	if pointingPending {
		fmt.Println(mutedStyle.Render(fmt.Sprintf("  Pointing (%s):", vr.PointingType)))
		fmt.Printf("    %s  %s  → %s\n", vr.PointingName, vr.PointingType, vr.PointingValue)
		fmt.Println()
	}
	// The dns mode needs no pointing record (DNSPointing is not_required), but
	// does need this one-time ACME DNS-01 delegation — shown unconditionally since
	// fpcloud can't verify it live; cert-manager just retries silently until it's
	// there (#412).
	if viaDNS {
		fmt.Println(mutedStyle.Render("  ACME delegation (CNAME) — required once, before the certificate can issue:"))
		fmt.Printf("    %s  CNAME  → %s\n", vr.AcmeCNAMEName, vr.AcmeCNAMEValue)
		fmt.Println()
	}
	fmt.Println(mutedStyle.Render("  A TLS certificate is issued only after all records above verify."))
	fmt.Println()
	if viaDNS {
		fmt.Println(lipgloss.NewStyle().Bold(true).Render("  Switch DNS:"))
		if vr.CertReady {
			fmt.Println(mutedStyle.Render("  Certificate ready, safe to switch:"))
			fmt.Printf("    %s  %s  → %s\n", vr.PointingName, vr.PointingType, vr.PointingValue)
		} else {
			fmt.Println(mutedStyle.Render("  Not yet. Keep serving from where you are until the certificate is ready."))
		}
		fmt.Println()
	}
}

var domainSetRoutesCmd = &cobra.Command{
	Use:   "set-routes <domain>",
	Short: "Route path prefixes of a domain to other apps",
	Long: `Serve one hostname from several apps by path prefix (#581).

The domain's own app serves "/" — every path not claimed by a route. Each route
sends a more specific prefix to a different app in the same project, so a
frontend and an API can deploy independently on ONE origin instead of two (no
CORS, no cross-site cookies, no relocated OAuth callback).

The request path is not rewritten: an app mounted at /api/ receives /api/orders.

Replace-in-full — the routes given are the complete set.

  fpcloud domain set-routes shop.example.com --app web --route /api/=api
  fpcloud domain set-routes shop.example.com --app web --clear`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		appRef, _ := cmd.Flags().GetString("app")
		if appRef == "" {
			return fmt.Errorf("--app is required")
		}
		routeFlags, _ := cmd.Flags().GetStringArray("route")
		clear, _ := cmd.Flags().GetBool("clear")
		if clear && len(routeFlags) > 0 {
			return fmt.Errorf("--clear cannot be combined with --route")
		}
		if !clear && len(routeFlags) == 0 {
			return fmt.Errorf("specify at least one --route, or --clear to remove all routes")
		}

		c := getClient()
		appID, err := resolveAppID(c, appRef)
		if err != nil {
			return err
		}
		routes, err := parseDomainRoutes(c, routeFlags)
		if err != nil {
			return err
		}

		domain, err := c.SetDomainRoutes(context.Background(), appID, args[0], routes)
		if err != nil {
			return err
		}
		if len(domain.Routes) == 0 {
			fmt.Println(successBox.Render(
				lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
					fmt.Sprintf(" Path routing cleared on %s — app %s serves the whole host.", domain.Domain, appRef),
			))
			return nil
		}
		rows := make([][]string, 0, len(domain.Routes)+1)
		for _, r := range domain.Routes {
			rows = append(rows, []string{r.Path, r.AppName})
		}
		rows = append(rows, []string{"/", appRef})
		render([]string{"PATH", "APP"}, rows, domain)
		return nil
	},
}

// parseDomainRoutes turns repeated --route "path=app" flags into a route table,
// resolving each backend app reference to its id.
func parseDomainRoutes(c *client.Client, flags []string) ([]client.DomainRoute, error) {
	routes := make([]client.DomainRoute, 0, len(flags))
	for _, f := range flags {
		path, appRef, ok := strings.Cut(f, "=")
		if !ok || strings.TrimSpace(path) == "" || strings.TrimSpace(appRef) == "" {
			return nil, fmt.Errorf("invalid --route %q (expected path=app, e.g. /api/=api)", f)
		}
		appID, err := resolveAppID(c, strings.TrimSpace(appRef))
		if err != nil {
			return nil, fmt.Errorf("route %q: %w", f, err)
		}
		routes = append(routes, client.DomainRoute{Path: strings.TrimSpace(path), AppID: appID})
	}
	return routes, nil
}

// renderDomainRoutes prints a domain's path fan-out, if it has one.
func renderDomainRoutes(d *client.Domain) {
	if d == nil || len(d.Routes) == 0 {
		return
	}
	fmt.Println(lipgloss.NewStyle().Bold(true).Render("  Path routing:"))
	fmt.Println()
	for _, r := range d.Routes {
		fmt.Printf("    %s  →  %s\n", r.Path, r.AppName)
	}
	fmt.Println(mutedStyle.Render("    /  →  this app (catch-all)"))
	fmt.Println()
}

func printDNSFinding(s client.CheckState, reason client.DNSReason, found []string) {
	if s != client.CheckPending || reason == "" {
		return
	}
	why := map[client.DNSReason]string{
		client.DNSNoRecord:        "no record found",
		client.DNSWrongValue:      "a record is there, with another value",
		client.DNSPointsElsewhere: "the domain points somewhere else",
		client.DNSLookupFailed:    "the domain's nameservers did not answer; checked again on its own",
	}[reason]
	if why == "" {
		why = string(reason)
	}
	fmt.Println(mutedStyle.Render("        " + why))
	if len(found) > 0 {
		fmt.Println(mutedStyle.Render("        found: " + strings.Join(found, ", ")))
	}
}

func init() {
	domainAddCmd.Flags().String("app", "", "App name or ID (required)")
	domainAddCmd.Flags().String("mode", "", "Attachment mode: verified (default), on_demand (no TXT ownership proof, HTTP-01 cert on pointing), or dns (TXT ownership and a DNS-01 cert, no pointing: a site moving here from another host, a host behind a TLS-terminating proxy, or *.zone)")
	domainRemoveCmd.Flags().String("app", "", "App name or ID (required)")
	domainListCmd.Flags().String("app", "", "List one app's domains instead of the whole project's")
	addOrgWideFlag(domainListCmd)
	domainListCmd.MarkFlagsMutuallyExclusive("app", "org-wide")
	domainStatusCmd.Flags().String("app", "", "App name or ID (required)")
	domainSetRoutesCmd.Flags().String("app", "", "App name or ID owning the domain (required)")
	domainSetRoutesCmd.Flags().StringArray("route", nil, "Route a path prefix to another app: path=app (repeatable, e.g. /api/=api)")
	domainSetRoutesCmd.Flags().Bool("clear", false, "Remove all path routes; the domain's own app serves the whole host")

	domainCmd.AddCommand(domainAddCmd, domainRemoveCmd, domainListCmd, domainStatusCmd, domainSetRoutesCmd)
	rootCmd.AddCommand(domainCmd)
}
