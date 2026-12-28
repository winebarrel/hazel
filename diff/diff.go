package diff

import (
	"slices"
	"strings"

	"github.com/winebarrel/hazel/model"
	"github.com/winebarrel/hazel/parser"
)

const (
	removed           = "drop: removed from schema"
	definitionChanged = "drop and create: definition changed"
)

// Diff returns the plan that takes current to desired.
//
// Objects are matched by name. A table missing from desired is dropped and a
// new one is created; a column is added or dropped with ALTER TABLE. An
// index, a view or a trigger whose definition changed is dropped and
// created again. A virtual table whose definition changed is dropped and
// created again, which loses its data.
//
// DROP COLUMN, RENAME TO and RENAME COLUMN check every view and trigger in
// the schema, so when the plan runs one, a view or a trigger that names a
// table dropping a column, or a view that is dropped before the ALTER, is
// dropped and created again too, and so on for the views that name those.
//
// A table or a column whose desired definition has -- hazel:renamed-from is
// renamed first, when the old name is in current and the new one is not.
// SQLite rewrites what refers to the old name (foreign keys, views and
// triggers) as it renames, so current is compared as it is after the
// renames: the renames are run on a copy of it in memory. An object marked
// with -- hazel:ignore is not created, changed or dropped, and so is one
// that WithExclude leaves out. Nothing is planned for them, not even to make
// way for an ALTER that they stand in the way of, and not to create again
// what a DROP VIEW or DROP TABLE takes with it: the user is assumed to know
// SQLite, and the apply fails or the object is gone.
//
// NOT NULL is set and dropped with ALTER COLUMN, a CHECK is added with ADD
// CHECK, and a named CHECK or FOREIGN KEY is dropped with DROP CONSTRAINT.
// The plan does not look at the rows: SET NOT NULL and ADD CHECK fail at
// apply time when existing rows break them, since SQLite checks the rows
// as it runs them.
//
// Expressions (CHECK, DEFAULT, generated columns, index expressions and the
// WHERE of a partial index) and views are compared by the bytecode SQLite
// compiles them to (see explainer). Type names, collation names, triggers
// and virtual tables are compared with parser.TokensEqual. Constraints are
// compared by their content, not their names. A table that needs a change ALTER TABLE cannot
// make is rebuilt (see rebuild), and Plan.Rebuilds lists it: a column's type,
// DEFAULT, COLLATE or generated expression, the PRIMARY KEY, a UNIQUE
// constraint, adding or changing a FOREIGN KEY, dropping an unnamed CHECK or
// FOREIGN KEY, STRICT, WITHOUT ROWID, AUTOINCREMENT, and adding a STORED
// column or a column with a non-constant DEFAULT. The rebuild makes the
// table's other changes too, so it gets no ALTER.
func Diff(current, desired *model.Schema, opts ...Option) (*Plan, error) {
	ex, err := newExplainer(desired)
	if err != nil {
		return nil, err
	}
	defer ex.close()
	d := &differ{
		ex:      ex,
		exclude: func(string) bool { return false },
		cur:     current, des: desired,
		dependencies: map[string]string{}, recreatedViews: map[string]bool{}, rebuilt: map[string]bool{},
	}
	for _, o := range opts {
		o(d)
	}
	if err := d.renames(); err != nil {
		return nil, err
	}
	d.tables()
	d.indexes()
	d.views()
	d.triggers()
	return d.b.plan(), nil
}

// Option changes how Diff plans.
type Option func(*differ)

// WithExclude leaves out of the plan the tables, views and virtual tables
// whose name exclude reports, and the indexes and triggers that belong to
// them. They stay in the schemas Diff compiles and replays, so that what
// reads them still compiles, but no statement is planned for them, not even
// to make way for a DROP COLUMN or a RENAME: if one of them stands in the
// way, the apply fails.
func WithExclude(exclude func(name string) bool) Option {
	return func(d *differ) { d.exclude = exclude }
}

