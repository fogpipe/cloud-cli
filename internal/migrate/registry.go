package migrate

var Registry = []Migration{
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
}
