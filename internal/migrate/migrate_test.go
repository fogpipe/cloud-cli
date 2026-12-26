package migrate

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/semver"
)

const oldMain = `terraform {
  required_providers {
    fpcloud = {
      source  = "fogpipe/fpcloud"
      version = "= 0.314.1"
    }
  }
}

resource "fpcloud_project" "shop" {
  name = "shop"
}

resource "fpcloud_database" "main" {
  project = fpcloud_project.shop.id
  name    = "main"
  engine  = "postgres"
}

resource "fpcloud_database_backup_destination" "main" {
  database_id = fpcloud_database.main.id
  bucket      = "dumps"
}

resource "fpcloud_database_subscription" "legacy" {
  database_id = fpcloud_database.main.id
  name        = "legacy"
}

data "fpcloud_database" "other" {
  id = "6f1c"
}

data "fpcloud_template" "gitea" {
  name = "gitea"
}

resource "fpcloud_app" "web" {
  project = fpcloud_project.shop.id
  name    = "web"
  cpu     = data.fpcloud_template.gitea.database_cpu
  secret_env = {
    DATABASE_URL = { secret = "${fpcloud_database.main.name}-owner" }
  }
  depends_on = [fpcloud_database_backup_destination.main]
}

resource "fpcloud_iam_binding" "dba" {
  project  = fpcloud_project.shop.id
  member   = "user:dba@example.com"
  role     = "database.user"
  resource = "database/${fpcloud_database.main.id}"
}

output "host" {
  value = data.fpcloud_database.other.host
}

output "destination" {
  value = fpcloud_database_backup_destination.main.database_id
}
`

const newMain = `terraform {
  required_providers {
    fpcloud = {
      source  = "fogpipe/fpcloud"
      version = "= 0.326.0"
    }
  }
}

resource "fpcloud_project" "shop" {
  name = "shop"
}

resource "fpcloud_postgres" "main" {
  project = fpcloud_project.shop.id
  name    = "main"
  engine  = "postgres"
}

resource "fpcloud_postgres_backup_destination" "main" {
  postgres_id = fpcloud_postgres.main.id
  bucket      = "dumps"
}

resource "fpcloud_database_subscription" "legacy" {
  postgres_id = fpcloud_postgres.main.id
  name        = "legacy"
}

data "fpcloud_postgres" "other" {
  id = "6f1c"
}

data "fpcloud_template" "gitea" {
  name = "gitea"
}

resource "fpcloud_app" "web" {
  project = fpcloud_project.shop.id
  name    = "web"
  cpu     = data.fpcloud_template.gitea.postgres_cpu
  secret_env = {
    DATABASE_URL = { secret = "${fpcloud_postgres.main.name}-owner" }
  }
  depends_on = [fpcloud_postgres_backup_destination.main]
}

resource "fpcloud_iam_binding" "dba" {
  project  = fpcloud_project.shop.id
  member   = "user:dba@example.com"
  role     = "postgres.user"
  resource = "postgres/${fpcloud_postgres.main.id}"
}

output "host" {
  value = data.fpcloud_postgres.other.host
}

output "destination" {
  value = fpcloud_postgres_backup_destination.main.postgres_id
}

moved {
  from = fpcloud_database.main
  to   = fpcloud_instance.main
}

moved {
  from = fpcloud_database_backup_destination.main
  to   = fpcloud_instance_backup_destination.main
}

moved {
  from = fpcloud_instance.main
  to   = fpcloud_postgres.main
}

moved {
  from = fpcloud_instance_backup_destination.main
  to   = fpcloud_postgres_backup_destination.main
}
`

const instanceMain = `terraform {
  required_providers {
    fpcloud = {
      source  = "fogpipe/fpcloud"
      version = "= 0.324.0"
    }
  }
}

resource "fpcloud_instance" "main" {
  project = "shop"
  name    = "main-db"
}

resource "fpcloud_instance_database" "reports" {
  instance_id = fpcloud_instance.main.id
  name        = "reports"
}

data "fpcloud_template" "gitea" {
  name = "gitea"
}

output "cpu" {
  value = data.fpcloud_template.gitea.instance_cpu
}

moved {
  from = fpcloud_database.main
  to   = fpcloud_instance.main
}
`

const postgresMain = `terraform {
  required_providers {
    fpcloud = {
      source  = "fogpipe/fpcloud"
      version = "= 0.326.0"
    }
  }
}

resource "fpcloud_postgres" "main" {
  project = "shop"
  name    = "main-db"
}

resource "fpcloud_postgres_database" "reports" {
  postgres_id = fpcloud_postgres.main.id
  name        = "reports"
}

data "fpcloud_template" "gitea" {
  name = "gitea"
}

output "cpu" {
  value = data.fpcloud_template.gitea.postgres_cpu
}

moved {
  from = fpcloud_database.main
  to   = fpcloud_instance.main
}

moved {
  from = fpcloud_instance.main
  to   = fpcloud_postgres.main
}

moved {
  from = fpcloud_instance_database.reports
  to   = fpcloud_postgres_database.reports
}
`

