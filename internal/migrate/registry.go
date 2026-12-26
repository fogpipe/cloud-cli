package migrate

var databaseCommands = []string{"db", "dbs", "database", "databases"}

func under(groups []string, sub string) [][]string {
	out := make([][]string, len(groups))
	for i, g := range groups {
		out[i] = []string{g, sub}
	}
	return out
}

var Registry = []Migration{
	{
		Release: "v0.316.0",
		Summary: "a database no longer reports how many Postgres processes run it",
		Removed: []AttributeRemoval{
			{Kind: ResourceKind, Type: "fpcloud_database", Name: "instances", Note: "every managed Postgres runs as a primary and a standby; drop the reference"},
			{Kind: DataKind, Type: "fpcloud_database", Name: "instances", Note: "every managed Postgres runs as a primary and a standby; drop the reference"},
			{Kind: DataKind, Type: "fpcloud_template", Name: "database_instances", Note: "every managed Postgres runs as a primary and a standby; drop the reference"},
		},
	},
	{
		Release: "v0.319.0",
		Summary: "a tenant creates their own extensions",
		Removed: []AttributeRemoval{
			{Kind: ResourceKind, Type: "fpcloud_database", Name: "extensions", Note: "run `create extension` in the database instead; every allowed extension is installable by its owner"},
			{Kind: DataKind, Type: "fpcloud_template", Name: "database_extensions", Note: "run `create extension` in the database instead; every allowed extension is installable by its owner"},
		},
		Flags: []FlagRemoval{
			{Commands: append(under(databaseCommands, "create"), under(databaseCommands, "update")...), Flags: []string{"--extension"}, Note: "run `create extension` in the database instead"},
			{Commands: under(databaseCommands, "update"), Flags: []string{"--yes", "-y"}, Note: "an update no longer asks, so drop the flag"},
		},
	},
	{
		Release: "v0.321.0",
		Summary: "a managed postgres is an instance",
		Resources: []TypeRename{
			{From: "fpcloud_database", To: "fpcloud_instance"},
			{From: "fpcloud_database_backup_destination", To: "fpcloud_instance_backup_destination"},
		},
		DataSources: []TypeRename{
			{From: "fpcloud_database", To: "fpcloud_instance"},
		},
		Attributes: []AttributeRename{
			{Kind: ResourceKind, Type: "fpcloud_database_backup_destination", From: "database_id", To: "instance_id"},
			{Kind: ResourceKind, Type: "fpcloud_database_subscription", From: "database_id", To: "instance_id"},
			{Kind: DataKind, Type: "fpcloud_template", From: "database_cpu", To: "instance_cpu"},
			{Kind: DataKind, Type: "fpcloud_template", From: "database_engine", To: "instance_engine"},
			{Kind: DataKind, Type: "fpcloud_template", From: "database_memory", To: "instance_memory"},
			{Kind: DataKind, Type: "fpcloud_template", From: "database_storage", To: "instance_storage"},
			{Kind: DataKind, Type: "fpcloud_template", From: "database_version", To: "instance_version"},
		},
		Values: []ValueRename{
			{Type: "fpcloud_iam_binding", Attribute: "role", From: "database.user", To: "instance.user"},
			{Type: "fpcloud_iam_binding", Attribute: "resource", From: "database/", To: "instance/", Prefix: true},
		},
		Commands: []CommandRename{
			{From: []string{"db"}, To: []string{"instance"}},
			{From: []string{"dbs"}, To: []string{"instance"}},
			{From: []string{"database"}, To: []string{"instance"}},
			{From: []string{"databases"}, To: []string{"instance"}},
		},
	},
	{
		Release: "v0.326.0",
		Summary: "a managed postgres is named postgres",
		Resources: []TypeRename{
			{From: "fpcloud_instance", To: "fpcloud_postgres"},
			{From: "fpcloud_instance_backup_destination", To: "fpcloud_postgres_backup_destination"},
			{From: "fpcloud_instance_database", To: "fpcloud_postgres_database"},
		},
		DataSources: []TypeRename{
			{From: "fpcloud_instance", To: "fpcloud_postgres"},
		},
		Attributes: []AttributeRename{
			{Kind: ResourceKind, Type: "fpcloud_instance_backup_destination", From: "instance_id", To: "postgres_id"},
			{Kind: ResourceKind, Type: "fpcloud_instance_database", From: "instance_id", To: "postgres_id"},
			{Kind: ResourceKind, Type: "fpcloud_database_subscription", From: "instance_id", To: "postgres_id"},
			{Kind: DataKind, Type: "fpcloud_template", From: "instance_cpu", To: "postgres_cpu"},
			{Kind: DataKind, Type: "fpcloud_template", From: "instance_engine", To: "postgres_engine"},
			{Kind: DataKind, Type: "fpcloud_template", From: "instance_memory", To: "postgres_memory"},
			{Kind: DataKind, Type: "fpcloud_template", From: "instance_storage", To: "postgres_storage"},
			{Kind: DataKind, Type: "fpcloud_template", From: "instance_version", To: "postgres_version"},
		},
		Values: []ValueRename{
			{Type: "fpcloud_iam_binding", Attribute: "role", From: "instance.user", To: "postgres.user"},
			{Type: "fpcloud_iam_binding", Attribute: "resource", From: "instance/", To: "postgres/", Prefix: true},
		},
		Commands: []CommandRename{
			{From: []string{"instance"}, To: []string{"postgres"}},
			{From: []string{"instances"}, To: []string{"postgres"}},
		},
	},
}
