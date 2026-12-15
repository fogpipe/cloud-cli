package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/charmbracelet/lipgloss"
	"github.com/fogpipe/cloud-cli/pkg/client"
	"github.com/spf13/cobra"
)

// website.go is the static-website facade (#342 layer 2, ADR-043): the simplest
// way to run static pages on fpcloud. A website IS a bucket with website
// serving enabled — these commands compose the bucket control plane and the
// `storage sync` data plane so a tenant never touches buckets/keys directly.

var websiteCmd = &cobra.Command{
	Use:     "website",
	Aliases: []string{"websites", "web"},
	Short:   "Host static websites (a thin facade over object storage)",
	Long: "Host static websites on fpcloud. A website is an object-storage bucket with\n" +
		"public web serving enabled; `website deploy` creates everything on first use.\n\n" +
		"  fpcloud website deploy mysite ./public\n" +
		"  # → https://mysite-<project>-<org>-web.fogpipe.cloud",
}

// websiteFlags reads the shared serving-convention flags. --spa sets the error
// document to the index document (the classic S3-website SPA fallback).
func websiteFlags(cmd *cobra.Command) (index, errorDoc string, spa bool) {
	index, _ = cmd.Flags().GetString("index")
	errorDoc, _ = cmd.Flags().GetString("error")
	spa, _ = cmd.Flags().GetBool("spa")
	if index == "" {
		index = "index.html"
	}
	if spa {
		errorDoc = index
	}
	return index, errorDoc, spa
}

// findWebsiteBucket returns the project's bucket named name, or nil.
func findWebsiteBucket(c *client.Client, name string) (*client.Bucket, error) {
	project, err := requireProject()
	if err != nil {
		return nil, err
	}
	buckets, err := c.ListBuckets(context.Background(), project)
	if err != nil {
		return nil, err
	}
	for _, b := range buckets {
		if b.Name == name {
			return b, nil
		}
	}
	return nil, nil
}

// ensureWebsite makes sure a bucket named name exists with web serving enabled
// (creating/enabling as needed) and returns it. The idempotent bootstrap behind
// `website create` and `website deploy`.
//
// firewall, when set, is attached in the same requests that create the
// bucket and enable the site, so no host of the site is ever served without
// it: attaching after the site is enabled leaves it open until the edge has
// taken the attach.
func ensureWebsite(c *client.Client, name, index, errorDoc, firewall string) (*client.Bucket, error) {
	b, err := findWebsiteBucket(c, name)
	if err != nil {
		return nil, err
	}
	if b == nil {
		project, err := requireProject()
		if err != nil {
			return nil, err
		}
		b, err = c.CreateBucket(context.Background(), project, client.CreateBucketRequest{Name: name, Firewall: firewall})
		if err != nil {
			return nil, explainFirewallError(err)
		}
	}
	if !b.WebsiteEnabled || b.WebsiteIndexDocument != index || b.WebsiteErrorDocument != errorDoc || firewall != "" {
		b, err = c.SetBucketWebsite(context.Background(), b.ID, client.SetBucketWebsiteRequest{
			Enabled: true, IndexDocument: index, ErrorDocument: errorDoc, Firewall: firewall,
		})
		if err != nil {
			return nil, explainFirewallError(err)
		}
	}
	return b, nil
}

var websiteCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Create a website (a public web-served bucket)",
	Long: "Create a website: an object-storage bucket with public web serving enabled.\n" +
		"Content is world-readable over HTTP by definition: that is the product.\n\n" +
		"--firewall attaches a firewall as the website is created, so it is never\n" +
		"served without it:\n\n" +
		"  fpcloud website create docs --firewall office\n\n" +
		"Attaching one afterwards (website update --firewall) leaves the site open to\n" +
		"everyone until the edge has taken the firewall, a few seconds.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		index, errorDoc, _ := websiteFlags(cmd)
		firewall, _ := cmd.Flags().GetString("firewall")
		if cmd.Flags().Changed("firewall") && firewall == "" {
			return usageError{errors.New("--firewall needs a firewall's name")}
		}
		c := getClient()

		outputFormat := rootCmd.Flag("output").Value.String()
		var b *client.Bucket
		var err error
		action := func() { b, err = ensureWebsite(c, args[0], index, errorDoc, firewall) }
		if !isStructured(outputFormat) {
			withSpinner("Creating website...", action)
		} else {
			action()
		}
		if err != nil {
			return err
		}
		if isStructured(outputFormat) {
			return renderData(b)
		}
		fmt.Println(renderInfoBox("Website Created", websiteInfoPairs(b)))
		if b.Firewall != nil {
			printFirewallFindings(b.Firewall.Findings)
		}
		fmt.Println(mutedStyle.Render("Deploy content with: fpcloud website deploy " + b.Name + " <dir>"))
		return nil
	},
}

