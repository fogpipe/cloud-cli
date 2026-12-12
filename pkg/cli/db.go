package cli

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/fogpipe/cloud-cli/pkg/client"
	"github.com/spf13/cobra"
)

var dbCmd = &cobra.Command{
	Use:     "db",
	Aliases: []string{"dbs", "database", "databases"},
	Short:   "Manage databases",
}

// resolveDatabaseID turns a user-supplied database reference (name or id) into a
// database id. A UUID is returned as-is (and needs no project); a plain name is
// looked up in the current project, where database names are unique.
func resolveDatabaseID(c *client.Client, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("database name or id is required")
	}
	if looksLikeUUID(ref) {
		return ref, nil
	}
	project, err := requireProject()
	if err != nil {
		return "", fmt.Errorf("resolve database %q: %w", ref, err)
	}
	dbs, err := c.ListDatabases(context.Background(), project)
	if err != nil {
		return "", err
	}
	for _, d := range dbs {
		if d.Name == ref {
			return d.ID, nil
		}
	}
	return "", notFoundf("database %q not found in project %q", ref, project)
}

var dbCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Create a new PostgreSQL database",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID, err := requireProject()
		if err != nil {
			return err
		}
		version, _ := cmd.Flags().GetString("version")
		displayName, _ := cmd.Flags().GetString("display-name")
		cpu, _ := cmd.Flags().GetString("cpu")
		memory, _ := cmd.Flags().GetString("memory")
		storage, _ := cmd.Flags().GetString("storage")
		pooler, _ := cmd.Flags().GetBool("pooler")
		extensions, _ := cmd.Flags().GetStringSlice("extension")

		outputFormat := rootCmd.Flag("output").Value.String()
		c := getClient()
		if estimating(cmd) {
			q, err := c.Quote(context.Background(), projectID, client.QuoteRequest{
				Database: &client.QuoteDatabase{CPU: cpu, Memory: memory, Storage: storage, Pooler: pooler},
			})
			if err != nil {
				return err
			}
			return printQuote(q)
		}

		var db *client.Database
		var createErr error
		action := func() {
			db, createErr = c.CreateDatabase(context.Background(), projectID, client.CreateDatabaseRequest{
				Name:        args[0],
				DisplayName: displayName,
				Engine:      "postgres",
				Version:     version,
				CPU:         cpu,
				Memory:      memory,
				Storage:     storage,
				Pooler:      pooler,
				Extensions:  extensions,
			})
		}

		if !isStructured(outputFormat) {
			withSpinner("Creating database...", action)
		} else {
			action()
		}
		if createErr != nil {
			return createErr
		}

		if isStructured(outputFormat) {
			return renderData(db)
		}

		pairs := [][]string{
			{"ID", mutedStyle.Render(db.ID)},
			{"Name", db.Name},
			{"Display Name", db.DisplayName},
			{"Engine", db.Engine},
			{"Version", db.Version},
			{"Status", renderStatus(db.Status)},
		}
		if len(db.Extensions) > 0 {
			pairs = append(pairs, []string{"Extensions", strings.Join(db.Extensions, ", ")})
		}
		if len(db.Secrets) > 0 {
			// The credential's home, one secret per value (ADR-296):
			// referencing one from an app's env hands the app this database.
			pairs = append(pairs, []string{"Secrets", ownedSecretsRow(db.Secrets)})
		}
		if addr := dbAddress(db); addr != "" {
			pairs = append(pairs, []string{"Address", addr})
		}
		fmt.Println(renderInfoBox("Database Created", pairs))
		printDatabaseNextSteps(db)
		return nil
	},
}

var dbListCmd = &cobra.Command{
	Use:     "list",
	Short:   "List all databases in the current project",
	Aliases: []string{"ls"},
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID, err := requireProject()
		if err != nil {
			return err
		}

		c := getClient()
		dbs, err := c.ListDatabases(context.Background(), projectID)
		if err != nil {
			return err
		}

		rows := make([][]string, len(dbs))
		for i, db := range dbs {
			rows[i] = []string{db.ID, db.Name, db.Engine, db.Version, renderStatus(db.Status)}
		}
		render([]string{"ID", "NAME", "ENGINE", "VERSION", "STATUS"}, rows, dbs)
		return nil
	},
}

var dbGetCmd = &cobra.Command{
	Use:   "get <name>",
	Short: "Show database details",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		id, err := resolveDatabaseID(c, args[0])
		if err != nil {
			return err
		}
		db, err := c.GetDatabase(context.Background(), id)
		if err != nil {
			return err
		}

		outputFormat := rootCmd.Flag("output").Value.String()
		if isStructured(outputFormat) {
			return renderData(db)
		}

		addr := dbAddress(db)
		if addr == "" {
			addr = mutedStyle.Render("not yet available")
		}

		fmt.Println(renderInfoBox("Database Details", dbDetailRows(db, addr)))
		fmt.Println()

		fmt.Println(mutedStyle.Render("  The password is not stored; get a live connection with: fpcloud db connect " + db.Name))
		fmt.Println(mutedStyle.Render("  Reads can go to the replica at the read address; they may be stale, so never read your own write there."))
		return nil
	},
}