const oldLock = `provider "registry.opentofu.org/fogpipe/fpcloud" {
  version     = "0.314.1"
  constraints = "0.314.1"
  hashes = [
    "h1:abc=",
  ]
}
`

func project(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}
	return dir
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestAProjectOnTheOldProviderIsCarriedAcrossBothRenames(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": oldMain, ".terraform.lock.hcl": oldLock})

	res, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)
	assert.Equal(t, "0.314.1", res.Stance)
	assert.Equal(t, lockFile, res.StanceSource)
	var applied []string
	for _, m := range res.Applied {
		applied = append(applied, m.Release)
	}
	assert.Equal(t, []string{"v0.316.0", "v0.319.0", "v0.321.0", "v0.326.0"}, applied)
	assert.True(t, res.Bumped)
	require.Len(t, res.Changes, 1)
	assert.Equal(t, newMain, read(t, filepath.Join(dir, "main.tf")))
	assert.Equal(t, oldLock, read(t, filepath.Join(dir, ".terraform.lock.hcl")), "the lock file is left to tofu init")
}

func TestASecondRunChangesNothing(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": oldMain, ".terraform.lock.hcl": oldLock})
	_, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)

	res, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)
	assert.Empty(t, res.Changes)
	assert.Equal(t, newMain, read(t, filepath.Join(dir, "main.tf")))
}

func TestEveryMigrationIsIdempotentWhateverTheStance(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": newMain})
	res, err := Run(dir, Options{CLIVersion: "v0.326.0", Registry: []Migration{Registry[0]}})
	require.NoError(t, err)
	assert.Equal(t, "0.326.0", res.Stance)
	assert.Empty(t, res.Applied)

	for _, m := range Registry {
		files := map[string]string{"main.tf": newMain}
		dir := project(t, files)
		mods, _, err := readModules(dir)
		require.NoError(t, err)
		apply(mods[dir], m)
		apply(mods[dir], m)
		assert.Equal(t, newMain, string(render(mods[dir][0])), m.Release)
	}
}

func TestCheckWritesNothing(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": oldMain})
	res, err := Run(dir, Options{CLIVersion: "v0.326.0"})
	require.NoError(t, err)
	require.Len(t, res.Changes, 1)
	assert.Equal(t, oldMain, read(t, filepath.Join(dir, "main.tf")))
	assert.Contains(t, Diff(res.Changes[0], dir), "+resource \"fpcloud_postgres\" \"main\" {")
}

func TestTheStanceIsReadFromTheConstraintWithoutALockFile(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": oldMain})
	res, err := Run(dir, Options{CLIVersion: "v0.326.0"})
	require.NoError(t, err)
	assert.Equal(t, "0.314.1", res.Stance)
	assert.Equal(t, "the provider's version constraint", res.StanceSource)
}