var websiteDeployCmd = &cobra.Command{
	Use:   "deploy <name> <dir>",
	Short: "Deploy a directory to a website (creates the website on first use)",
	Long: "Sync a local directory to a website and serve it publicly. Creates the\n" +
		"website (bucket + web serving) if it doesn't exist yet.\n\n" +
		"Each deploy publishes a new version. It holds the directory, plus every\n" +
		"file of the live version that --include/--exclude held out of the upload,\n" +
		"plus, with --keep-extra, every live file no longer present locally. Every\n" +
		"other live file is absent from the new version, and is printed as a drop,\n" +
		"in --dryrun too.",
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		index, errorDoc, _ := websiteFlags(cmd)
		keepExtra, _ := cmd.Flags().GetBool("keep-extra")
		dryrun, _ := cmd.Flags().GetBool("dryrun")
		rules := *(cmd.Context().Value(filterCtxKey).(*[]filterRule))
		c := getClient()

		b, err := ensureWebsite(c, args[0], index, errorDoc, "")
		if err != nil {
			return err
		}
		// Upload to an immutable, internal version prefix (#439). Deploys are
		// atomic: nothing is served from the new version until PublishWebsiteVersion
		// flips the Ingress rewrite + Garage error_document onto it. The version
		// never appears in the public URL.
		present, err := listWebsiteVersions(context.Background(), c, b.Name)
		if err != nil {
			return err
		}
		next := nextWebsiteVersion(present, b.WebsiteVersion)
		// Web cache defaults are on here and nowhere else: this is the path whose
		// objects are served over HTTP, so a policy is wanted. A plain
		// `storage cp` of a data object should not silently acquire one.
		ccFlags, _ := cmd.Flags().GetStringArray("cache-control")
		cacheRules, err := parseCacheControlFlags(ccFlags)
		if err != nil {
			return err
		}
		local, err := listMeta(context.Background(), nil, false, args[1], "", true)
		if err != nil {
			return err
		}
		live, err := listLiveWebsite(context.Background(), c, b)
		if err != nil {
			return err
		}
		carry, drop := planWebsiteCarry(live, local, rules, keepExtra)
		if err := runSync(args[1], fmt.Sprintf("fps://%s/v%d/", b.Name, next), syncOptions{
			dryrun: dryrun, rules: rules,
			put: putOpts{webCache: true, cacheRules: cacheRules},
		}); err != nil {
			return err
		}
		if err := carryWebsiteFiles(context.Background(), c, b, next, carry, dryrun); err != nil {
			return err
		}
		for _, rel := range drop {
			if verbose() {
				fmt.Printf("%sdrop: fps://%s/%s (live in v%d, absent from v%d)\n", dryPrefix(dryrun), b.Name, rel, b.WebsiteVersion, next)
			}
		}
		if dryrun {
			return nil
		}
		b, err = c.PublishWebsiteVersion(context.Background(), b.ID, next)
		if err != nil {
			return err
		}
		// Retention: prune versions beyond --keep (never the live one). Best-effort
		// — a GC failure must not fail an otherwise-successful deploy.
		keep, _ := cmd.Flags().GetInt("keep")
		if err := pruneWebsiteVersions(context.Background(), c, b, keep); err != nil {
			fmt.Println(mutedStyle.Render("note: could not prune old versions: " + err.Error()))
		}
		url := b.URL
		if url == "" {
			url = mutedStyle.Render("(served host not configured on this API)")
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Deployed %s → %s (v%d)", args[1], lipgloss.NewStyle().Bold(true).Foreground(colorInfo).Render(url), next),
		))
		return nil
	},
}

// listLiveWebsite lists the files of the version the website serves now, keyed
// by their path within the site; empty when nothing has been published yet.
func listLiveWebsite(ctx context.Context, c *client.Client, b *client.Bucket) (map[string]fileMeta, error) {
	if b.WebsiteVersion < 1 {
		return map[string]fileMeta{}, nil
	}
	out := map[string]fileMeta{}
	err := retryOnAuth(func(refresh bool) error {
		cli, bkt, err := bucketS3Client(ctx, c, b.Name, refresh)
		if err != nil {
			return err
		}
		out, err = listMeta(ctx, &remote{cli: cli, bucket: bkt, name: b.Name}, true, "", fmt.Sprintf("v%d/", b.WebsiteVersion), false)
		return err
	})
	return out, err
}