type differ struct {
	ex       *explainer
	exclude  func(name string) bool
	cur, des *model.Schema
	b        builder
	// rechecks reports whether the plan runs an ALTER TABLE that checks every
	// view and trigger in the schema: DROP COLUMN, RENAME TO and RENAME
	// COLUMN do.
	rechecks bool
	// dependencies maps the key of each table that drops a column, and of
	// each view that is dropped and created again, to the reason a view or a
	// trigger naming it gives: "users, which drops a column". It is used only
	// when the plan rechecks the schema. A renamed table is not there: SQLite
	// rewrites what names it.
	dependencies map[string]string
	// rebuilt holds the keys of the tables that are rebuilt. DROP TABLE drops
	// their indexes and triggers.
	rebuilt map[string]bool
	// recreatedViews holds the keys of the views that are dropped and created
	// again. DROP VIEW drops the triggers on the view as well.
	recreatedViews map[string]bool
}

// leftAlone reports whether nothing is planned for what belongs to the
// table or view named name: it is excluded, or ignored in desired. An index
// or a trigger goes with its table or view.
func (d *differ) leftAlone(name string) bool {
	if d.exclude(name) {
		return true
	}
	key := model.Key(name)
	if t, ok := d.des.Tables.GetOk(key); ok {
		return t.Ignored
	}
	if v, ok := d.des.Views.GetOk(key); ok {
		return v.Ignored
	}
	return false
}

func q(name string) string {
	return parser.QuoteIdent(name)
}

func (d *differ) tables() {
	for key, cur := range d.cur.Tables.All() {
		des, ok := d.des.Tables.GetOk(key)
		switch {
		case d.exclude(cur.Name):
		case ok && des.Ignored:
		case !ok:
			d.b.add(dropTables, removed, "DROP TABLE "+q(cur.Name))
			d.b.dataLoss = append(d.b.dataLoss, "table  "+cur.Name)
		case cur.Virtual || des.Virtual:
			if cur.Virtual != des.Virtual || !sqlEqual(cur.SQL, des.SQL) {
				d.b.add(dropTables, definitionChanged, "DROP TABLE "+q(cur.Name))
				d.b.add(createTables, "", des.SQL)
				d.b.dataLoss = append(d.b.dataLoss, "table  "+cur.Name)
			}
		default:
			d.alterTable(cur, des)
		}
	}
	for key, des := range d.des.Tables.All() {
		if !d.cur.Tables.Has(key) && !des.Ignored && !d.exclude(des.Name) {
			d.b.add(createTables, "", des.SQL)
		}
	}
}

