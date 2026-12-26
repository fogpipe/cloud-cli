package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fogpipe/cloud-cli/pkg/client"
)

var instanceDatabaseCmd = &cobra.Command{
	Use:     "database",
	Aliases: []string{"databases", "db"},
	Short:   "Manage the databases a Postgres instance holds",
	Long: `A Postgres instance holds one to ten databases. Each has an owner role named
after it and a credential of its own, kept as project secrets an app
references, and only its owner can connect to it.

Create and delete databases here, never with CREATE DATABASE in SQL: the
platform backs up, mirrors and drills the databases it knows about.`,
}

var instanceDatabaseCreateCmd = &cobra.Command{
	Use:   "create <postgres> <name>",
	Short: "Create a database in a Postgres instance, with its own owner and credential",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		id, err := resolveInstanceID(c, args[0])
		if err != nil {
			return err
		}
		d, err := c.CreatePostgresDatabase(context.Background(), id, client.CreatePostgresDatabaseRequest{Name: args[1]})
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			return renderData(d)
		}
		fmt.Println(renderInfoBox("Database Created", instanceDatabaseRows(args[0], d)))
		fmt.Println()
		fmt.Println(mutedStyle.Render("  Connect to it with: fpcloud postgres connect " + args[0] + " --database " + d.Name))
		return nil
	},
}

var instanceDatabaseListCmd = &cobra.Command{
	Use:     "list <postgres>",
	Aliases: []string{"ls"},
	Short:   "List the databases a Postgres instance holds",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		id, err := resolveInstanceID(c, args[0])
		if err != nil {
			return err
		}
		held, err := c.ListPostgresDatabases(context.Background(), id)
		if err != nil {
			return err
		}
		rows := make([][]string, len(held))
		for i, d := range held {
			rows[i] = []string{d.Name, d.Owner, d.Status, orDash(strings.Join(d.UsedBy, ", "))}
		}
		render([]string{"NAME", "OWNER", "STATUS", "USED BY"}, rows, held)
		return nil
	},
}

var instanceDatabaseGetCmd = &cobra.Command{
	Use:   "get <postgres> <name>",
	Short: "Show one database, its secrets and the apps that reference them",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		id, err := resolveInstanceID(c, args[0])
		if err != nil {
			return err
		}
		d, err := c.GetPostgresDatabase(context.Background(), id, args[1])
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			return renderData(d)
		}
		fmt.Println(renderInfoBox("Database "+d.Name, instanceDatabaseRows(args[0], d)))
		return nil
	},
}

var instanceDatabaseDeleteCmd = &cobra.Command{
	Use:     "delete <postgres> <name>",
	Aliases: []string{"rm"},
	Short:   "Delete a database, its owner role and its credential",
	Args:    cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if yes, _ := cmd.Flags().GetBool("yes"); !yes {
			ok, err := confirm("Delete database "+args[1]+" in "+args[0]+"?",
				"Its data, its owner role and its secrets go. Off-site mirror dumps already written are kept.",
				"Delete it")
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}
		c := getClient()
		id, err := resolveInstanceID(c, args[0])
		if err != nil {
			return err
		}
		d, err := c.DeletePostgresDatabase(context.Background(), id, args[1])
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			return renderData(d)
		}
		fmt.Println("Database " + args[1] + " is being deleted.")
		return nil
	},
}

func instanceDatabaseRows(instance string, d *client.PostgresDatabase) [][]string {
	return [][]string{
		{"Postgres", instance},
		{"Name", d.Name},
		{"Owner", d.Owner},
		{"Status", d.Status},
		{"Secrets", orDash(ownedSecretsRow(d.Secrets))},
		{"Used by", orDash(strings.Join(d.UsedBy, ", "))},
	}
}

func init() {
	instanceDatabaseDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
	instanceDatabaseCmd.AddCommand(instanceDatabaseCreateCmd, instanceDatabaseListCmd, instanceDatabaseGetCmd, instanceDatabaseDeleteCmd)
	dbCmd.AddCommand(instanceDatabaseCmd)
}