func TestAProjectAlreadyPastAMigrationIsNotMigratedAgain(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": `resource "fpcloud_database_subscription" "s" {
  database_id = "x"
}
`, ".terraform.lock.hcl": `provider "registry.opentofu.org/fogpipe/fpcloud" {
  version = "0.326.0"
}
`})
	res, err := Run(dir, Options{CLIVersion: "v0.326.0"})
	require.NoError(t, err)
	assert.Empty(t, res.Applied)
	assert.Empty(t, res.Changes)
}

func TestAChildModuleIsMigratedInPlace(t *testing.T) {
	dir := project(t, map[string]string{
		"main.tf":            "module \"db\" {\n  source = \"./modules/db\"\n}\n",
		"modules/db/main.tf": "resource \"fpcloud_database\" \"x\" {\n  name = \"x\"\n}\n",
	})
	res, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)
	require.Len(t, res.Changes, 1)
	assert.Equal(t, "resource \"fpcloud_postgres\" \"x\" {\n  name = \"x\"\n}\n\nmoved {\n  from = fpcloud_database.x\n  to   = fpcloud_instance.x\n}\n\nmoved {\n  from = fpcloud_instance.x\n  to   = fpcloud_postgres.x\n}\n",
		read(t, filepath.Join(dir, "modules/db/main.tf")))
}

func TestAnExistingMovedBlockIsNotDuplicated(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": "resource \"fpcloud_database\" \"x\" {\n  name = \"x\"\n}\n\nmoved {\n  from = fpcloud_database.x\n  to   = fpcloud_instance.x\n}\n"})
	_, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)
	assert.Equal(t, "resource \"fpcloud_postgres\" \"x\" {\n  name = \"x\"\n}\n\nmoved {\n  from = fpcloud_database.x\n  to   = fpcloud_instance.x\n}\n\nmoved {\n  from = fpcloud_instance.x\n  to   = fpcloud_postgres.x\n}\n", read(t, filepath.Join(dir, "main.tf")))
}

func TestAnIndexedReferenceIsRenamed(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": "output \"x\" {\n  value = fpcloud_database_backup_destination.d[0].database_id\n}\n"})
	_, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)
	assert.Equal(t, "output \"x\" {\n  value = fpcloud_postgres_backup_destination.d[0].postgres_id\n}\n", read(t, filepath.Join(dir, "main.tf")))
}

func TestTheConstraintKeepsItsShape(t *testing.T) {
	for in, want := range map[string]string{
		"0.314.1":           "0.326.0",
		"= 0.314.1":         "= 0.326.0",
		">= 0.300.0":        ">= 0.326.0",
		"~> 0.314":          "~> 0.326",
		"~> 0.314.1":        "~> 0.326.0",
		">= 0.300, < 0.320": "= 0.326.0",
	} {
		assert.Equal(t, want, bumped(in, "0.326.0"), in)
	}
}

func TestADevBuildLeavesTheConstraintAlone(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": oldMain})
	res, err := Run(dir, Options{CLIVersion: "dev", Write: true})
	require.NoError(t, err)
	assert.False(t, res.Bumped)
	assert.Contains(t, read(t, filepath.Join(dir, "main.tf")), `version = "= 0.314.1"`)
	assert.Contains(t, read(t, filepath.Join(dir, "main.tf")), `resource "fpcloud_postgres" "main"`)
}

func TestScriptsCallingARemovedCommandAreListedNotRewritten(t *testing.T) {
	tunnel := "#!/usr/bin/env bash\nset -e\nfpcloud --project shop db connect main --port 5433\n"
	dir := project(t, map[string]string{
		"main.tf":                   "",
		"scripts/tunnel":            tunnel,
		"justfile":                  "dump:\n    fpcloud databases list -o json | jq .\n",
		"Makefile":                  "ok:\n\tfpcloud instance database list main\n",
		".github/workflows/ci.yml":  "steps:\n  - run: ./bin/fpcloud dbs get main\n",
		"README.md":                 "fpcloud db list\n",
		"scripts/notes.txt":         "fpcloud db list\n",
		".terraform/modules/x/a.sh": "fpcloud db list\n",
	})
	res, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)
	got := map[string]Finding{}
	for _, f := range res.Findings {
		rel, _ := filepath.Rel(dir, f.Path)
		got[filepath.ToSlash(rel)] = f
	}
	assert.Len(t, got, 4)
	assert.Equal(t, Finding{Path: filepath.Join(dir, "scripts/tunnel"), Line: 3, Found: "fpcloud db", Replacement: "fpcloud postgres"}, got["scripts/tunnel"], "a replacement names the command in this release, not the one in between")
	assert.Equal(t, "fpcloud instance", got["Makefile"].Found)
	assert.Equal(t, "fpcloud databases", got["justfile"].Found)
	assert.Equal(t, "fpcloud dbs", got[".github/workflows/ci.yml"].Found)
	assert.Equal(t, tunnel, read(t, filepath.Join(dir, "scripts/tunnel")))
}

func TestAProjectOnTheInstanceNamesIsCarriedToPostgres(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": instanceMain, "justfile": "tunnel:\n    fpcloud instance connect main-db --database reports\n"})

	res, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)
	assert.Equal(t, "0.324.0", res.Stance)
	require.Len(t, res.Applied, 1)
	assert.Equal(t, "v0.326.0", res.Applied[0].Release)
	assert.Equal(t, postgresMain, read(t, filepath.Join(dir, "main.tf")), "a moved block already there keeps its destination, so the moves chain")
	require.Len(t, res.Findings, 1)
	assert.Equal(t, []string{"fpcloud instance", "fpcloud postgres"}, []string{res.Findings[0].Found, res.Findings[0].Replacement})

	again, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)
	assert.Empty(t, again.Changes)
	assert.Equal(t, postgresMain, read(t, filepath.Join(dir, "main.tf")))
}

func TestARemovedAttributeIsDeletedWhereSetAndListedWhereRead(t *testing.T) {
	dir := project(t, map[string]string{"main.tf": `terraform {
  required_providers {
    fpcloud = {
      source  = "fogpipe/fpcloud"
      version = "= 0.314.1"
    }
  }
}

resource "fpcloud_database" "main" {
  name       = "main"
  extensions = ["pgcrypto"]
}

data "fpcloud_template" "gitea" {
  name = "gitea"
}