func (d *differ) alterTable(cur, des *model.Table) {
	var added []string
	for key := range des.Columns.Keys() {
		if !cur.Columns.Has(key) {
			added = append(added, key)
		}
	}
	var dropped []string
	for key := range cur.Columns.Keys() {
		if !des.Columns.Has(key) {
			dropped = append(dropped, key)
		}
	}
	// ADD COLUMN copies the column definition, so the CHECK and REFERENCES
	// constraints written in the definition of a column being added come
	// with it and are left out of the comparison. Table constraints on the
	// new columns do not come with it, and are compared like any other.
	inAdded := func(column string) bool {
		return column != "" && slices.Contains(added, model.Key(column))
	}
	desFKs := slices.DeleteFunc(slices.Clone(des.ForeignKeys), func(fk *model.ForeignKey) bool { return inAdded(fk.Column) })
	desChecks := slices.DeleteFunc(slices.Clone(des.Checks), func(c *model.Check) bool { return inAdded(c.Column) })
	// In the same way, DROP COLUMN drops the constraints written in the
	// definition of the column. A CHECK that reads another dropped column is
	// still compared: it has to go before that column does.
	inDropped := func(column string) bool {
		return column != "" && slices.Contains(dropped, model.Key(column))
	}
	curFKs := slices.DeleteFunc(slices.Clone(cur.ForeignKeys), func(fk *model.ForeignKey) bool { return inDropped(fk.Column) })
	curChecks := slices.DeleteFunc(slices.Clone(cur.Checks), func(c *model.Check) bool {
		return inDropped(c.Column) && !slices.ContainsFunc(dropped, func(key string) bool {
			return key != model.Key(c.Column) && readsColumn(c.Expr, key)
		})
	})

	// needs lists the changes that ALTER TABLE cannot make, and changes all
	// the changes, for the comment of a rebuild.
	var needs, changes []string
	need := func(what string) {
		needs = append(needs, what)
		changes = append(changes, what)
	}
	if cur.Strict != des.Strict {
		need("STRICT")
	}
	if cur.WithoutRowid != des.WithoutRowid {
		need("WITHOUT ROWID")
	}
	if cur.Autoincrement != des.Autoincrement {
		need("AUTOINCREMENT")
	}
	if !indexColumnsEqual(cur.PrimaryKey, des.PrimaryKey) {
		need("PRIMARY KEY")
	}
	if !uniquesEqual(cur.Uniques, des.Uniques) {
		need("UNIQUE constraint")
	}
	// A named FOREIGN KEY or CHECK that is gone is dropped with DROP
	// CONSTRAINT, and a new CHECK is added with ADD CHECK. An unnamed one
	// cannot be dropped that way, and a FOREIGN KEY cannot be added.
	dropFKs, addFKs := unmatched(curFKs, desFKs, foreignKeyEqual)
	// CHECK constraints are compared by their expressions, not their names,
	// and a CHECK of a column equals the same CHECK of the table.
	dropChecks, addChecks := unmatched(curChecks, desChecks, func(a, b *model.Check) bool {
		return d.ex.sameExpr(a.Expr, b.Expr, des.Name)
	})
	switch {
	case len(addFKs) > 0 || slices.ContainsFunc(dropFKs, func(fk *model.ForeignKey) bool { return fk.Name == "" }):
		need("FOREIGN KEY constraint")
	case len(dropFKs) > 0:
		changes = append(changes, "FOREIGN KEY constraint")
	}
	switch {
	case slices.ContainsFunc(dropChecks, func(c *model.Check) bool { return c.Name == "" }):
		need("CHECK constraint")
	case len(dropChecks) > 0 || len(addChecks) > 0:
		changes = append(changes, "CHECK constraint")
	}

	// notNull holds the statements that change NOT NULL, with the backfill
	// that comes before a SET NOT NULL.
	var notNull []item
	for key, c := range cur.Columns.All() {
		dc, ok := des.Columns.GetOk(key)
		if !ok {
			changes = append(changes, "drops column "+c.Name)
			continue
		}
		for _, what := range d.columnChanges(c, dc, cur, des) {
			need(what + " of " + dc.Name)
		}
		if c.NotNull != dc.NotNull {
			change := "DROP NOT NULL"
			if dc.NotNull {
				change = "SET NOT NULL"
				if dc.Backfill != "" {
					notNull = append(notNull, item{
						"backfill: " + dc.Name,
						"UPDATE " + q(cur.Name) + " SET " + q(c.Name) + " = (" + dc.Backfill + ") WHERE " + q(c.Name) + " IS NULL",
					})
				}
			}
			notNull = append(notNull, item{"", "ALTER TABLE " + q(cur.Name) + " ALTER COLUMN " + q(c.Name) + " " + change})
			changes = append(changes, "NOT NULL of "+dc.Name)
		}
	}
	for _, key := range added {
		c := des.Columns.Get(key)
		switch {
		case c.Generated == model.GeneratedStored:
			need("adds STORED column " + c.Name)
		case c.Default != nil && !isConstant(*c.Default):
			need("adds column " + c.Name + " with a non-constant DEFAULT")
		default:
			changes = append(changes, "adds column "+c.Name)
		}
	}

	if len(needs) > 0 {
		d.rebuild(cur, des, changes)
		return
	}

	// A CHECK or a FOREIGN KEY that uses a column must be dropped before the
	// column, and a new CHECK may use a new column. A generated column must be
	// dropped before the columns it reads.
	alter := "ALTER TABLE " + q(cur.Name) + " "
	for _, fk := range dropFKs {
		d.b.add(alterTables, removed, alter+"DROP CONSTRAINT "+q(fk.Name))
	}
	for _, c := range dropChecks {
		d.b.add(alterTables, removed, alter+"DROP CONSTRAINT "+q(c.Name))
	}
	dropped = inOrder(dropped, func(key, other string) bool {
		return readsColumn(cur.Columns.Get(other).GeneratedExpr, key)
	})
	for _, key := range dropped {
		name := cur.Columns.Get(key).Name
		d.b.add(alterTables, removed, alter+"DROP COLUMN "+q(name))
		d.b.dataLoss = append(d.b.dataLoss, "column "+cur.Name+"."+name)
		d.rechecks = true
		d.dependencies[model.Key(cur.Name)] = cur.Name + ", which drops a column"
	}
	if len(added) > 0 {
		defs := columnDefinitions(des.SQL)
		// A column is added after the new columns that its definition or its
		// backfill reads.
		added = inOrder(added, func(key, other string) bool {
			c := des.Columns.Get(key)
			return readsColumn(c.GeneratedExpr, other) || readsColumn(c.Backfill, other) ||
				slices.ContainsFunc(des.Checks, func(ch *model.Check) bool {
					return model.Key(ch.Column) == key && readsColumn(ch.Expr, other)
				})
		})
		for _, key := range added {
			c := des.Columns.Get(key)
			if c.Backfill == "" {
				d.b.add(alterTables, "", alter+"ADD COLUMN "+defs[key].SQL())
				continue
			}
			// A NOT NULL column is added without its NOT NULL, which the
			// existing rows would break before they are filled, and gets it
			// back once they are.
			def, notNull := withoutNotNull(defs[key])
			d.b.add(alterTables, "", alter+"ADD COLUMN "+def)
			d.b.add(alterTables, "backfill: "+c.Name, "UPDATE "+q(cur.Name)+" SET "+q(c.Name)+" = ("+c.Backfill+")")
			if notNull != "" {
				d.b.add(alterTables, "", alter+"ALTER COLUMN "+q(c.Name)+" SET "+notNull)
			}
		}
	}
	for _, it := range notNull {
		d.b.add(alterTables, it.comment, it.stmt)
	}
	for _, c := range addChecks {
		constraint := ""
		if c.Name != "" {
			constraint = "CONSTRAINT " + q(c.Name) + " "
		}
		d.b.add(alterTables, "", alter+"ADD "+constraint+"CHECK ("+c.Expr+")")
	}
}