// planWebsiteCarry decides what of the live version a deploy keeps. A deploy
// writes into a fresh version prefix, so nothing reaches it unless it is
// uploaded or carried: a live file held out of the upload by a filter is
// carried, as a filtered `storage sync` leaves it in place, and with keepExtra
// so is a live file no longer present locally. Every other live file not
// uploaded is dropped from the new version.
func planWebsiteCarry(live, local map[string]fileMeta, rules []filterRule, keepExtra bool) ([]string, []string) {
	carry, drop := []string{}, []string{}
	for rel := range live {
		_, present := local[rel]
		included := includedByFilters(rules, rel)
		switch {
		case !included:
			carry = append(carry, rel)
		case present:
		case keepExtra:
			carry = append(carry, rel)
		default:
			drop = append(drop, rel)
		}
	}
	sort.Strings(carry)
	sort.Strings(drop)
	return carry, drop
}

// carryWebsiteFiles copies each carried file from the live version into the
// new one within the bucket, keeping the object's own Content-Type and
// Cache-Control: it was published with them, and this deploy did not upload it.
func carryWebsiteFiles(ctx context.Context, c *client.Client, b *client.Bucket, next int, rels []string, dryrun bool) error {
	if len(rels) == 0 {
		return nil
	}
	return retryOnAuth(func(refresh bool) error {
		cli, bkt, err := bucketS3Client(ctx, c, b.Name, refresh)
		if err != nil {
			return err
		}
		dst := &remote{cli: cli, bucket: bkt, name: b.Name}
		for _, rel := range rels {
			from := joinKey(fmt.Sprintf("v%d", b.WebsiteVersion), rel)
			to := joinKey(fmt.Sprintf("v%d", next), rel)
			if !dryrun {
				if err := copyWithinBucket(ctx, cli, bkt, from, to); err != nil {
					return fmt.Errorf("carry %s from v%d: %w", rel, b.WebsiteVersion, err)
				}
			}
			logTransfer("carry", dst.url(from), dst.url(to), dryrun)
		}
		return nil
	})
}

func copyWithinBucket(ctx context.Context, cli *s3.Client, bucket, from, to string) error {
	_, err := cli.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:            &bucket,
		Key:               &to,
		CopySource:        aws.String((&url.URL{Path: bucket + "/" + from}).EscapedPath()),
		MetadataDirective: s3types.MetadataDirectiveCopy,
	})
	return err
}

// defaultWebsiteVersionsKept is how many recent website versions retention keeps
// (older ones are pruned after a deploy) when --keep is not given.
const defaultWebsiteVersionsKept = 5

// websiteVersionRe matches a top-level published-version prefix "v<N>/".
var websiteVersionRe = regexp.MustCompile(`^v(\d+)/$`)

// listWebsiteVersions returns the version numbers physically present in the
// bucket (its top-level v<N>/ prefixes), ascending.
func listWebsiteVersions(ctx context.Context, c *client.Client, name string) ([]int, error) {
	var versions []int
	err := retryOnAuth(func(refresh bool) error {
		cli, bkt, err := bucketS3Client(ctx, c, name, refresh)
		if err != nil {
			return err
		}
		versions = versions[:0]
		return listObjects(ctx, cli, bkt, "v", "/",
			func(s3types.Object) error { return nil },
			func(prefix string) error {
				if m := websiteVersionRe.FindStringSubmatch(prefix); m != nil {
					n, _ := strconv.Atoi(m[1])
					versions = append(versions, n)
				}
				return nil
			})
	})
	if err != nil {
		return nil, err
	}
	sort.Ints(versions)
	return versions, nil
}