// renderReplicationLag prints how far the replica trails the primary.
//
// "unknown" rather than "0s" when the platform could not ask: a replica that is
// caught up and a cluster that could not be read are different answers, and
// rendering both as zero is what makes a staleness figure worth nothing
// (fogpipe/cloud-workspace#300).
func renderReplicationLag(seconds *float64) string {
	if seconds == nil {
		return "unknown"
	}
	d := time.Duration(*seconds * float64(time.Second))
	if d < time.Millisecond {
		return "< 1ms"
	}
	return d.Round(time.Millisecond).String()
}

var dbDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete a database",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		yes, _ := cmd.Flags().GetBool("yes")
		if !yes {
			ok, err := confirm(
				fmt.Sprintf("Delete database %q?", args[0]),
				"This action cannot be undone. All data will be lost.",
				"Yes, delete")
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}

		c := getClient()
		id, err := resolveDatabaseID(c, args[0])
		if err != nil {
			return err
		}
		if _, err := c.DeleteDatabase(context.Background(), id); err != nil {
			return err
		}

		// The API accepts the delete and tears the database down behind it, as
		// it does a project: the database is already out of every list and
		// refuses writes, and a create under its name is refused, saying so,
		// until the teardown has finished.
		fmt.Println(successBox.Render(
			lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
				fmt.Sprintf(" Database %q is being deleted. Its name is free again once the teardown finishes.", args[0]),
		))
		return nil
	},
}