// inOrder returns keys with each one after the others that it must follow, as
// after(key, other) reports, and otherwise in the order given. Keys that must
// follow each other have no right order, and the ALTER TABLE fails.
func inOrder(keys []string, after func(key, other string) bool) []string {
	var ordered []string
	seen := map[string]bool{}
	var visit func(key string)
	visit = func(key string) {
		if seen[key] {
			return
		}
		seen[key] = true
		for _, other := range keys {
			if after(key, other) {
				visit(other)
			}
		}
		ordered = append(ordered, key)
	}
	for _, key := range keys {
		visit(key)
	}
	return ordered
}

// readsColumn reports whether expr has the name of the column with the key.
// A function of the same name counts too.
func readsColumn(expr, key string) bool {
	return slices.ContainsFunc(statement(expr).Significant(), func(t parser.Token) bool {
		return t.Kind != parser.String && model.Key(t.Name()) == key
	})
}

// stringBecomesColumn reports whether expr, of the current schema, has a name
// in double quotes that is a column of des and not of cur. SQLite takes it for
// a string until the column is added and for the column from then on, so the
// same text changes its meaning, and what an index or a STORED column holds
// becomes wrong. The bytecode does not show it: both sides are compiled
// against the desired table.
func stringBecomesColumn(expr string, cur, des *model.Table) bool {
	return slices.ContainsFunc(statement(expr).Significant(), func(t parser.Token) bool {
		key := model.Key(t.Name())
		return t.Kind == parser.QuotedIdent && des.Columns.Has(key) && !cur.Columns.Has(key)
	})
}