// nextWebsiteVersion picks the prefix a deploy uploads into: one past the
// highest that EXISTS, not one past the version that is live (#475).
//
// Counting from the live pointer reuses a number whenever a deploy uploads
// v<N>/ and then fails to publish it — the site stays at N-1, and the retry
// writes a second build into the prefix the abandoned one already occupies.
// With --keep-extra (no prune) the two trees merge, and the prefix then holds a
// mixture of builds that never existed together, which is exactly the
// immutability rollback depends on.
//
// Allocating from what is there burns the number instead: the abandoned prefix
// is left alone, retention prunes it later, and every version prefix stays a
// faithful snapshot of one deploy. The live pointer is consulted as a floor:
// the pointer only moves once a flip has landed (fogpipe/cloud-workspace#327),
// so it never runs ahead of the store, but a listing that missed the live
// prefix must still not hand its number out again.
func nextWebsiteVersion(present []int, live int) int {
	highest := live
	for _, v := range present {
		if v > highest {
			highest = v
		}
	}
	return highest + 1
}

// pruneWebsiteVersions deletes version prefixes beyond the newest keep, never
// touching the currently-served version (which may be older than newest after a
// rollback).
func pruneWebsiteVersions(ctx context.Context, c *client.Client, b *client.Bucket, keep int) error {
	if keep < 1 {
		keep = defaultWebsiteVersionsKept
	}
	versions, err := listWebsiteVersions(ctx, c, b.Name)
	if err != nil {
		return err
	}
	sort.Sort(sort.Reverse(sort.IntSlice(versions)))
	var toDelete []int
	for i, v := range versions {
		if i < keep || v == b.WebsiteVersion {
			continue
		}
		toDelete = append(toDelete, v)
	}
	if len(toDelete) == 0 {
		return nil
	}
	return retryOnAuth(func(refresh bool) error {
		cli, bkt, err := bucketS3Client(ctx, c, b.Name, refresh)
		if err != nil {
			return err
		}
		for _, v := range toDelete {
			if err := deleteWebsiteVersion(ctx, cli, bkt, v); err != nil {
				return err
			}
		}
		return nil
	})
}

// deleteWebsiteVersion removes every object under the v<version>/ prefix in
// batches of up to 1000 (the DeleteObjects limit).
func deleteWebsiteVersion(ctx context.Context, cli *s3.Client, bucket string, version int) error {
	prefix := fmt.Sprintf("v%d/", version)
	var ids []s3types.ObjectIdentifier
	flush := func() error {
		if len(ids) == 0 {
			return nil
		}
		_, err := cli.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: &bucket,
			Delete: &s3types.Delete{Objects: ids, Quiet: aws.Bool(true)},
		})
		ids = ids[:0]
		return err
	}
	if err := listObjects(ctx, cli, bucket, prefix, "", func(o s3types.Object) error {
		ids = append(ids, s3types.ObjectIdentifier{Key: o.Key})
		if len(ids) >= 1000 {
			return flush()
		}
		return nil
	}, nil); err != nil {
		return err
	}
	return flush()
}

var websiteRollbackCmd = &cobra.Command{
	Use:   "rollback <name>",
	Short: "Roll back a website to a previously deployed version",
	Long: "Instantly re-point a website at a retained prior version — no re-upload,\n" +
		"no rebuild. Defaults to the previous published version; --to picks a\n" +
		"specific one. Only versions this site has actually served are offered;\n" +
		"see them with `website versions`.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		b, err := requireWebsite(c, args[0])
		if err != nil {
			return err
		}
		if b.WebsiteVersion < 1 {
			return fmt.Errorf("website %q has no deployed version to roll back from", args[0])
		}
		// Roll back to what was PUBLISHED, never to what is merely present in the
		// bucket (#476). A deploy uploads its prefix before the flip that makes it
		// live, so a failed publish leaves a complete tree behind that has never
		// served a request — and this is the command reached for after something
		// has already gone wrong, by someone assuming every version offered was
		// once in production.
		versions, err := c.ListWebsiteVersions(context.Background(), b.ID)
		if err != nil {
			return err
		}
		target, _ := cmd.Flags().GetInt("to")
		if target == 0 {
			prev := previousWebsiteVersion(versions, b.WebsiteVersion)
			if prev == 0 {
				return fmt.Errorf("no earlier version to roll back to (current is v%d)", b.WebsiteVersion)
			}
			target = prev
		}
		if target == b.WebsiteVersion {
			return fmt.Errorf("website is already serving v%d", target)
		}
		if err := checkRollbackTarget(versions, target); err != nil {
			return err
		}
		b, err = c.PublishWebsiteVersion(context.Background(), b.ID, target)
		if err != nil {
			return err
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Rolled back %s to v%d → %s", args[0], target, lipgloss.NewStyle().Bold(true).Foreground(colorInfo).Render(b.URL)),
		))
		return nil
	},
}

