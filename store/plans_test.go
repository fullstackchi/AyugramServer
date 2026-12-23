package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The tables that grow with every message. They reach hundreds of millions of
// rows, so nothing may read one of them from the beginning to the end.
var growing = regexp.MustCompile(`SCAN (messages|events|gone|media|m)\b`)

// TestEveryQueryUsesAnIndex asks SQLite how it would run each statement in the
// source of this package. The plan does not depend on the number of rows,
// because nothing here collects statistics.
func TestEveryQueryUsesAnIndex(t *testing.T) {
	if _, err := os.Stat("store.go"); err != nil {
		t.Skip("the source is not here")
	}
	s := open(t)
	files, err := os.ReadDir(".")
	check(t, err)
	statement := regexp.MustCompile(`^\s*(SELECT|INSERT|UPDATE|DELETE)\b`)
	n := 0
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		set := token.NewFileSet()
		tree, err := parser.ParseFile(set, f.Name(), nil, 0)
		check(t, err)
		ast.Inspect(tree, func(node ast.Node) bool {
			query, ok := text(node)
			if !ok || !statement.MatchString(query) {
				return !ok
			}
			n++
			plan, err := planOf(s, query)
			if err != nil {
				t.Errorf("%s: %v", set.Position(node.Pos()), err)
			}
			if testing.Verbose() {
				t.Logf("%s: %s\n\t%s", set.Position(node.Pos()), strings.Join(strings.Fields(query), " "), strings.Join(plan, "\n\t"))
			}
			for _, step := range plan {
				if growing.MatchString(step) {
					t.Errorf("%s reads a whole table: %s", set.Position(node.Pos()), step)
				}
			}
			return false
		})
	}
	if n < 80 {
		t.Errorf("only %d statements found", n)
	}
	for _, query := range []string{"SELECT count(*) FROM messages", "DELETE FROM events WHERE event_id = 'x'"} {
		if plan, err := planOf(s, query); err != nil || !growing.MatchString(strings.Join(plan, "\n")) {
			t.Errorf("not noticed: %s: %v %v", query, plan, err)
		}
	}
}

// text returns a string constant. A variable part of a statement is only ever a
// column.
func text(node ast.Node) (string, bool) {
	switch v := node.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(v.Value)
		return s, err == nil && v.Kind == token.STRING
	case *ast.BinaryExpr:
		left, ok := text(v.X)
		if !ok || v.Op != token.ADD {
			return "", false
		}
		if right, ok := text(v.Y); ok {
			return left + right, true
		}
		return left + "reason", true
	}
	return "", false
}

func planOf(s *Store, query string) (plan []string, err error) {
	rows, err := s.w.Query("EXPLAIN QUERY PLAN "+query, make([]any, parameters(query))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			return nil, err
		}
		plan = append(plan, step)
	}
	return plan, rows.Err()
}

func parameters(query string) int {
	most := 0
	for _, m := range regexp.MustCompile(`\?(\d+)`).FindAllStringSubmatch(query, -1) {
		n, _ := strconv.Atoi(m[1])
		most = max(most, n)
	}
	if most > 0 {
		return most
	}
	return strings.Count(query, "?")
}
