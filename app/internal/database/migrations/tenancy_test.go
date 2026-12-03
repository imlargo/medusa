package migrations_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// tenantColumn is the column that says which organization a row belongs
// to. A table that has it holds tenant data.
const tenantColumn = "organization_id"

// sqlName matches the name of a table as SQL writes it: bare, quoted or
// with a schema in front.
const sqlName = `(?:[a-z_][a-z0-9_]*\.)?"?([a-z_][a-z0-9_]*)"?`

var (
	// createTableBody is a CREATE TABLE with its columns. The body ends at
	// the last parenthesis before the statement's semicolon, so a table
	// never takes the columns of the next one.
	createTableBody = regexp.MustCompile(`(?is)\bcreate\s+(?:unlogged\s+)?table\s+(?:if\s+not\s+exists\s+)?` + sqlName + `\s*\(([^;]*)\)[^;]*;`)
	// declaresTenantColumn is the column declared in that body: first, or
	// after a comma, and followed by its type. "PRIMARY KEY
	// (organization_id, ...)" is not a declaration.
	declaresTenantColumn = regexp.MustCompile(`(?i)(?:^|,)\s*"?` + tenantColumn + `"?\s+[a-z]`)
	// addsTenantColumn is a table that gets the column later, added or by
	// the rename of another.
	addsTenantColumn = regexp.MustCompile(`(?is)\balter\s+table\s+(?:if\s+exists\s+)?(?:only\s+)?` + sqlName + `(?:\s[^;]*)?\b(?:add\s+(?:column\s+)?(?:if\s+not\s+exists\s+)?|rename\s+(?:column\s+)?"?[a-z_][a-z0-9_]*"?\s+to\s+)"?` + tenantColumn + `\b`)

	// queryName starts a query in a sqlc file.
	queryName = regexp.MustCompile(`(?m)^--\s*name:\s*(\w+)\s+:\w+.*$`)
	// leadingComments are the comment lines right under a query's name.
	leadingComments = regexp.MustCompile(`\A\s*(?:--[^\n]*\n\s*)*`)
	// crossTenant marks a query that crosses organizations on purpose, and
	// says why in more than a word.
	crossTenant = regexp.MustCompile(`(?mi)^--[ \t]*cross-tenant:[ \t]*\S+[ \t]+\S+`)

	// tenantFilter compares the column with a parameter of the query. A
	// comparison with another column (a join) filters nothing.
	tenantFilter = regexp.MustCompile(`(?i)\b` + tenantColumn + `"?\s*=\s*(?:\$[0-9]+|sqlc\.n?arg\s*\(|@[a-z_])`)
	// setClause is what an UPDATE assigns: "SET organization_id = $2"
	// moves a row, it does not find one. It runs to the WHERE, and not to a
	// FROM, which is also a word inside trim() and substring().
	setClause = regexp.MustCompile(`(?is)\bset\b.*?(\bwhere\b|\breturning\b|$)`)
	// tenantColumnWord is the column as a whole word:
	// parent_organization_id is another column.
	tenantColumnWord = regexp.MustCompile(`(?i)\b` + tenantColumn + `\b`)
)

// tenantTablesIn returns the tables that the migration in sql gives the
// tenant column to.
func tenantTablesIn(sql string) []string {
	var tables []string
	for _, match := range createTableBody.FindAllStringSubmatch(sql, -1) {
		if declaresTenantColumn.MatchString(match[2]) {
			tables = append(tables, strings.ToLower(match[1]))
		}
	}
	for _, match := range addsTenantColumn.FindAllStringSubmatch(sql, -1) {
		tables = append(tables, strings.ToLower(match[1]))
	}
	return tables
}

// tenantTables returns the tables that hold tenant data, sorted.
func tenantTables(t *testing.T) []string {
	t.Helper()

	var tables []string
	for _, paths := range sqlFiles(t, "migrations") {
		for _, path := range paths {
			tables = append(tables, tenantTablesIn(readSQL(t, path))...)
		}
	}
	slices.Sort(tables)
	return slices.Compact(tables)
}

// unfiltered returns the tables among tenant that statement reads, updates
// or deletes from without comparing the tenant column with a parameter.
//
// An INSERT is not one of them, since the row it writes carries its
// organization, unless it is an upsert: ON CONFLICT ... DO UPDATE rewrites
// a row that exists, of whichever organization, when the columns of the
// conflict do not include the tenant's.
func unfiltered(statement string, tenant []string) []string {
	filtered := tenantFilter.MatchString(setClause.ReplaceAllString(statement, "$1"))

	var tables []string
	for _, table := range tenant {
		name := `(?:[a-z_][a-z0-9_]*\.)?(?:"` + regexp.QuoteMeta(table) + `"|` + regexp.QuoteMeta(table) + `\b)`

		upsert := regexp.MustCompile(`(?is)\binsert\s+into\s+` + name + `.*?\bon\s+conflict\b\s*(\([^)]*\))?.*?\bdo\s+update\b`)
		if match := upsert.FindStringSubmatch(statement); match != nil && !tenantColumnWord.MatchString(match[1]) {
			tables = append(tables, table)
			continue
		}

		touches := regexp.MustCompile(`(?i)(?:\b(?:from|join|update|using)\s+(?:only\s+)?|,\s*)` + name)
		if !filtered && touches.MatchString(statement) {
			tables = append(tables, table)
		}
	}
	return tables
}