// previousWebsiteVersion is the version a bare `website rollback` returns to:
// the most recent one published before the live version that the bucket still
// holds. Not live-minus-one — version numbers have gaps wherever a publish
// failed, and the number below the live one is as likely to be an abandoned
// upload as a build that ever served traffic.
func previousWebsiteVersion(versions []*client.WebsiteVersion, live int) int {
	for _, v := range versions {
		if v.Version < live && v.Retained {
			return v.Version
		}
	}
	return 0
}

// checkRollbackTarget explains a target the site cannot return to. The two
// refusals are different facts and read as different problems: a version that
// was never live is not a version at all, while one whose files retention has
// pruned was real and is simply gone.
func checkRollbackTarget(versions []*client.WebsiteVersion, target int) error {
	for _, v := range versions {
		if v.Version != target {
			continue
		}
		if !v.Retained {
			return fmt.Errorf("version v%d is no longer retained — its files were pruned, so there is nothing left to serve", target)
		}
		return nil
	}
	available := []string{}
	for _, v := range versions {
		if v.Retained {
			available = append(available, fmt.Sprintf("v%d", v.Version))
		}
	}
	if len(available) == 0 {
		return fmt.Errorf("version v%d was never published, and this site has no other published version to roll back to", target)
	}
	return fmt.Errorf("version v%d was never published — a prefix with that name may exist in the bucket from a deploy that failed to go live, but the site has never served it (published: %s)", target, strings.Join(available, ", "))
}

var websiteListCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List the current project's websites",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID, err := requireProject()
		if err != nil {
			return err
		}
		c := getClient()
		buckets, err := c.ListBuckets(context.Background(), projectID)
		if err != nil {
			return err
		}
		sites := make([]*client.Bucket, 0, len(buckets))
		for _, b := range buckets {
			if b.WebsiteEnabled {
				sites = append(sites, b)
			}
		}
		rows := make([][]string, len(sites))
		for i, b := range sites {
			rows[i] = []string{b.Name, dashIfEmpty(b.URL)}
		}
		render([]string{"NAME", "URL"}, rows, sites)
		return nil
	},
}

var websiteVersionsCmd = &cobra.Command{
	Use:   "versions <name>",
	Short: "List a website's published versions",
	Long: "Every version this site has served, newest first — what `website rollback`\n" +
		"can return to. A version appears here because it went live, not because\n" +
		"its files are in the bucket: a deploy that failed to publish leaves those\n" +
		"behind too, and they were never served. RETAINED says the files are still\n" +
		"there; retention prunes older ones after each deploy.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		b, err := requireWebsite(c, args[0])
		if err != nil {
			return err
		}
		versions, err := c.ListWebsiteVersions(context.Background(), b.ID)
		if err != nil {
			return err
		}
		rows := make([][]string, len(versions))
		for i, v := range versions {
			rows[i] = []string{
				fmt.Sprintf("v%d", v.Version),
				v.PublishedAt.Local().Format("2006-01-02 15:04"),
				yesNo(v.Retained),
				yesNo(v.Live),
			}
		}
		render([]string{"VERSION", "PUBLISHED", "RETAINED", "LIVE"}, rows, versions)
		return nil
	},
}

var websiteShowCmd = &cobra.Command{
	Use:     "show <name>",
	Aliases: []string{"get", "status"},
	Short:   "Show a website's details",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		b, err := findWebsiteBucket(c, args[0])
		if err != nil {
			return err
		}
		if b == nil {
			return notFoundf("website %q not found in the current project", args[0])
		}
		outputFormat := rootCmd.Flag("output").Value.String()
		if isStructured(outputFormat) {
			return renderData(b)
		}
		fmt.Println(renderInfoBox("Website", websiteInfoPairs(b)))
		return nil
	},
}

