package migrations_test

import (
	"fmt"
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

var (
	// createTableBody is a CREATE TABLE with its columns: the statement ends
	// at the first ");".
	createTableBody = regexp.MustCompile(`(?is)\bcreate\s+table\s+(?:if\s+not\s+exists\s+)?([a-z_][a-z0-9_]*)\s*\((.*?)\)\s*;`)
	// tenantColumnLine is a line of that body that declares the column.
	tenantColumnLine = regexp.MustCompile(`(?im)^\s*` + tenantColumn + `\b`)
	// addsTenantColumn is a table that gets the column later.
	addsTenantColumn = regexp.MustCompile(`(?is)\balter\s+table\s+(?:if\s+exists\s+)?(?:only\s+)?([a-z_][a-z0-9_]*)\s+add\s+(?:column\s+)?(?:if\s+not\s+exists\s+)?` + tenantColumn + `\b`)

	// queryName starts a query in a sqlc file.
	queryName = regexp.MustCompile(`(?m)^--\s*name:\s*(\w+)\s+:\w+.*$`)
	// crossTenant marks a query that reads across organizations on purpose,
	// and says why.
	crossTenant = regexp.MustCompile(`(?mi)^--\s*cross-tenant:\s*\S`)
	// tenantFilter compares the column with a parameter of the query. A
	// comparison with another column (a join) filters nothing.
	tenantFilter = regexp.MustCompile(`(?i)\b` + tenantColumn + `\s*=\s*(?:\$[0-9]+|sqlc\.n?arg\s*\(|@[a-z_])`)
)

// tenantTables returns the tables that hold tenant data, sorted.
func tenantTables(t *testing.T) []string {
	t.Helper()

	var tables []string
	for _, paths := range sqlFiles(t, "migrations") {
		for _, path := range paths {
			sql := readSQL(t, path)
			for _, match := range createTableBody.FindAllStringSubmatch(sql, -1) {
				if tenantColumnLine.MatchString(match[2]) {
					tables = append(tables, strings.ToLower(match[1]))
				}
			}
			for _, match := range addsTenantColumn.FindAllStringSubmatch(sql, -1) {
				tables = append(tables, strings.ToLower(match[1]))
			}
		}
	}
	slices.Sort(tables)
	return slices.Compact(tables)
}

// unfiltered returns the tables among tenant that statement reads, updates
// or deletes from without comparing the tenant column with a parameter. An
// INSERT is not one of them: the row it writes carries its organization.
func unfiltered(statement string, tenant []string) []string {
	if tenantFilter.MatchString(statement) {
		return nil
	}

	var tables []string
	for _, table := range tenant {
		touches := regexp.MustCompile(`(?i)\b(?:from|join|update|using)\s+(?:only\s+)?` + regexp.QuoteMeta(table) + `\b`)
		if touches.MatchString(statement) {
			tables = append(tables, table)
		}
	}
	return tables
}

// queries returns the queries of a sqlc file, by name, with their comments.
func queries(t *testing.T, path string) map[string]string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	byName := map[string]string{}
	starts := queryName.FindAllSubmatchIndex(content, -1)
	for i, start := range starts {
		end := len(content)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		byName[string(content[start[2]:start[3]])] = string(content[start[1]:end])
	}
	return byName
}

// Broken object level authorization is a query that finds a row by its ID
// and not by its organization: GET /organizations/1/things/123 answers with
// a thing of organization 2. So every query that reads, updates or deletes
// a table with tenant data compares organization_id with a parameter, and
// the handler fills it from org.Entered. A query that crosses organizations
// on purpose (everything of one user, a purge) says so, with the reason, in
// a "-- cross-tenant:" comment.
//
// The check reads statements, not their meaning: it does not follow an
// alias, so a join of two tenant tables passes with one of them filtered.
// Row Level Security is the line behind it.
func TestQueriesOnTenantDataFilterByOrganization(t *testing.T) {
	tenant := tenantTables(t)
	if !slices.Contains(tenant, "memberships") {
		t.Fatalf("the tables with %s are %v, without memberships: the check no longer finds them", tenantColumn, tenant)
	}

	for _, paths := range sqlFiles(t, "queries") {
		for _, path := range paths {
			for name, query := range queries(t, path) {
				if crossTenant.MatchString(query) {
					continue
				}
				statement := sqlComment.ReplaceAllString(query, "")
				for _, table := range unfiltered(statement, tenant) {
					t.Errorf("%s: %s reads or changes %s without \"%s = <parameter>\": add it, or say why in a \"-- cross-tenant:\" comment", path, name, table, tenantColumn)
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
		{"a delete by ID alone", `DELETE FROM projects WHERE id = $1`, []string{"projects"}},
		{"a join that compares two columns", `SELECT p.id FROM projects p JOIN memberships m ON m.organization_id = p.organization_id WHERE m.user_id = $1`, []string{"memberships", "projects"}},
		{"an insert", `INSERT INTO projects (organization_id, name) VALUES ($1, $2)`, nil},
		{"an insert that reads", `INSERT INTO archive (id) SELECT id FROM projects WHERE id = $1`, []string{"projects"}},
		{"another table", `SELECT id FROM users WHERE id = $1`, nil},
		{"a table whose name starts the same", `SELECT id FROM projects_archive WHERE id = $1`, nil},
	}
	for _, tt := range tests {
		if got := unfiltered(tt.statement, tenant); !slices.Equal(got, tt.want) {
			t.Errorf("%s: unfiltered() = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// A read passed as a string to Query in a feature's Go code never went
// through queries/, so the check above did not see it.
func TestFeaturesReadTenantDataOnlyThroughTheirQueries(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(featuresDir, "*", "*.go"))
	if err != nil {
		t.Fatal(err)
	}

	for _, table := range tenantTables(t) {
		rawRead := regexp.MustCompile(fmt.Sprintf("(?i)[\"`][^\"`]*\\b(?:from|join)\\s+%s\\b", regexp.QuoteMeta(table)))
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if match := rawRead.Find(content); match != nil {
				t.Errorf("%s reads %s with SQL in a string (%s...): move it to the feature's queries/", path, table, match)
			}
		}
	}
}