// queries returns the queries of a sqlc file, by name, with their comments.
func queries(content string) map[string]string {
	byName := map[string]string{}
	starts := queryName.FindAllStringSubmatchIndex(content, -1)
	for i, start := range starts {
		end := len(content)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		byName[content[start[2]:start[3]]] = content[start[1]:end]
	}
	return byName
}

// marked reports whether query says, in the comment under its name, that
// it crosses organizations on purpose. A comment further down belongs to
// the next query.
func marked(query string) bool {
	return crossTenant.MatchString(leadingComments.FindString(query))
}

// Broken object level authorization is a query that finds a row by its ID
// and not by its organization: GET /organizations/1/things/123 answers with
// a thing of organization 2. So every query that reads, updates or deletes
// a table with tenant data compares organization_id with a parameter, and
// the handler fills it from org.Entered. A query that crosses organizations
// on purpose (everything of one user, a purge) says so, with the reason, in
// a "-- cross-tenant:" comment under its name.
//
// The check reads statements, not their meaning. It is satisfied by one
// comparison anywhere in the statement, so it does not see a filter that
// is in the wrong place: on one of two joined tenant tables, behind an OR,
// or in a subquery. It does not know MERGE, TRUNCATE, a table that was
// renamed, or one that a migration creates in a form createTableBody does
// not read. The organizations table is not tenant data to it: its rows are
// the tenants, and org is the feature that reads them. A column or an
// alias named like a tenant table, after a comma, is taken for the table:
// that refuses a query that was fine, and the comment answers it. It is there
// for the filter that was forgotten, which is the usual way this goes
// wrong; Row Level Security is the line behind it.
func TestQueriesOnTenantDataFilterByOrganization(t *testing.T) {
	tenant := tenantTables(t)
	if !slices.Contains(tenant, "memberships") {
		t.Fatalf("the tables with %s are %v, without memberships: the check no longer finds them", tenantColumn, tenant)
	}

	for _, paths := range sqlFiles(t, "queries") {
		for _, path := range paths {
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for name, query := range queries(string(content)) {
				if marked(query) {
					continue
				}
				statement := sqlComment.ReplaceAllString(query, "")
				for _, table := range unfiltered(statement, tenant) {
					t.Errorf("%s: %s reads or changes %s without \"%s = <parameter>\" in that form: add it, or say why in a \"-- cross-tenant:\" comment under the query's name", path, name, table, tenantColumn)
				}
			}
		}
	}
}