var websiteUpdateCmd = &cobra.Command{
	Use:   "update <name>",
	Short: "Update a website's serving conventions, vanity slug, or firewall",
	Long: "Update a website's index/error documents, SPA fallback, vanity slug, or firewall.\n" +
		"--slug moves the site to <slug>.<tenant-domain> (globally unique);\n" +
		"--slug \"\" reverts to the derived host.\n\n" +
		"--firewall attaches a firewall, by name, replacing any the website has; it\n" +
		"covers every host the website is served on. --no-firewall detaches it. Either\n" +
		"waits until the edge has followed and fails if it could not; --no-wait returns\n" +
		"once the change is accepted. An attach that denies the address the request\n" +
		"came from is made, and the command warns that it did.\n\n" +
		"  fpcloud website update docs --firewall office\n" +
		"  fpcloud website update docs --no-firewall",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		conventionsChanged := cmd.Flags().Changed("index") || cmd.Flags().Changed("error") || cmd.Flags().Changed("spa")
		slugChanged := cmd.Flags().Changed("slug")
		firewall, err := firewallAttachmentFrom(cmd)
		if err != nil {
			return err
		}
		if !conventionsChanged && !slugChanged && firewall == nil {
			return fmt.Errorf("nothing to update: set --index/--error/--spa, --slug, --firewall and/or --no-firewall")
		}
		c := getClient()
		b, err := findWebsiteBucket(c, args[0])
		if err != nil {
			return err
		}
		if b == nil {
			return notFoundf("website %q not found in the current project", args[0])
		}
		if conventionsChanged {
			index, errorDoc, _ := websiteFlags(cmd)
			b, err = c.SetBucketWebsite(context.Background(), b.ID, client.SetBucketWebsiteRequest{
				Enabled: true, IndexDocument: index, ErrorDocument: errorDoc,
			})
			if err != nil {
				return err
			}
		}
		if slugChanged {
			slug, _ := cmd.Flags().GetString("slug")
			b, err = c.SetBucketURLSlug(context.Background(), b.ID, slug)
			if err != nil {
				return err
			}
		}
		outputFormat := rootCmd.Flag("output").Value.String()
		if firewall != nil {
			// The bucket is read again afterwards so the output carries the
			// firewall as the edge now has it.
			if err := firewall.apply(cmd.Context(), websiteFirewallAPI(c, b.ID), isStructured(outputFormat)); err != nil {
				return err
			}
			if b, err = c.GetBucket(cmd.Context(), b.ID); err != nil {
				return err
			}
		}
		if isStructured(outputFormat) {
			return renderData(b)
		}
		fmt.Println(renderInfoBox("Website Updated", websiteInfoPairs(b)))
		return nil
	},
}

var websiteDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete a website and its content",
	Long: "Delete a website: removes the site's content and the underlying bucket.\n" +
		"Without --force, a non-empty site is refused (like bucket delete).",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		force, _ := cmd.Flags().GetBool("force")
		yes, _ := cmd.Flags().GetBool("yes")
		if !yes {
			ok, err := confirm(
				fmt.Sprintf("Delete website %q?", args[0]),
				"The site goes offline and its content is deleted. This cannot be undone.",
				"Yes, delete")
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}

		c := getClient()
		b, err := findWebsiteBucket(c, args[0])
		if err != nil {
			return err
		}
		if b == nil {
			return notFoundf("website %q not found in the current project", args[0])
		}
		if force {
			if err := emptyBucket(c, b.Name); err != nil {
				return fmt.Errorf("empty website content: %w", err)
			}
		}
		if err := c.DeleteBucket(context.Background(), b.ID); err != nil {
			var apiErr *client.APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
				return fmt.Errorf("website %q still has content: re-run with --force to delete everything", args[0])
			}
			return err
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Website %q deleted.", args[0]),
		))
		return nil
	},
}

var websiteDomainCmd = &cobra.Command{
	Use:     "domain",
	Aliases: []string{"domains"},
	Short:   "Custom domains for a website",
}

// requireWebsite resolves a website name to its bucket, erroring when absent.
func requireWebsite(c *client.Client, name string) (*client.Bucket, error) {
	b, err := findWebsiteBucket(c, name)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, notFoundf("website %q not found in the current project", name)
	}
	return b, nil
}