// columnChanges lists what differs between two columns of table that ALTER
// TABLE cannot change. NOT NULL is not among them: ALTER COLUMN changes it.
// The DEFAULT and the generated expression are compared by their bytecode.
func (d *differ) columnChanges(a, b *model.Column, cur, des *model.Table) []string {
	var changes []string
	if !sqlEqual(a.Type, b.Type) {
		changes = append(changes, "type")
	}
	if (a.Default == nil) != (b.Default == nil) || a.Default != nil && !d.ex.sameExpr(*a.Default, *b.Default, "") {
		changes = append(changes, "DEFAULT")
	}
	if !parser.EqualFold(collation(a), collation(b)) {
		changes = append(changes, "COLLATE")
	}
	if a.Generated != b.Generated || a.Generated != model.NotGenerated && (!d.ex.sameExpr(a.GeneratedExpr, b.GeneratedExpr, des.Name) || stringBecomesColumn(a.GeneratedExpr, cur, des)) {
		changes = append(changes, "generated expression")
	}
	return changes
}

// isConstant reports whether ADD COLUMN accepts the DEFAULT on a table with
// rows: a literal, a signed number, NULL, TRUE, FALSE or a word, bare or in
// double quotes (SQLite takes it for a string), in any number of
// parentheses. sqlite3ValueFromExpr, which ADD COLUMN uses, can
// give a value for those and not for an expression, a function or
// CURRENT_TIME, CURRENT_DATE and CURRENT_TIMESTAMP.
func isConstant(dflt string) bool {
	tokens := statement(dflt).Significant()
	for len(tokens) >= 2 && tokens[0].IsPunct("(") && tokens[len(tokens)-1].IsPunct(")") {
		tokens = tokens[1 : len(tokens)-1]
	}
	if len(tokens) == 2 && (tokens[0].IsPunct("+") || tokens[0].IsPunct("-")) && tokens[1].Kind == parser.Number {
		return true
	}
	if len(tokens) != 1 {
		return false
	}
	switch t := tokens[0]; t.Kind {
	case parser.Number, parser.String, parser.Blob:
		return true
	case parser.QuotedIdent:
		return true
	case parser.Ident:
		return !t.IsKeyword("CURRENT_TIME") && !t.IsKeyword("CURRENT_DATE") && !t.IsKeyword("CURRENT_TIMESTAMP")
	}
	return false
}

// withoutNotNull returns the text of a column definition without its NOT
// NULL constraint, with the CONSTRAINT name and the ON CONFLICT clause that
// go with it, and that constraint as SET NOT NULL takes it: "NOT NULL" and
// any ON CONFLICT clause. It returns "" for the latter when the column has
// no NOT NULL.
func withoutNotNull(e parser.TableElement) (string, string) {
	tokens := e.Tokens
	var sig []int // indexes of the significant tokens outside parentheses
	depth := 0
	for i, t := range tokens {
		switch {
		case t.IsTrivia():
		case t.IsPunct("("):
			depth++
		case t.IsPunct(")"):
			depth--
		case depth == 0:
			sig = append(sig, i)
		}
	}
	tok := func(k int) parser.Token {
		if k < len(sig) {
			return tokens[sig[k]]
		}
		return parser.Token{}
	}
	for k := range sig {
		if !tok(k).IsKeyword("NOT") || !tok(k+1).IsKeyword("NULL") {
			continue
		}
		start, end := k, k+1
		if k >= 2 && tok(k-2).IsKeyword("CONSTRAINT") {
			start = k - 2
		}
		if tok(end+1).IsKeyword("ON") && tok(end+2).IsKeyword("CONFLICT") {
			end += 3
		}
		var clause []string
		for j := k; j <= end; j++ {
			clause = append(clause, tok(j).Text)
		}
		// Drop the tokens, and the whitespace before them.
		from, to := sig[start], sig[end]+1
		if from > 0 && tokens[from-1].Kind == parser.Space {
			from--
		}
		var b strings.Builder
		for _, t := range slices.Concat(tokens[:from], tokens[to:]) {
			b.WriteString(t.Text)
		}
		return b.String(), strings.Join(clause, " ")
	}
	return e.SQL(), ""
}