func TestTheTenantCheckReadsStatements(t *testing.T) {
	tenant := []string{"memberships", "projects"}

	tests := []struct {
		name      string
		statement string
		want      []string
	}{
		{"by ID alone", `SELECT id, name FROM projects WHERE id = $1`, []string{"projects"}},
		{"by ID and organization", `SELECT id, name FROM projects WHERE id = $1 AND organization_id = $2`, nil},
		{"a named parameter", `SELECT id FROM projects p WHERE p.organization_id = sqlc.arg(organization_id) AND p.id > sqlc.arg(after)`, nil},
		{"an @ parameter", `DELETE FROM projects WHERE organization_id = @organization_id AND id = @id`, nil},
		{"an update by ID alone", `UPDATE projects SET name = $2 WHERE id = $1`, []string{"projects"}},
		{"an update by ID and organization", `UPDATE projects SET name = $3 WHERE id = $1 AND organization_id = $2`, nil},
		{"an update that moves a row", `UPDATE projects SET organization_id = $2 WHERE id = $1`, []string{"projects"}},
		{"an update that moves a row, after a FROM inside a function", `UPDATE projects SET name = trim(both from $3), organization_id = $2 WHERE id = $1`, []string{"projects"}},
		{"a delete by ID alone", `DELETE FROM projects WHERE id = $1`, []string{"projects"}},
		{"a join that compares two columns", `SELECT p.id FROM projects p JOIN memberships m ON m.organization_id = p.organization_id WHERE m.user_id = $1`, []string{"memberships", "projects"}},
		{"a table after a comma", `SELECT p.name FROM users u, projects p WHERE p.id = $1`, []string{"projects"}},
		{"a table with its schema", `SELECT name FROM public.projects WHERE id = $1`, []string{"projects"}},
		{"a quoted table", `SELECT name FROM "projects" WHERE id = $1`, []string{"projects"}},
		{"the parameter first", `SELECT name FROM projects WHERE $1 = organization_id`, []string{"projects"}},
		{"an insert", `INSERT INTO projects (organization_id, name) VALUES ($1, $2)`, nil},
		{"an insert that reads", `INSERT INTO archive (id) SELECT id FROM projects WHERE id = $1`, []string{"projects"}},
		{"an upsert by ID", `INSERT INTO projects (id, organization_id, name) VALUES ($1, $2, $3) ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name`, []string{"projects"}},
		{"an upsert on a column that only ends the same", `INSERT INTO projects (parent_organization_id, slug) VALUES ($1, $2) ON CONFLICT (parent_organization_id, slug) DO UPDATE SET slug = EXCLUDED.slug`, []string{"projects"}},
		{"an upsert within the organization", `INSERT INTO projects (organization_id, slug, name) VALUES ($1, $2, $3) ON CONFLICT (organization_id, slug) DO UPDATE SET name = EXCLUDED.name`, nil},
		{"an insert that ignores a conflict", `INSERT INTO projects (id, organization_id) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, nil},
		{"another table", `SELECT id FROM users WHERE id = $1`, nil},
		{"a table whose name starts the same", `SELECT id FROM projects_archive WHERE id = $1`, nil},
	}
	for _, tt := range tests {
		if got := unfiltered(tt.statement, tenant); !slices.Equal(got, tt.want) {
			t.Errorf("%s: unfiltered() = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestTheTenantCheckFindsTheTablesWithTenantData(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want []string
	}{
		{"a column on a line of its own", "CREATE TABLE projects (\n    id bigint PRIMARY KEY,\n    organization_id bigint NOT NULL REFERENCES organizations (id)\n);", []string{"projects"}},
		{"on one line", `CREATE TABLE projects (id bigint, organization_id bigint NOT NULL);`, []string{"projects"}},
		{"quoted", `CREATE TABLE "projects" ("organization_id" bigint);`, []string{"projects"}},
		{"only in a key", `CREATE TABLE tags (id bigint, PRIMARY KEY (organization_id, id));`, nil},
		{"the table before one that has it", "CREATE TABLE a (id bigint) TABLESPACE fast;\nCREATE TABLE b (\n    organization_id bigint\n);", []string{"b"}},
		{"the organizations themselves", `CREATE TABLE organizations (id bigint, name text);`, nil},
		{"added later", `ALTER TABLE projects ADD COLUMN organization_id bigint;`, []string{"projects"}},
		{"added second", `ALTER TABLE projects ADD COLUMN slug text, ADD COLUMN organization_id bigint;`, []string{"projects"}},
		{"by a rename", `ALTER TABLE projects RENAME COLUMN org TO organization_id;`, []string{"projects"}},
		{"another column added", `ALTER TABLE projects ADD COLUMN slug text;`, nil},
	}
	for _, tt := range tests {
		if got := tenantTablesIn(tt.sql); !slices.Equal(got, tt.want) {
			t.Errorf("%s: tenantTablesIn() = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestACrossTenantQuerySaysSoUnderItsName(t *testing.T) {
	file := `-- name: ByID :one
SELECT id FROM projects WHERE id = $1;

-- cross-tenant: the purge of what expired
-- name: Purge :execrows
DELETE FROM projects WHERE expires_at < now();

-- name: OfUser :many
-- Every project of one user.
-- cross-tenant: a user sees their projects in every organization
SELECT id FROM projects WHERE user_id = $1;

-- name: Lazy :many
-- cross-tenant: yes
-- More words, on another line.
SELECT id FROM projects;
`
	found := queries(file)
	if len(found) != 4 {
		t.Fatalf("queries() found %d queries, want 4", len(found))
	}
	want := map[string]bool{
		"ByID":   false, // the comment above the next query is not its own
		"Purge":  false, // a marker above the name marks nothing
		"OfUser": true,
		"Lazy":   false, // one word is not a reason
	}
	for name, marks := range want {
		if got := marked(found[name]); got != marks {
			t.Errorf("marked(%s) = %v, want %v", name, got, marks)
		}
	}
}

// selectsFrom is a string in Go code that reads a table: SQL that never
// went through queries/, so the check above did not see it.
func selectsFrom(table string) *regexp.Regexp {
	return regexp.MustCompile("(?i)[\"`][^\"`]*\\bselect\\b[^\"`]*\\b(?:from|join)\\s+" + regexp.QuoteMeta(table) + "\\b")
}

// entersByInput is a handler that takes the organization from its input,
// when the input is named in, as the recipes name it.
var entersByInput = regexp.MustCompile(`\bin\.OrganizationID\b`)

// Two ways around the check, in the Go code of the features (the files of
// app/internal/<feature>): a read of tenant data written as a string, and
// a handler that takes the organization from its input, which names
// whatever the client typed, when org.Entered returns the one whose
// membership was read.
func TestFeaturesReachTenantDataTheCheckedWay(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(featuresDir, "*", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	tenant := tenantTables(t)

	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, table := range tenant {
			if match := selectsFrom(table).Find(content); match != nil {
				t.Errorf("%s reads %s with SQL in a string (%s...): move it to the feature's queries/", path, table, match)
			}
		}
		if entersByInput.Match(content) {
			t.Errorf("%s reads in.OrganizationID: take the organization from org.Entered(ctx), which is the one the caller's membership was read for", path)
		}
	}
}