var dbRotatePasswordCmd = &cobra.Command{
	Use:   "rotate-password <name>",
	Short: "Issue the database a new password and roll every app onto it",
	Long: `Rotate a database's password (fogpipe/cloud-workspace#297).

A credential that cannot be rotated cannot be revoked: any copy of the
password — Terraform state, a CI log, a screenshot — is valid for the life of
the database. This issues a new one, in the order that makes it safe: the
platform writes it where Postgres reads it and waits for the role to carry
it, then rewrites the <name>-owner secret and rolls every app mounting it. An
app holding a copy of the password in its own env keeps the old one and
loses the database. The old password stops authenticating new
connections the moment the new one is live; sessions already open keep
running until they close.

Nothing prints the new password: an app has it through the mounted secret,
and ` + "`fpcloud db connect`" + ` reads a live credential whenever you need one
(ADR-281). Anything outside the platform that held the old one — a local
psql, another service — has stopped working, which is the point.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		yes, _ := cmd.Flags().GetBool("yes")
		if !yes {
			ok, err := confirm(
				fmt.Sprintf("Rotate the password of database %q?", args[0]),
				"Every app in the project is rolled onto the new password. Anything else holding the old one stops authenticating.",
				"Yes, rotate")
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}

		c := getClient()
		id, err := resolveDatabaseID(c, args[0])
		if err != nil {
			return err
		}
		db, err := c.RotateDatabasePassword(context.Background(), id)
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			return renderData(db)
		}
		fmt.Println(renderInfoBox("Password Rotated", [][]string{
			{"Database", db.Name},
			{"Secrets", orDash(ownedSecretsRow(db.Secrets))},
			{"Rolled", orDash(strings.Join(db.UsedBy, ", "))},
		}))
		printDatabaseNextSteps(db)
		return nil
	},
}

var dbBackupCmd = &cobra.Command{
	Use:   "backup",
	Short: "Manage database backups",
}

var dbBackupCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Trigger a manual backup (--external backs up to your own bucket)",
	Args:  cobra.ExactArgs(1),
	RunE:  runDBBackupCreate,
}

var dbBackupListCmd = &cobra.Command{
	Use:     "list <name>",
	Short:   "List backups for a database",
	Aliases: []string{"ls"},
	Args:    cobra.ExactArgs(1),
	RunE:    runDBBackupList,
}

var dbBackupDeleteCmd = &cobra.Command{
	Use:   "delete <name> <backup>",
	Short: "Delete a single backup (the recovery-window anchor is protected)",
	Args:  cobra.ExactArgs(2),
	RunE:  runDBBackupDelete,
}

func runDBBackupList(cmd *cobra.Command, args []string) error {
	c := getClient()
	id, err := resolveDatabaseID(c, args[0])
	if err != nil {
		return err
	}
	backups, err := c.ListBackups(context.Background(), id)
	if err != nil {
		return err
	}

	rows := make([][]string, len(backups))
	for i, b := range backups {
		rows[i] = []string{b.Name, b.Type, b.Method, renderStatus(b.Status), b.StartedAt, b.StoppedAt}
	}
	render([]string{"NAME", "TYPE", "METHOD", "STATUS", "STARTED", "STOPPED"}, rows, backups)
	return nil
}

func runDBBackupDelete(cmd *cobra.Command, args []string) error {
	c := getClient()
	id, err := resolveDatabaseID(c, args[0])
	if err != nil {
		return err
	}
	if err := c.DeleteBackup(context.Background(), id, args[1]); err != nil {
		return err
	}
	fmt.Println(renderInfoBox("Backup Deleted", [][]string{{"Backup", args[1]}}))
	return nil
}

func runDBBackupCreate(cmd *cobra.Command, args []string) error {
	c := getClient()
	id, err := resolveDatabaseID(c, args[0])
	if err != nil {
		return err
	}
	outputFormat := rootCmd.Flag("output").Value.String()

	// --external: back up directly to the configured external (BYOB) bucket via
	// a keyless pg_dump Job, rather than the default managed store.
	if external, _ := cmd.Flags().GetBool("external"); external {
		var run *client.BackupDestinationRun
		var runErr error
		action := func() { run, runErr = c.RunBackupDestination(context.Background(), id) }
		if !isStructured(outputFormat) {
			withSpinner("Starting external backup...", action)
		} else {
			action()
		}
		if runErr != nil {
			return runErr
		}
		if isStructured(outputFormat) {
			return renderData(run)
		}
		fmt.Println(renderInfoBox("External Backup Started", [][]string{
			{"Job", run.JobName},
			{"Status", renderStatus(run.Status)},
			{"Identity", run.Subject},
		}))
		return nil
	}

	var backup *client.DatabaseBackup
	var backupErr error
	action := func() {
		backup, backupErr = c.CreateBackup(context.Background(), id)
	}

	if !isStructured(outputFormat) {
		withSpinner("Starting backup...", action)
	} else {
		action()
	}
	if backupErr != nil {
		return backupErr
	}

	if isStructured(outputFormat) {
		return renderData(backup)
	}

	fmt.Println(renderInfoBox("Backup Started", [][]string{
		{"Name", backup.Name},
		{"Type", backup.Type},
		{"Status", renderStatus(backup.Status)},
	}))
	return nil
}

// dbBackupDestCmd groups the external (BYOB) backup-destination commands.
var dbBackupDestCmd = &cobra.Command{
	Use:     "destination",
	Aliases: []string{"dest"},
	Short:   "Manage a database's external (bring-your-own-bucket) backup destination",
}

var dbBackupDestSetCmd = &cobra.Command{
	Use:   "set <name>",
	Short: "Configure the external backup destination (your own S3/GCS bucket, keyless)",
	Args:  cobra.ExactArgs(1),
	RunE:  runDBBackupDestSet,
}

var dbBackupDestShowCmd = &cobra.Command{
	Use:     "show <name>",
	Aliases: []string{"get"},
	Short:   "Show the external backup destination + last run",
	Args:    cobra.ExactArgs(1),
	RunE:    runDBBackupDestShow,
}

var dbBackupDestUnsetCmd = &cobra.Command{
	Use:   "unset <name>",
	Short: "Remove the external backup destination",
	Args:  cobra.ExactArgs(1),
	RunE:  runDBBackupDestUnset,
}

func runDBBackupDestSet(cmd *cobra.Command, args []string) error {
	c := getClient()
	id, err := resolveDatabaseID(c, args[0])
	if err != nil {
		return err
	}
	dest := client.SetBackupDestinationRequest{
		Provider:        flagStr(cmd, "provider"),
		Bucket:          flagStr(cmd, "bucket"),
		Region:          flagStr(cmd, "region"),
		Prefix:          flagStr(cmd, "prefix"),
		FlatLayout:      flagBool(cmd, "flat-layout"),
		RoleARN:         flagStr(cmd, "role-arn"),
		WIFProvider:     flagStr(cmd, "wif-provider"),
		ServiceAccount:  flagStr(cmd, "service-account"),
		Endpoint:        flagStr(cmd, "endpoint"),
		AccessKeyID:     flagStr(cmd, "access-key-id"),
		SecretAccessKey: flagStr(cmd, "secret-access-key"),
		Schedule:        flagStr(cmd, "schedule"),
	}
	out, err := c.SetBackupDestination(context.Background(), id, dest)
	if err != nil {
		return err
	}
	if isStructured(rootCmd.Flag("output").Value.String()) {
		return renderData(out)
	}
	fmt.Println(renderInfoBox("Backup Destination Set", backupDestRows(out)))
	return nil
}

func runDBBackupDestShow(cmd *cobra.Command, args []string) error {
	c := getClient()
	id, err := resolveDatabaseID(c, args[0])
	if err != nil {
		return err
	}
	dest, err := c.GetBackupDestination(context.Background(), id)
	if err != nil {
		return err
	}
	if isStructured(rootCmd.Flag("output").Value.String()) {
		return renderData(dest)
	}
	fmt.Println(renderInfoBox("Backup Destination", backupDestRows(dest)))
	return nil
}

func runDBBackupDestUnset(cmd *cobra.Command, args []string) error {
	c := getClient()
	id, err := resolveDatabaseID(c, args[0])
	if err != nil {
		return err
	}
	if err := c.DeleteBackupDestination(context.Background(), id); err != nil {
		return err
	}
	fmt.Println(successBox.Render("✓ Backup destination removed."))
	return nil
}

func backupDestRows(d *client.BackupDestination) [][]string {
	rows := [][]string{
		{"Provider", d.Provider},
		{"Bucket", d.Bucket},
	}
	if d.Region != "" {
		rows = append(rows, []string{"Region", d.Region})
	}
	if d.Prefix != "" {
		rows = append(rows, []string{"Prefix", d.Prefix})
	}
	if d.FlatLayout {
		rows = append(rows, []string{"Flat Layout", "yes (no project/database nesting)"})
	}
	if d.RoleARN != "" {
		rows = append(rows, []string{"Role ARN", d.RoleARN})
	}
	if d.WIFProvider != "" {
		rows = append(rows, []string{"WIF Provider", d.WIFProvider})
		rows = append(rows, []string{"Service Account", d.ServiceAccount})
	}
	if d.Subject != "" {
		rows = append(rows, []string{"Trust Subject", d.Subject})
	}
	if d.Endpoint != "" {
		rows = append(rows, []string{"Endpoint", d.Endpoint})
	}
	if d.AccessKeyID != "" {
		rows = append(rows, []string{"Access Key ID", d.AccessKeyID})
	}
	schedule := d.Schedule
	if schedule == "" {
		schedule = "on-demand only"
	}
	rows = append(rows, []string{"Schedule", schedule})
	if d.LastRunStatus != "" {
		rows = append(rows, []string{"Last Run", d.LastRunStatus + " (" + d.LastRunAt + ")"})
	}
	// What was proved, beside what was uploaded: the platform restores the
	// latest scheduled dump into a scratch copy on its own rotation
	// (ADR-160), and this is that reading (fogpipe/cloud-workspace#775).
	rows = append(rows, []string{"Restore Proved", destinationRestoreLabel(d)})
	return rows
}

func destinationRestoreLabel(d *client.BackupDestination) string {
	r := d.Restore
	switch {
	case r == nil:
		return mutedStyle.Render("not drilled — an on-demand destination is restore-tested by hand")
	case r.LastRestoredAt != "" && r.Error == "":
		return "restored " + r.LastRestoredAt
	case r.LastRestoredAt != "":
		return lipgloss.NewStyle().Foreground(colorWarning).Render(
			"last restored " + r.LastRestoredAt + "; latest attempt " + r.LastAttemptAt + " failed: " + r.Error)
	case r.Error != "":
		return lipgloss.NewStyle().Foreground(colorDanger).Render(
			"never restored; latest attempt " + r.LastAttemptAt + " failed: " + r.Error)
	default:
		return mutedStyle.Render("enrolled, not yet drilled")
	}
}

var dbBackupConfigCmd = &cobra.Command{
	Use:   "config",
	Short: "Manage backup configuration",
}

var dbBackupConfigShowCmd = &cobra.Command{
	Use:     "show <name>",
	Aliases: []string{"get"},
	Short:   "Show backup configuration",
	Args:    cobra.ExactArgs(1),
	RunE:    runDBBackupConfigShow,
}

var dbBackupConfigSetCmd = &cobra.Command{
	Use:   "set <name>",
	Short: "Change the backup schedule or retention",
	Long: `Change a database's backup configuration. A flag you leave out keeps its
value, so setting the retention never touches the schedule. Setting a schedule
turns scheduled backups on; an empty value restores the platform's default for
that flag. "fpcloud db backup config show" prints what is set.`,
	Example: `  fpcloud db backup config set mydb --schedule "0 3 * * 0"
  fpcloud db backup config set mydb --retention 14d
  fpcloud db backup config set mydb --disable`,
	Args: cobra.ExactArgs(1),
	RunE: runDBBackupConfigSet,
}

func runDBBackupConfigShow(cmd *cobra.Command, args []string) error {
	c := getClient()
	id, err := resolveDatabaseID(c, args[0])
	if err != nil {
		return err
	}
	config, err := c.GetBackupConfig(context.Background(), id)
	if err != nil {
		return err
	}

	outputFormat := rootCmd.Flag("output").Value.String()
	if isStructured(outputFormat) {
		return renderData(config)
	}

	enabledStr := mutedStyle.Render("disabled")
	if config.Enabled {
		enabledStr = lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("enabled")
	}

	schedule := config.Schedule
	if schedule == "" {
		schedule = mutedStyle.Render("not set")
	}

	recoverability := config.FirstRecoverabilityPoint
	if recoverability == "" {
		recoverability = mutedStyle.Render("unknown")
	}

	// Both ends of the window, never just the floor. "Recoverable from
	// 2026-08-10" beside "producing backups" reads as a continuous window, and
	// during #891 it stayed correct and unchanged while the ceiling was frozen
	// 32 hours in the past. The end that moves is the end worth showing.
	window := recoverability
	switch {
	case config.RecoverableTo == "":
	case config.Archiving:
		window = recoverability + "  →  now"
	default:
		window = recoverability + "  →  " +
			lipgloss.NewStyle().Bold(true).Foreground(colorDanger).Render(config.RecoverableTo)
	}

	rows := [][]string{
		{"Enabled", enabledStr},
		{"Schedule", schedule},
		{"Retention", config.Retention},
		{"Recoverable", window},
	}
	// The server's verdict, not a count re-derived here. A client that decides
	// health from an empty list calls an old server, a dropped field and a
	// working database all healthy (#896).
	health := lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("producing backups")
	if !config.Healthy {
		health = lipgloss.NewStyle().Bold(true).Foreground(colorDanger).Render(fmt.Sprintf("%d problem(s)", len(config.Problems)))
	}
	rows = append(rows, []string{"Health", health})
	fmt.Println(renderInfoBox("Backup Configuration", rows))

	for _, p := range config.Problems {
		line := fmt.Sprintf("%s: %s", p.Reason, p.Detail)
		if p.Since != "" {
			line += " (since " + p.Since + ")"
		}
		fmt.Println(lipgloss.NewStyle().Bold(true).Foreground(colorDanger).Render("  ! ") + line)
	}
	return nil
}

func runDBBackupConfigSet(cmd *cobra.Command, args []string) error {
	config, err := backupConfigChange(cmd)
	if err != nil {
		return err
	}
	c := getClient()
	id, err := resolveDatabaseID(c, args[0])
	if err != nil {
		return err
	}
	if err := c.UpdateBackupConfig(context.Background(), id, config); err != nil {
		return err
	}

	fmt.Println(successBox.Render(
		lipgloss.NewStyle().Bold(true).Foreground(colorSuccess).Render("✓") +
			" Backup configuration updated.",
	))
	return nil
}

// backupConfigChange turns the flags that were passed into the change to send:
// a flag left out is nil on the wire and keeps its value, which is what makes
// `--retention 14d` leave a weekly schedule weekly. The platform's defaults
// live on the platform, so no flag carries one here.
func backupConfigChange(cmd *cobra.Command) (client.UpdateBackupConfigRequest, error) {
	var config client.UpdateBackupConfigRequest
	flags := cmd.Flags()
	if flags.Changed("schedule") {
		schedule, _ := flags.GetString("schedule")
		config.Schedule = &schedule
	}
	if flags.Changed("retention") {
		retention, _ := flags.GetString("retention")
		config.Retention = &retention
	}
	if flags.Changed("disable") {
		disabled, _ := flags.GetBool("disable")
		if disabled && config.Schedule != nil {
			return config, fmt.Errorf("--disable turns scheduled backups off; drop it or drop --schedule")
		}
		enabled := !disabled
		config.Enabled = &enabled
	}
	if config.Enabled == nil && config.Schedule == nil && config.Retention == nil {
		return config, fmt.Errorf("nothing to change: set at least one of --schedule --retention --disable")
	}
	return config, nil
}

func validateRestoreFlags(external bool, target, pit string) error {
	if !external {
		if target == "" {
			return fmt.Errorf("--target is required")
		}
		return nil
	}
	if target != "" {
		return fmt.Errorf("--external overwrites this database in place; it cannot restore into --target %q. Drop --external to restore into a new database from the platform's own backups", target)
	}
	if pit != "" {
		return fmt.Errorf("--external restores one dump from your bucket; it cannot restore to a point in time. Drop --external for point-in-time recovery, or name the dump with --from")
	}
	return nil
}

var dbRestoreCmd = &cobra.Command{
	Use:   "restore <name>",
	Short: "Restore a database from backup",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		target, _ := cmd.Flags().GetString("target")
		pit, _ := cmd.Flags().GetString("point-in-time")
		external, _ := cmd.Flags().GetBool("external")
		if err := validateRestoreFlags(external, target, pit); err != nil {
			return err
		}

		c := getClient()
		id, err := resolveDatabaseID(c, args[0])
		if err != nil {
			return err
		}
		outputFormat := rootCmd.Flag("output").Value.String()

		// --external: restore in place from a dump in the configured external
		// (BYOB) bucket (keyless pg_restore Job). --from names the dump (default:
		// the latest backup).
		if external {
			object, _ := cmd.Flags().GetString("from")
			yes, _ := cmd.Flags().GetBool("yes")
			if !yes {
				ok, err := confirm(
					fmt.Sprintf("Overwrite database %q from the external bucket?", args[0]),
					"The dump is restored over this database. Everything it holds now is replaced and cannot be recovered.",
					"Yes, overwrite")
				if err != nil {
					return err
				}
				if !ok {
					return nil
				}
			}
			var run *client.BackupDestinationRun
			var runErr error
			action := func() { run, runErr = c.RestoreBackupDestination(context.Background(), id, object) }
			if !isStructured(outputFormat) {
				withSpinner("Starting external restore...", action)
			} else {
				action()
			}
			if runErr != nil {
				return runErr
			}
			if isStructured(outputFormat) {
				return renderData(run)
			}
			fmt.Println(renderInfoBox("External Restore Started", [][]string{
				{"Job", run.JobName},
				{"Status", renderStatus(run.Status)},
				{"Identity", run.Subject},
			}))
			return nil
		}

		var restored *client.Database
		var restoreErr error
		action := func() {
			restored, restoreErr = c.RestoreDatabase(context.Background(), id, client.RestoreRequest{
				PointInTime: pit,
				TargetName:  target,
			})
		}

		if !isStructured(outputFormat) {
			withSpinner("Restoring database...", action)
		} else {
			action()
		}
		if restoreErr != nil {
			return restoreErr
		}

		if isStructured(outputFormat) {
			return renderData(restored)
		}

		fmt.Println(renderInfoBox("Database Restored", [][]string{
			{"ID", mutedStyle.Render(restored.ID)},
			{"Name", restored.Name},
			{"Status", renderStatus(restored.Status)},
			{"Secrets", orDash(ownedSecretsRow(restored.Secrets))},
		}))
		printDatabaseNextSteps(restored)
		return nil
	},
}

var dbUpdateCmd = &cobra.Command{
	Use:   "update <name>",
	Short: "Update a running database (cpu, memory, storage, version, pooler)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		id, err := resolveDatabaseID(c, args[0])
		if err != nil {
			return err
		}
		existing, err := c.GetDatabase(context.Background(), id)
		if err != nil {
			return err
		}

		req := client.UpdateDatabaseRequest{}
		req.DisplayName, _ = cmd.Flags().GetString("display-name")
		req.CPU, _ = cmd.Flags().GetString("cpu")
		req.Memory, _ = cmd.Flags().GetString("memory")
		req.Storage, _ = cmd.Flags().GetString("storage")
		req.Version, _ = cmd.Flags().GetString("postgres-version")
		if cmd.Flags().Changed("pooler") {
			p, _ := cmd.Flags().GetBool("pooler")
			req.Pooler = &p
		}
		// The whole set is replaced, so `--extension ""` uninstalls everything
		// the platform installed rather than being read as "no opinion".
		if cmd.Flags().Changed("extension") {
			e, _ := cmd.Flags().GetStringSlice("extension")
			e = slices.DeleteFunc(e, func(name string) bool { return name == "" })
			req.Extensions = &e
		}
		if req.DisplayName == "" && req.CPU == "" && req.Memory == "" && req.Storage == "" && req.Version == "" &&
			req.Pooler == nil && req.Extensions == nil {
			return fmt.Errorf("nothing to update: set at least one of --display-name --cpu --memory --storage --postgres-version --pooler --extension")
		}
		if estimating(cmd) {
			// What the database would run under after the change: the
			// request's fields over the ones it keeps.
			want := client.QuoteDatabase{
				CPU:     firstNonEmpty(req.CPU, existing.CPU),
				Memory:  firstNonEmpty(req.Memory, existing.Memory),
				Storage: firstNonEmpty(req.Storage, existing.Storage),
				Pooler:  existing.Pooler,
			}
			if req.Pooler != nil {
				want.Pooler = *req.Pooler
			}
			q, err := c.Quote(context.Background(), existing.ProjectID, client.QuoteRequest{Database: &want})
			if err != nil {
				return err
			}
			return printQuote(q)
		}
		// Removing one uninstalls it, and `drop extension` takes what it created
		// along — for pg_statecharts, the state machines in its own schema. That
		// is data loss from an update flag, so it is confirmed like a delete
		// (fogpipe/cloud-workspace#295); the platform refuses the removal outright
		// when anything the tenant made still depends on it.
		if dropped := removedExtensions(existing.Extensions, req); len(dropped) > 0 {
			yes, _ := cmd.Flags().GetBool("yes")
			if !yes {
				ok, err := confirm(
					fmt.Sprintf("Uninstall %s from %q?", strings.Join(dropped, ", "), args[0]),
					"The extension is dropped from the database, and everything it created — its schema, types and tables — goes with it. This cannot be undone.",
					"Yes, uninstall")
				if err != nil {
					return err
				}
				if !ok {
					return nil
				}
			}
		}

		db, err := c.UpdateDatabase(context.Background(), existing.ID, req)
		if err != nil {
			return err
		}

		if isStructured(rootCmd.Flag("output").Value.String()) {
			return renderData(db)
		}
		fmt.Println(renderInfoBox("Database Updated", [][]string{
			{"ID", mutedStyle.Render(db.ID)},
			{"Name", db.Name},
			{"Display Name", db.DisplayName},
			{"Engine", db.Engine},
			{"Version", db.Version},
			{"Extensions", strings.Join(db.Extensions, ", ")},
			{"Status", renderStatus(db.Status)},
		}))
		fmt.Println(mutedStyle.Render("CNPG is reconciling the change; instance/version/extension changes roll the pods."))
		return nil
	},
}

func addBackupExternalFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("external", false, "Back up to the configured external (BYOB) bucket instead of the managed store")
}

func addBackupConfigSetFlags(cmd *cobra.Command) {
	cmd.Flags().String("schedule", "", "5-field cron schedule for automated backups (minute hour day-of-month month day-of-week), in UTC; setting one turns scheduled backups on")
	cmd.Flags().String("retention", "", "How far back a restore can reach, a count and a unit (30d, 4w, 6m)")
	cmd.Flags().Bool("disable", false, "Turn scheduled backups off; existing backups stay until retention ages them out")
}

func addBackupDestSetFlags(cmd *cobra.Command) {
	cmd.Flags().String("provider", "aws", "Backup provider: aws | gcp | s3 (generic S3-compatible: R2, B2, Hetzner, Garage)")
	cmd.Flags().String("bucket", "", "Destination bucket name (required)")
	cmd.Flags().String("region", "", "Bucket region (aws; s3 optional, e.g. 'auto' for R2)")
	cmd.Flags().String("prefix", "", "Optional key prefix within the bucket")
	cmd.Flags().Bool("flat-layout", false, "Skip the <project>/<database> nesting fpcloud adds after prefix (bucket root when prefix is also empty)")
	cmd.Flags().String("role-arn", "", "AWS IAM role ARN assumed via web identity (aws)")
	cmd.Flags().String("wif-provider", "", "GCP workload-identity provider resource (gcp)")
	cmd.Flags().String("service-account", "", "GCP target service-account email (gcp)")
	cmd.Flags().String("endpoint", "", "S3 endpoint URL, e.g. https://<acct>.r2.cloudflarestorage.com (s3)")
	cmd.Flags().String("access-key-id", "", "S3 static access key id (s3)")
	cmd.Flags().String("secret-access-key", "", "S3 static secret access key; write-only, omit on update to keep (s3)")
	cmd.Flags().String("schedule", "", "Cron schedule for automatic backups; empty = on-demand only")
}

func init() {
	// Empty, not a pinned major: the platform's current default is the server's
	// to state, and a default baked in here silently overrode it — a CLI still
	// sending 17 kept every new database off the version extensions need.
	dbCreateCmd.Flags().String("version", "", "Database major version; empty = the platform's current default")
	estimateFlag(dbCreateCmd)
	dbCreateCmd.Flags().String("display-name", "", "Cosmetic label (defaults to the name)")
	dbCreateCmd.Flags().String("cpu", "", "CPU request/limit per instance (e.g. 500m); default 250m")
	dbCreateCmd.Flags().String("memory", "", "Memory request/limit per instance (e.g. 2Gi); default 512Mi")
	dbCreateCmd.Flags().String("storage", "", "Persistent storage size (e.g. 20Gi); default 10Gi")
	dbCreateCmd.Flags().Bool("pooler", false, "Enable a PgBouncer connection pooler, reached at an address of its own (db get shows it as Pool address)")
	dbCreateCmd.Flags().StringSlice("extension", nil, "Curated Postgres extension to install, repeatable; name or name:schema (needs Postgres 18+)")

	dbUpdateCmd.Flags().String("display-name", "", "New cosmetic label")
	estimateFlag(dbUpdateCmd)
	dbUpdateCmd.Flags().String("cpu", "", "New CPU request/limit per instance (e.g. 500m)")
	dbUpdateCmd.Flags().String("memory", "", "New memory request/limit per instance (e.g. 1Gi)")
	dbUpdateCmd.Flags().String("storage", "", "New storage size (grow only, e.g. 20Gi)")
	dbUpdateCmd.Flags().String("postgres-version", "", "New Postgres major version (forward only)")
	dbUpdateCmd.Flags().Bool("pooler", false, "Enable/disable the PgBouncer pooler")
	dbUpdateCmd.Flags().StringSlice("extension", nil, "Replace the installed extensions, repeatable; name or name:schema (empty uninstalls them)")
	dbUpdateCmd.Flags().BoolP("yes", "y", false, "Skip the confirmation prompt when --extension uninstalls one")

	dbDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")

	dbRestoreCmd.Flags().String("target", "", "Name for the restored database (not valid with --external)")
	dbRestoreCmd.Flags().String("point-in-time", "", "Point-in-time to restore to (RFC3339; not valid with --external)")
	dbRestoreCmd.Flags().Bool("external", false, "Overwrite this database from the external (BYOB) bucket — its current data is replaced")
	dbRestoreCmd.Flags().String("from", "", "External backup object to restore (default: latest)")
	dbRestoreCmd.Flags().BoolP("yes", "y", false, "Skip the confirmation prompt on --external")

	addBackupExternalFlag(dbBackupCreateCmd)
	addBackupConfigSetFlags(dbBackupConfigSetCmd)
	addBackupDestSetFlags(dbBackupDestSetCmd)

	dbBackupConfigCmd.AddCommand(dbBackupConfigShowCmd, dbBackupConfigSetCmd)
	dbBackupDestCmd.AddCommand(dbBackupDestSetCmd, dbBackupDestShowCmd, dbBackupDestUnsetCmd)
	dbBackupCmd.AddCommand(dbBackupCreateCmd, dbBackupListCmd, dbBackupDeleteCmd,
		dbBackupConfigCmd, dbBackupDestCmd)

	dbRotatePasswordCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
	dbCmd.AddCommand(dbCreateCmd, dbListCmd, dbGetCmd, dbUpdateCmd, dbDeleteCmd,
		dbRotatePasswordCmd, dbBackupCmd, dbRestoreCmd)
	rootCmd.AddCommand(dbCmd)
}

// flagStr returns a string flag's value (empty when unset).
func flagStr(cmd *cobra.Command, name string) string {
	v, _ := cmd.Flags().GetString(name)
	return v
}

// flagBool returns a bool flag's value (false when unset).
func flagBool(cmd *cobra.Command, name string) bool {
	v, _ := cmd.Flags().GetBool(name)
	return v
}

// dbAddress renders a database's cluster-internal address. It is not reachable
// from a workstation — `db connect` tunnels to it — but naming it is how an
// operator or an in-cluster consumer wires anything up by hand.
// printDatabaseNextSteps follows the box of a create, restore or rotate with
// the two things a person can do with a database, since the box carries no
// credential (ADR-281): hand it to an app by mounting the owner secret, or
// connect to it through the tunnel, which mints a credential for the caller.
func printDatabaseNextSteps(db *client.Database) {
	fmt.Println()
	if url := db.Secrets["url"]; url != "" {
		fmt.Println(mutedStyle.Render("  Hand it to an app:  fpcloud app env set <app> DATABASE_URL --from-secret " + url))
	}
	fmt.Println(mutedStyle.Render("  Connect yourself:   fpcloud db connect " + db.Name))
}

func dbAddress(db *client.Database) string {
	if db.Host == "" {
		return ""
	}
	if db.Port == 0 {
		return db.Host
	}
	return fmt.Sprintf("%s:%d", db.Host, db.Port)
}

// dbReadAddress renders the replica endpoint's address, on the same port as the
// primary. Empty when the cluster could not be read, which orDash renders as a
// dash rather than as an address that does not exist.
func dbReadAddress(db *client.Database) string {
	if db.ReadHost == "" {
		return ""
	}
	if db.Port == 0 {
		return db.ReadHost
	}
	return fmt.Sprintf("%s:%d", db.ReadHost, db.Port)
}

// dbPoolAddress renders the pooler's address, on the same port as the primary.
// Empty while the pooler is off.
func dbPoolAddress(db *client.Database) string {
	if db.PoolHost == "" {
		return ""
	}
	if db.Port == 0 {
		return db.PoolHost
	}
	return fmt.Sprintf("%s:%d", db.PoolHost, db.Port)
}

// orDash renders an empty value as a muted dash.
// instanceCount renders an instance count the way orDash renders a string: a
// database whose cluster could not be read reports nothing rather than "0",
// which would read as a database that is scaled to zero.
func instanceCount(n int64) string {
	if n == 0 {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

func orDash(v string) string {
	if v == "" {
		return mutedStyle.Render("—")
	}
	return v
}

// removedExtensions is what an update would uninstall: every extension the
// database has that the new set no longer names. A request with no opinion
// about extensions removes none.
func removedExtensions(installed []string, req client.UpdateDatabaseRequest) []string {
	if req.Extensions == nil {
		return nil
	}
	keep := map[string]bool{}
	for _, name := range *req.Extensions {
		keep[name] = true
	}
	var dropped []string
	for _, name := range installed {
		if !keep[name] {
			dropped = append(dropped, name)
		}
	}
	return dropped
}

// dbDetailRows is what `db get` prints about a database. A problem is listed
// straight under the status it explains: `degraded` alone says something is
// wrong and not what, and the reason is on the same read.
func dbDetailRows(db *client.Database, addr string) [][]string {
	rows := [][]string{
		{"ID", mutedStyle.Render(db.ID)},
		{"Name", db.Name},
		{"Display Name", db.DisplayName},
		{"Engine", db.Engine},
		{"Version", db.Version},
		{"Extensions", orDash(strings.Join(db.Extensions, ", "))},
		{"Status", renderStatus(db.Status)},
	}
	for _, note := range problemNotes(db.Problems) {
		rows = append(rows, []string{"Problem", note})
	}
	rows = append(rows, [][]string{
		{"CPU", orDash(db.CPU)},
		{"Memory", orDash(db.Memory)},
		{"Storage", orDash(db.Storage)},
		{"Instances", orDash(instanceCount(db.Instances))},
		{"Address", addr},
		{"Read address", orDash(dbReadAddress(db))},
	}...)
	// Only while the pooler is on: a dash here would read as an address that
	// could not be found, where there is none to find.
	if pool := dbPoolAddress(db); pool != "" {
		rows = append(rows, []string{"Pool address", pool})
	}
	return append(rows, [][]string{
		{"Replica lag", renderReplicationLag(db.ReplicationLagSeconds)},
		{"Secrets", orDash(ownedSecretsRow(db.Secrets))},
		{"Used by", orDash(strings.Join(db.UsedBy, ", "))},
		{"Access", accessRows(db.Access)},
	}...)
}