// columnDefinitions returns each column definition of a CREATE TABLE, keyed
// by the column's key. SQLite stores a CREATE TABLE ... AS SELECT as a CREATE
// TABLE with a list of columns, so every table has one.
func columnDefinitions(sql string) map[string]parser.TableElement {
	defs := map[string]parser.TableElement{}
	for _, e := range parser.TableElements(statement(sql)) {
		if e.Column != "" {
			defs[model.Key(e.Column)] = e
		}
	}
	return defs
}

func (d *differ) indexes() {
	for key, cur := range d.cur.Indexes.All() {
		des, ok := d.des.Indexes.GetOk(key)
		switch {
		case d.leftAlone(cur.Table) || ok && d.leftAlone(des.Table):
		case d.rebuilt[model.Key(cur.Table)]:
			// The index goes with the table.
		case !ok:
			// An index goes with its table when the table is dropped.
			if d.des.Tables.Has(model.Key(cur.Table)) {
				d.b.add(dropIndexes, removed, "DROP INDEX "+q(cur.Name))
			}
		case !d.ex.sameIndex(cur, des) || d.indexStringBecomesColumn(cur):
			d.b.add(dropIndexes, definitionChanged, "DROP INDEX "+q(cur.Name))
			d.b.add(createIndexes, "", des.SQL)
		}
	}
	for key, des := range d.des.Indexes.All() {
		if d.leftAlone(des.Table) {
			continue
		}
		if !d.cur.Indexes.Has(key) || d.rebuilt[model.Key(des.Table)] {
			d.b.add(createIndexes, "", des.SQL)
		}
	}
}

// indexStringBecomesColumn reports whether stringBecomesColumn holds for an
// expression or the WHERE of an index whose table is in both schemas.
func (d *differ) indexStringBecomesColumn(x *model.Index) bool {
	key := model.Key(x.Table)
	cur, des := d.cur.Tables.Get(key), d.des.Tables.Get(key)
	def := parser.ParseCreateIndex(statement(x.SQL))
	return slices.ContainsFunc(append(def.Exprs, def.Where), func(expr string) bool {
		return stringBecomesColumn(expr, cur, des)
	})
}

func (d *differ) views() {
	var kept []string
	for key, cur := range d.cur.Views.All() {
		des, ok := d.des.Views.GetOk(key)
		switch {
		case d.exclude(cur.Name):
		case ok && des.Ignored:
		case !ok:
			d.b.add(dropViewsAndTriggers, removed, "DROP VIEW "+q(cur.Name))
		case !d.ex.sameView(cur, des):
			d.recreateView(key, definitionChanged)
		default:
			kept = append(kept, key)
		}
	}
	// A kept view that names a table dropping a column, or a view created
	// again, is created again too, until no more views are added.
	for d.rechecks {
		before := len(kept)
		kept = slices.DeleteFunc(kept, func(key string) bool {
			reason := d.dependency(d.cur.Views.Get(key).SQL)
			if reason != "" {
				d.recreateView(key, dependsOn(reason))
			}
			return reason != ""
		})
		if len(kept) == before {
			break
		}
	}
	for key, des := range d.des.Views.All() {
		if !d.cur.Views.Has(key) && !des.Ignored && !d.exclude(des.Name) {
			d.b.add(createViews, "", des.SQL)
		}
	}
}

func (d *differ) recreateView(key, comment string) {
	cur, des := d.cur.Views.Get(key), d.des.Views.Get(key)
	d.b.add(dropViewsAndTriggers, comment, "DROP VIEW "+q(cur.Name))
	d.b.add(createViews, "", des.SQL)
	d.recreatedViews[key] = true
	d.dependencies[key] = cur.Name + ", which is created again"
}