output "replicas" {
  value = [fpcloud_database.main.instances, data.fpcloud_template.gitea.database_instances]
}
`})
	res, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)
	main := read(t, filepath.Join(dir, "main.tf"))
	assert.NotContains(t, main, "extensions", "a removed input is deleted where it is set")
	assert.Contains(t, main, "fpcloud_postgres.main.instances", "a reference is renamed with its resource and left for a person")
	var found []string
	for _, f := range res.Findings {
		found = append(found, fmt.Sprintf("%d %s %s", f.Line, f.Found, f.Release))
		assert.NotEmpty(t, f.Note, f.Found)
		assert.Empty(t, f.Replacement, f.Found)
	}
	assert.Equal(t, []string{
		"12 fpcloud_database.main.extensions v0.319.0",
		"20 fpcloud_database.main.instances v0.316.0",
		"20 data.fpcloud_template.gitea.database_instances v0.316.0",
	}, found)
}

func TestARemovedFlagIsListedUnderEverySpellingOfItsCommand(t *testing.T) {
	dir := project(t, map[string]string{
		"main.tf":  "",
		"Makefile": "a:\n\tfpcloud databases update main --extension=pgcrypto -y\nb:\n\tfpcloud db create main --name x\n",
	})
	res, err := Run(dir, Options{CLIVersion: "v0.326.0"})
	require.NoError(t, err)
	var found []string
	for _, f := range res.Findings {
		found = append(found, fmt.Sprintf("%d %s|%s|%s", f.Line, f.Found, f.Replacement, f.Release))
	}
	assert.Equal(t, []string{
		"2 fpcloud databases|fpcloud postgres|",
		"2 fpcloud databases update --extension||v0.319.0",
		"2 fpcloud databases update -y||v0.319.0",
		"4 fpcloud db|fpcloud postgres|",
	}, found)
}

func TestASourceFileCallingARemovedCommandIsListed(t *testing.T) {
	dir := project(t, map[string]string{
		"main.tf":         "",
		"tools/tunnel.ts": "const tunnel = new Deno.Command(\"fpcloud\", {\n  args: [\"db\", \"connect\", \"main\"],\n});\n",
		"tools/list.py":   "import subprocess\nsubprocess.run([\"fpcloud\", \"--project\", \"shop\", \"instances\", \"list\"])\n",
		"tools/main.go":   "package main\n\nvar cmd = exec.Command(\"/usr/local/bin/fpcloud\", \"database\", \"get\", \"main\")\n",
		"tools/shell.mjs": "execSync(`fpcloud db list -o json`)\n",
		"tools/other.ts":  "const kinds = [\"db\", \"connect\"];\n",
		"tools/far.ts":    "run(\"fpcloud\")\n\n\n\n\nconst kinds = [\"db\", \"connect\"];\n",
	})
	res, err := Run(dir, Options{CLIVersion: "v0.326.0", Write: true})
	require.NoError(t, err)
	got := map[string]string{}
	for _, f := range res.Findings {
		rel, _ := filepath.Rel(dir, f.Path)
		got[filepath.ToSlash(rel)] = fmt.Sprintf("%d %s|%s", f.Line, f.Found, f.Replacement)
	}
	assert.Equal(t, map[string]string{
		"tools/tunnel.ts": "2 fpcloud db|fpcloud postgres",
		"tools/list.py":   "2 fpcloud instances|fpcloud postgres",
		"tools/main.go":   "3 fpcloud database|fpcloud postgres",
		"tools/shell.mjs": "1 fpcloud db|fpcloud postgres",
	}, got, "an array beside no fpcloud call, or too far below one, is not a call")
	assert.Equal(t, "const kinds = [\"db\", \"connect\"];\n", read(t, filepath.Join(dir, "tools/other.ts")))
}

func TestTheRegistryIsOrderedAndEachReleaseIsDeclaredOnce(t *testing.T) {
	seen := map[string]bool{}
	for i, m := range Registry {
		require.True(t, semver.IsValid(m.Release), m.Release)
		require.Equal(t, semver.Canonical(m.Release), m.Release)
		require.False(t, seen[m.Release], m.Release)
		seen[m.Release] = true
		if i > 0 {
			require.Positive(t, semver.Compare(m.Release, Registry[i-1].Release))
		}
	}
}

func TestEachReleaseIsALiteralTheReleaseCanReadWithoutBuilding(t *testing.T) {
	src, err := os.ReadFile("registry.go")
	require.NoError(t, err)
	var literals []string
	for _, m := range regexp.MustCompile(`(?m)^\t\tRelease: "([^"]+)",$`).FindAllStringSubmatch(string(src), -1) {
		literals = append(literals, m[1])
	}
	var declared []string
	for _, m := range Registry {
		declared = append(declared, m.Release)
	}
	assert.Equal(t, declared, literals)
}