var websiteLogsCmd = &cobra.Command{
	Use:   "logs <name>",
	Short: "Read the requests a website was served",
	Long: `Read the requests a website was served, one line per request.

A website prints nothing of its own, so its log is its requests as the
platform answered them: method, host and path, status, how long the file
took to serve and what went out, and the request id with --timestamps. Every
read comes from the platform's log store, following included, which keeps
14 days. The platform keeps no client address and no query string, so a line
never holds either.

  fpcloud website logs mysite --since 24h
  fpcloud website logs mysite --status 404 --since 1h
  fpcloud website logs mysite --follow

--follow replays the window, then keeps printing. --until has no meaning while
following and is refused. A site logging fewer lines than it serves is said
in a last line, "N of M requests over the range were logged". With -o json
every line is one JSON record, and the last one, source "summary", carries
those two counts.

--denied reads the requests the website's firewall refused instead: one row
per client address, with how many requests it made, the first and last of
them, and the paths it asked for most. --lines prints every refusal as a line,
and --follow follows them. They are kept 14 days.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		follow, _ := cmd.Flags().GetBool("follow")
		tail, _ := cmd.Flags().GetInt("tail")
		since, _ := cmd.Flags().GetString("since")
		until, _ := cmd.Flags().GetString("until")
		timestamps, _ := cmd.Flags().GetBool("timestamps")
		status, _ := cmd.Flags().GetString("status")
		source, group, err := deniedRead(cmd, "", follow)
		if err != nil {
			return err
		}

		if follow && until != "" {
			return fmt.Errorf("--until names where a read stops and --follow never does; drop one")
		}
		format, err := logsFormat()
		if err != nil {
			return err
		}

		c := getClient()
		b, err := requireWebsite(c, args[0])
		if err != nil {
			return err
		}
		body, err := c.GetWebsiteLogs(context.Background(), b.ID, client.LogsQuery{
			Follow: follow, Tail: tail, Since: since, Until: until, Timestamps: timestamps,
			Status: status, Format: format, Source: source, Group: group,
		})
		if err != nil {
			return err
		}
		defer body.Close()
		_, err = io.Copy(os.Stdout, body)
		return err
	},
}

var websiteDomainAddCmd = &cobra.Command{
	Use:   "add <website> <domain>",
	Short: "Attach a custom domain to a website",
	Long: "Attach a custom domain (e.g. www.example.com) to a website. The domain\n" +
		"starts unverified: add the printed TXT + pointing records at your DNS\n" +
		"provider, then run `website domain status` to advance it. TLS issues\n" +
		"automatically once verification passes.",
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		b, err := requireWebsite(c, args[0])
		if err != nil {
			return err
		}
		if _, err := c.AddBucketDomain(context.Background(), b.ID, args[1]); err != nil {
			return err
		}
		vr, err := c.VerifyBucketDomain(context.Background(), b.ID, args[1])
		if err != nil {
			return err
		}
		outputFormat := rootCmd.Flag("output").Value.String()
		if isStructured(outputFormat) {
			return renderData(vr)
		}
		renderDomainVerification(vr)
		fmt.Println(mutedStyle.Render("  Once active, this domain is the site's address: its fogpipe.cloud host"))
		fmt.Println(mutedStyle.Render("  is withdrawn, and comes back only when the last domain is removed."))
		fmt.Println()
		return nil
	},
}

var websiteDomainListCmd = &cobra.Command{
	Use:     "list <website>",
	Aliases: []string{"ls"},
	Short:   "List a website's custom domains",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		b, err := requireWebsite(c, args[0])
		if err != nil {
			return err
		}
		domains, err := c.ListBucketDomains(context.Background(), b.ID)
		if err != nil {
			return err
		}
		rows := make([][]string, len(domains))
		for i, d := range domains {
			rows[i] = []string{d.Domain, renderStatus(d.Status), d.TLSStatus}
		}
		render([]string{"DOMAIN", "STATUS", "TLS"}, rows, domains)
		return nil
	},
}

var websiteDomainStatusCmd = &cobra.Command{
	Use:     "status <website> <domain>",
	Aliases: []string{"verify"},
	Short:   "Re-check a domain's ownership/pointing/TLS and show what's missing",
	Args:    cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		b, err := requireWebsite(c, args[0])
		if err != nil {
			return err
		}
		vr, err := c.VerifyBucketDomain(context.Background(), b.ID, args[1])
		if err != nil {
			return err
		}
		outputFormat := rootCmd.Flag("output").Value.String()
		if isStructured(outputFormat) {
			return renderData(vr)
		}
		renderDomainVerification(vr)
		return nil
	},
}

var websiteDomainRemoveCmd = &cobra.Command{
	Use:   "remove <website> <domain>",
	Short: "Detach a custom domain from a website",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		b, err := requireWebsite(c, args[0])
		if err != nil {
			return err
		}
		if err := c.RemoveBucketDomain(context.Background(), b.ID, args[1]); err != nil {
			return err
		}
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Domain %q removed.", args[1]),
		))
		return nil
	},
}

// emptyBucket deletes every object in the bucket via the data plane (the
// engine behind `website delete --force`).
func emptyBucket(c *client.Client, bucketRef string) error {
	ctx := context.Background()
	return retryOnAuth(func(force bool) error {
		cli, s3bucket, err := bucketS3Client(ctx, c, bucketRef, force)
		if err != nil {
			return err
		}
		var batch []s3types.ObjectIdentifier
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			_, err := cli.DeleteObjects(ctx, &s3.DeleteObjectsInput{
				Bucket: &s3bucket,
				Delete: &s3types.Delete{Objects: batch, Quiet: aws.Bool(true)},
			})
			batch = nil
			return err
		}
		err = listObjects(ctx, cli, s3bucket, "", "", func(o s3types.Object) error {
			batch = append(batch, s3types.ObjectIdentifier{Key: o.Key})
			if len(batch) >= 1000 {
				return flush()
			}
			return nil
		}, nil)
		if err != nil {
			return err
		}
		return flush()
	})
}

func init() {
	for _, cmd := range []*cobra.Command{websiteCreateCmd, websiteDeployCmd, websiteUpdateCmd} {
		cmd.Flags().String("index", "", "Index document served for a directory request (default index.html)")
		cmd.Flags().String("error", "", "Document served on a miss (e.g. 404.html)")
		cmd.Flags().Bool("spa", false, "Single-page app: serve the index document on misses (client-side routing)")
	}

	websiteUpdateCmd.Flags().String("slug", "", "Vanity host label: site moves to <slug>.<tenant-domain> (\"\" reverts)")
	firewallAttachFlags(websiteUpdateCmd, "website")
	websiteCreateCmd.Flags().String("firewall", "", "Attach this firewall as the website is created, so it is never served without it")

	websiteDeployCmd.Flags().Bool("keep-extra", false, "Carry live files that no longer exist locally into the new version (default drops them)")
	websiteDeployCmd.Flags().Bool("dryrun", false, "Print what would change without transferring")
	websiteDeployCmd.Flags().Int("keep", defaultWebsiteVersionsKept, "Number of recent versions to retain for rollback (older ones are pruned after deploy)")
	websiteDeployCmd.Flags().StringArray("cache-control", nil, cacheControlFlagHelp+
		" — overrides the defaults (fingerprinted assets immutable, HTML no-cache)")
	websiteRollbackCmd.Flags().Int("to", 0, "Specific version to roll back to (default: the previous published version)")
	deployFilters := addFilterFlags(websiteDeployCmd)
	websiteDeployCmd.PreRun = func(cmd *cobra.Command, args []string) {
		cmd.SetContext(context.WithValue(cmd.Context(), filterCtxKey, deployFilters))
	}

	websiteLogsCmd.Flags().BoolP("follow", "f", false, "Keep printing new lines as they arrive")
	websiteLogsCmd.Flags().Int("tail", 0, "Number of most recent lines to show (default 100, server-bounded)")
	websiteLogsCmd.Flags().String("since", "", "Read from this far back: a duration ago (e.g. 24h, 7d) or an RFC3339 timestamp (default: as far as the store retains). Composes with --follow")
	websiteLogsCmd.Flags().String("until", "", "Read up to this point: a duration ago (e.g. 1h, 2d) or an RFC3339 timestamp (default: now). Not valid with --follow")
	websiteLogsCmd.Flags().Bool("timestamps", false, "Prefix each line with when the request arrived, and end it with the request id")
	websiteLogsCmd.Flags().Bool("denied", false, "Read the requests the website's firewall refused, one row per client address")
	websiteLogsCmd.Flags().Bool("lines", false, "With --denied, print every refused request as a line instead of one row per address")
	websiteLogsCmd.Flags().String("status", "", "Read the requests answered with this status: a code (404) or a class (4xx)")

	websiteDeleteCmd.Flags().Bool("force", false, "Delete all site content first")
	websiteDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")

	websiteDomainCmd.AddCommand(websiteDomainAddCmd, websiteDomainListCmd, websiteDomainStatusCmd, websiteDomainRemoveCmd)
	websiteCmd.AddCommand(websiteCreateCmd, websiteDeployCmd, websiteListCmd, websiteShowCmd, websiteUpdateCmd, websiteRollbackCmd, websiteVersionsCmd, websiteLogsCmd, websiteDeleteCmd, websiteDomainCmd)
	rootCmd.AddCommand(websiteCmd)
}