func (d *differ) triggers() {
	for key, cur := range d.cur.Triggers.All() {
		des, ok := d.des.Triggers.GetOk(key)
		if d.leftAlone(cur.Table) || ok && d.leftAlone(des.Table) {
			continue
		}
		table := model.Key(cur.Table)
		// The DROP VIEW of a view created again drops its triggers, and so
		// does the DROP TABLE of a table that is dropped or rebuilt.
		dropped := d.recreatedViews[table] || d.rebuilt[table] || !d.des.Tables.Has(table) && !d.des.Views.Has(table)
		switch {
		case !ok:
			if !dropped {
				d.b.add(dropViewsAndTriggers, removed, "DROP TRIGGER "+q(cur.Name))
			}
		case !sqlEqual(cur.SQL, des.SQL):
			if !dropped {
				d.b.add(dropViewsAndTriggers, definitionChanged, "DROP TRIGGER "+q(cur.Name))
			}
			d.b.add(createTriggers, "", des.SQL)
		case dropped:
			d.b.add(createTriggers, "", des.SQL)
		case d.rechecks:
			if reason := d.dependency(cur.SQL); reason != "" {
				d.b.add(dropViewsAndTriggers, dependsOn(reason), "DROP TRIGGER "+q(cur.Name))
				d.b.add(createTriggers, "", des.SQL)
			}
		}
	}
	for key, des := range d.des.Triggers.All() {
		if !d.cur.Triggers.Has(key) && !d.leftAlone(des.Table) {
			d.b.add(createTriggers, "", des.SQL)
		}
	}
}

func dependsOn(reason string) string {
	return "drop and create: depends on " + reason
}

// dependency returns the reason in dependencies for the first name in sql
// that is there, or "". The check is conservative: a name that stands for
// something else, such as a column, counts too, and costs only a view or a
// trigger created again.
func (d *differ) dependency(sql string) string {
	for _, t := range statement(sql).Significant() {
		if reason, ok := d.dependencies[model.Key(t.Name())]; ok && t.Name() != "" {
			return reason
		}
	}
	return ""
}

// statement tokenizes SQL that SQLite has already accepted, so it does not
// fail.
func statement(sql string) parser.Statement {
	tokens, _ := parser.Tokenize(sql)
	return parser.Statement{Tokens: tokens}
}

func sqlEqual(a, b string) bool {
	return parser.TokensEqual(statement(a).Tokens, statement(b).Tokens)
}

// collation returns the collation of a column. A column without COLLATE uses
// BINARY, so writing COLLATE BINARY changes nothing.
func collation(c *model.Column) string {
	if c.Collation == "" {
		return "BINARY"
	}
	return c.Collation
}

func indexColumnsEqual(a, b []*model.IndexColumn) bool {
	return slices.EqualFunc(a, b, func(x, y *model.IndexColumn) bool {
		return parser.EqualFold(x.Name, y.Name) && x.Desc == y.Desc && parser.EqualFold(x.Collation, y.Collation)
	})
}

// uniquesEqual compares the UNIQUE constraints regardless of their order.
func uniquesEqual(a, b []*model.Unique) bool {
	return sameElements(a, b, func(x, y *model.Unique) bool { return indexColumnsEqual(x.Columns, y.Columns) })
}

// sameElements reports whether a and b hold the same elements, each as many
// times, in any order.
func sameElements[T any](a, b []T, eq func(T, T) bool) bool {
	aOnly, bOnly := unmatched(a, b, eq)
	return len(aOnly) == 0 && len(bOnly) == 0
}

// unmatched pairs up the elements of a and b that are equal, in any order,
// and returns those of each that are left.
func unmatched[T any](a, b []T, eq func(T, T) bool) (aOnly, bOnly []T) {
	bOnly = slices.Clone(b)
	for _, x := range a {
		i := slices.IndexFunc(bOnly, func(y T) bool { return eq(x, y) })
		if i < 0 {
			aOnly = append(aOnly, x)
			continue
		}
		bOnly = slices.Delete(bOnly, i, i+1)
	}
	return aOnly, bOnly
}

func foreignKeyEqual(a, b *model.ForeignKey) bool {
	return namesEqual(a.Columns, b.Columns) &&
		parser.EqualFold(a.RefTable, b.RefTable) &&
		namesEqual(a.RefColumns, b.RefColumns) &&
		a.OnUpdate == b.OnUpdate &&
		a.OnDelete == b.OnDelete &&
		a.Deferred == b.Deferred
}

func namesEqual(a, b []string) bool {
	return slices.EqualFunc(a, b, parser.EqualFold)
}
