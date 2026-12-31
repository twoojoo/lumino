package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/sqlbase"
)

type catalog struct {
	db *sql.DB
	d  *dialect
}

func (c *catalog) Catalogs(ctx context.Context) ([]string, error) { return nil, db.ErrNotSupported }

func (c *catalog) Schemas(ctx context.Context, _ string) ([]db.Schema, error) {
	recs, err := sqlbase.Recs(ctx, c.db, `
SELECT s.name, CASE WHEN s.name IN ('sys','INFORMATION_SCHEMA','guest') THEN 1 ELSE 0 END AS system,
       CASE WHEN s.name = SCHEMA_NAME() THEN 1 ELSE 0 END AS cur
FROM sys.schemas s
WHERE s.schema_id < 16384 OR s.schema_id > 16399
ORDER BY 2, s.name`)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]db.Schema, len(recs))
	for i, r := range recs {
		out[i] = db.Schema{Name: r["name"], System: r.Bool("system"), Current: r.Bool("cur")}
	}
	return out, nil
}

var objTypes = map[string]db.ObjectType{"U": db.ObjTable, "V": db.ObjView, "P": db.ObjProcedure, "FN": db.ObjFunction,
	"IF": db.ObjFunction, "TF": db.ObjFunction, "SO": db.ObjSequence}

func (c *catalog) Objects(ctx context.Context, schema db.ObjectRef, types ...db.ObjectType) ([]db.Object, error) {
	recs, err := sqlbase.Recs(ctx, c.db, `
SELECT o.name, RTRIM(o.type) AS type, COALESCE(CAST(ep.value AS nvarchar(4000)), '') AS comment,
       COALESCE((SELECT SUM(p.rows) FROM sys.partitions p WHERE p.object_id = o.object_id AND p.index_id IN (0, 1)), -1) AS est
FROM sys.objects o
LEFT JOIN sys.extended_properties ep ON ep.major_id = o.object_id AND ep.minor_id = 0 AND ep.class = 1 AND ep.name = 'MS_Description'
WHERE o.schema_id = SCHEMA_ID(@p1) AND o.type IN ('U','V','P','FN','IF','TF','SO') AND o.is_ms_shipped = 0
ORDER BY o.name`, schema.Schema)
	if err != nil {
		return nil, mapError(err)
	}
	var out []db.Object
	for _, r := range recs {
		t := objTypes[r["type"]]
		if !sqlbase.Wants(types, t) {
			continue
		}
		o := db.Object{Ref: db.ObjectRef{Schema: schema.Schema, Name: r["name"], Type: t}, Comment: r["comment"]}
		if t == db.ObjTable && r.Int("est") >= 0 {
			o.Extra = fmt.Sprintf("%d rows", r.Int("est"))
		}
		out = append(out, o)
	}
	return out, nil
}

func (c *catalog) objectID(ctx context.Context, ref db.ObjectRef) (string, error) {
	id, err := sqlbase.One(ctx, c.db, "SELECT OBJECT_ID(@p1)", c.d.QuoteAlways(ref.Schema)+"."+c.d.QuoteAlways(ref.Name))
	if err != nil {
		return "", mapError(err)
	}
	if id == "" {
		return "", fmt.Errorf("%s not found", ref)
	}
	return id, nil
}

// typeSQL renders a column type like SSMS does.
func typeSQL(r sqlbase.Rec) string {
	t := r["type"]
	ml := r.Int("max_length")
	switch t {
	case "varchar", "char", "varbinary", "binary":
		if ml == -1 {
			return t + "(max)"
		}
		return fmt.Sprintf("%s(%d)", t, ml)
	case "nvarchar", "nchar":
		if ml == -1 {
			return t + "(max)"
		}
		return fmt.Sprintf("%s(%d)", t, ml/2)
	case "decimal", "numeric":
		return fmt.Sprintf("%s(%d,%d)", t, r.Int("precision"), r.Int("scale"))
	case "datetime2", "time", "datetimeoffset":
		return fmt.Sprintf("%s(%d)", t, r.Int("scale"))
	case "float":
		if p := r.Int("precision"); p != 53 {
			return fmt.Sprintf("float(%d)", p)
		}
	case "vector":
		// an 8-byte header and float32 elements (float16 is a preview)
		if ml > 8 {
			return fmt.Sprintf("vector(%d)", (ml-8)/4)
		}
	}
	return t
}

var fkAction = map[string]string{"NO_ACTION": "NO ACTION", "CASCADE": "CASCADE", "SET_NULL": "SET NULL", "SET_DEFAULT": "SET DEFAULT"}

func (c *catalog) Table(ctx context.Context, ref db.ObjectRef) (*db.TableInfo, error) {
	id, err := c.objectID(ctx, ref)
	if err != nil {
		return nil, err
	}
	t := &db.TableInfo{Ref: ref, RowEstimate: -1}
	cols, err := sqlbase.Recs(ctx, c.db, `
SELECT c.name, COALESCE(TYPE_NAME(bt.user_type_id), ty.name) AS type, c.max_length,
       CASE WHEN bt.user_type_id IS NULL THEN '' ELSE SCHEMA_NAME(ty.schema_id) END AS aliasschema, ty.name AS alias, c.precision, c.scale, c.is_nullable,
       c.is_identity, COALESCE(dc.definition, '') AS def, COALESCE(cc.definition, '') AS gen,
       COALESCE(CAST(ic.seed_value AS nvarchar(40)), '') AS seed, COALESCE(CAST(ic.increment_value AS nvarchar(40)), '') AS incr,
       COALESCE(CAST(ep.value AS nvarchar(4000)), '') AS comment, COALESCE(dc.name, '') AS defname
FROM sys.columns c
JOIN sys.types ty ON ty.user_type_id = c.user_type_id
LEFT JOIN sys.types bt ON ty.is_user_defined = 1 AND ty.is_assembly_type = 0 AND bt.user_type_id = ty.system_type_id
LEFT JOIN sys.default_constraints dc ON dc.object_id = c.default_object_id
LEFT JOIN sys.computed_columns cc ON cc.object_id = c.object_id AND cc.column_id = c.column_id
LEFT JOIN sys.identity_columns ic ON ic.object_id = c.object_id AND ic.column_id = c.column_id
LEFT JOIN sys.extended_properties ep ON ep.major_id = c.object_id AND ep.minor_id = c.column_id AND ep.class = 1 AND ep.name = 'MS_Description'
WHERE c.object_id = @p1 ORDER BY c.column_id`, id)
	if err != nil {
		return nil, mapError(err)
	}
	for _, r := range cols {
		typ := typeSQL(r)
		if r["aliasschema"] != "" { // CREATE TYPE … FROM: its kind is the base type's
			typ = c.d.Qualified(db.ObjectRef{Schema: r["aliasschema"], Name: r["alias"]})
		}
		tc := db.TableColumn{Name: r["name"], Type: typ, Kind: KindOf(r["type"]), Nullable: r.Bool("is_nullable"),
			Default: r["def"], HasDefault: r["def"] != "", AutoIncr: r.Bool("is_identity"), Generated: r["gen"], Comment: r["comment"]}
		if tc.AutoIncr {
			tc.Type = fmt.Sprintf("%s IDENTITY(%s,%s)", typ, r["seed"], r["incr"])
		}
		t.Columns = append(t.Columns, tc)
	}
	idx, err := sqlbase.Recs(ctx, c.db, `
SELECT i.name, i.is_unique, i.is_primary_key, i.is_unique_constraint, i.type_desc, COALESCE(i.filter_definition, '') AS filter,
       col.name AS col, ic.key_ordinal, ic.is_descending_key
FROM sys.indexes i
JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id AND ic.is_included_column = 0
JOIN sys.columns col ON col.object_id = ic.object_id AND col.column_id = ic.column_id
WHERE i.object_id = @p1 AND i.type > 0
ORDER BY i.is_primary_key DESC, i.name, ic.key_ordinal`, id)
	if err != nil {
		return nil, mapError(err)
	}
	var cur *db.Index
	for _, r := range idx {
		if cur == nil || cur.Name != r["name"] {
			t.Indexes = append(t.Indexes, db.Index{Name: r["name"], Unique: r.Bool("is_unique"), Primary: r.Bool("is_primary_key"),
				Method: strings.ToLower(r["type_desc"]), Where: r["filter"]})
			cur = &t.Indexes[len(t.Indexes)-1]
			if r.Bool("is_unique_constraint") {
				defer func(name string) {
					for _, ix := range t.Indexes {
						if ix.Name == name {
							t.Constraints = append(t.Constraints, db.Constraint{Name: name, Type: "UNIQUE", Columns: ix.Columns})
						}
					}
				}(r["name"])
			}
		}
		col := r["col"]
		cur.Columns = append(cur.Columns, col)
		if cur.Primary {
			t.PrimaryKey = append(t.PrimaryKey, col)
		}
	}
	for i, pk := range t.PrimaryKey {
		for j := range t.Columns {
			if t.Columns[j].Name == pk {
				t.Columns[j].PrimaryKeyNo = i + 1
			}
		}
	}
	fks, err := sqlbase.Recs(ctx, c.db, `
SELECT fk.name, pc.name AS col, SCHEMA_NAME(rt.schema_id) AS rschema, rt.name AS rtable, rc.name AS rcol,
       fk.update_referential_action_desc AS upd, fk.delete_referential_action_desc AS del
FROM sys.foreign_keys fk
JOIN sys.foreign_key_columns fkc ON fkc.constraint_object_id = fk.object_id
JOIN sys.columns pc ON pc.object_id = fkc.parent_object_id AND pc.column_id = fkc.parent_column_id
JOIN sys.tables rt ON rt.object_id = fkc.referenced_object_id
JOIN sys.columns rc ON rc.object_id = fkc.referenced_object_id AND rc.column_id = fkc.referenced_column_id
WHERE fk.parent_object_id = @p1 ORDER BY fk.name, fkc.constraint_column_id`, id)
	if err != nil {
		return nil, mapError(err)
	}
	var fk *db.ForeignKey
	for _, r := range fks {
		if fk == nil || fk.Name != r["name"] {
			t.ForeignKeys = append(t.ForeignKeys, db.ForeignKey{Name: r["name"], OnUpdate: fkAction[r["upd"]], OnDelete: fkAction[r["del"]],
				RefTable: db.ObjectRef{Schema: r["rschema"], Name: r["rtable"], Type: db.ObjTable}})
			fk = &t.ForeignKeys[len(t.ForeignKeys)-1]
		}
		fk.Columns = append(fk.Columns, r["col"])
		fk.RefColumns = append(fk.RefColumns, r["rcol"])
	}
	chk, err := sqlbase.Recs(ctx, c.db, `SELECT name, definition FROM sys.check_constraints WHERE parent_object_id = @p1 ORDER BY name`, id)
	if err != nil {
		return nil, mapError(err)
	}
	for _, r := range chk {
		t.Constraints = append(t.Constraints, db.Constraint{Name: r["name"], Type: "CHECK", Definition: r["definition"]})
	}
	trg, err := sqlbase.Recs(ctx, c.db, `
SELECT t.name, OBJECT_DEFINITION(t.object_id) AS def, t.is_instead_of_trigger,
       STUFF((SELECT ', ' + te.type_desc FROM sys.trigger_events te WHERE te.object_id = t.object_id FOR XML PATH('')), 1, 2, '') AS events
FROM sys.triggers t WHERE t.parent_id = @p1 ORDER BY t.name`, id)
	if err != nil {
		return nil, mapError(err)
	}
	for _, r := range trg {
		tm := "AFTER"
		if r.Bool("is_instead_of_trigger") {
			tm = "INSTEAD OF"
		}
		t.Triggers = append(t.Triggers, db.Trigger{Name: r["name"], Timing: tm, Events: r["events"], Definition: r["def"]})
	}
	if v, err := sqlbase.One(ctx, c.db, `SELECT CAST(value AS nvarchar(4000)) FROM sys.extended_properties WHERE major_id = @p1 AND minor_id = 0 AND class = 1 AND name = 'MS_Description'`, id); err == nil {
		t.Comment = v
	}
	if n, err := sqlbase.One(ctx, c.db, `SELECT SUM(rows) FROM sys.partitions WHERE object_id = @p1 AND index_id IN (0, 1)`, id); err == nil && n != "" {
		fmt.Sscan(n, &t.RowEstimate)
	}
	return t, nil
}

func (c *catalog) DDL(ctx context.Context, ref db.ObjectRef) (string, error) {
	switch ref.Type {
	case db.ObjView, db.ObjProcedure, db.ObjFunction:
		id, err := c.objectID(ctx, ref)
		if err != nil {
			return "", err
		}
		def, err := sqlbase.One(ctx, c.db, "SELECT OBJECT_DEFINITION(@p1)", id)
		if err != nil {
			return "", mapError(err)
		}
		if def == "" {
			return "", fmt.Errorf("the definition of %s is not visible (encrypted or missing VIEW DEFINITION permission)", ref)
		}
		var b strings.Builder
		b.WriteString(strings.TrimSpace(def) + "\nGO\n")
		if ref.Type == db.ObjView {
			if err := c.triggersDDL(ctx, &b, id, ref); err != nil {
				return "", err
			}
		}
		return b.String(), nil
	case db.ObjSequence:
		recs, err := sqlbase.Recs(ctx, c.db, `
SELECT TYPE_NAME(user_type_id) AS type, CAST(start_value AS nvarchar(40)) AS start, CAST(increment AS nvarchar(40)) AS inc,
       CAST(minimum_value AS nvarchar(40)) AS minv, CAST(maximum_value AS nvarchar(40)) AS maxv, is_cycling
FROM sys.sequences WHERE object_id = OBJECT_ID(@p1)`, c.d.QuoteAlways(ref.Schema)+"."+c.d.QuoteAlways(ref.Name))
		if err != nil {
			return "", mapError(err)
		}
		if len(recs) == 0 {
			return "", fmt.Errorf("%s not found", ref)
		}
		r := recs[0]
		cyc := "NO CYCLE"
		if r.Bool("is_cycling") {
			cyc = "CYCLE"
		}
		return fmt.Sprintf("CREATE SEQUENCE %s AS %s START WITH %s INCREMENT BY %s MINVALUE %s MAXVALUE %s %s;\n",
			c.d.Qualified(ref), r["type"], r["start"], r["inc"], r["minv"], r["maxv"], cyc), nil
	}
	t, err := c.Table(ctx, ref)
	if err != nil {
		return "", err
	}
	q := c.d.Quote
	id, err := c.objectID(ctx, ref)
	if err != nil {
		return "", err
	}
	persisted := map[string]bool{}
	pc, err := sqlbase.Strings(ctx, c.db, `SELECT name FROM sys.computed_columns WHERE object_id = @p1 AND is_persisted = 1`, id)
	if err != nil {
		return "", mapError(err)
	}
	for _, n := range pc {
		persisted[n] = true
	}
	// collations other than the database's, and sparse columns
	colExtra := map[string]string{}
	ce, err := sqlbase.Recs(ctx, c.db, `
SELECT c.name, c.is_sparse, CASE WHEN t.is_user_defined = 0 AND c.collation_name <> CAST(DATABASEPROPERTYEX(DB_NAME(), 'Collation') AS sysname)
       THEN c.collation_name ELSE '' END AS coll
FROM sys.columns c JOIN sys.types t ON t.user_type_id = c.user_type_id WHERE c.object_id = @p1`, id)
	if err != nil {
		return "", mapError(err)
	}
	for _, r := range ce {
		if r["coll"] != "" {
			colExtra[r["name"]] += " COLLATE " + r["coll"]
		}
		if r.Bool("is_sparse") {
			colExtra[r["name"]] += " SPARSE"
		}
	}
	// index key columns with their direction, and included columns
	ixKeys, ixIncl := map[string][]string{}, map[string][]string{}
	ixc, err := sqlbase.Recs(ctx, c.db, `
SELECT i.name, col.name AS col, ic.is_descending_key AS descending, ic.is_included_column AS included
FROM sys.indexes i
JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
JOIN sys.columns col ON col.object_id = ic.object_id AND col.column_id = ic.column_id
WHERE i.object_id = @p1 AND i.type > 0
ORDER BY i.name, ic.is_included_column, ic.key_ordinal, ic.index_column_id`, id)
	if err != nil {
		return "", mapError(err)
	}
	for _, r := range ixc {
		if r.Bool("included") {
			ixIncl[r["name"]] = append(ixIncl[r["name"]], q(r["col"]))
			continue
		}
		k := q(r["col"])
		if r.Bool("descending") {
			k += " DESC"
		}
		ixKeys[r["name"]] = append(ixKeys[r["name"]], k)
	}
	// user-named default constraints (system-generated names are not kept)
	defNames := map[string]string{}
	dfs, err := sqlbase.Recs(ctx, c.db, `
SELECT c.name AS col, dc.name AS defname FROM sys.default_constraints dc
JOIN sys.columns c ON c.object_id = dc.parent_object_id AND c.column_id = dc.parent_column_id
WHERE dc.parent_object_id = @p1 AND dc.is_system_named = 0`, id)
	if err != nil {
		return "", mapError(err)
	}
	for _, r := range dfs {
		defNames[r["col"]] = r["defname"]
	}
	keys := func(ix db.Index) string {
		if k, ok := ixKeys[ix.Name]; ok {
			return strings.Join(k, ", ")
		}
		out := make([]string, len(ix.Columns))
		for i, x := range ix.Columns {
			out[i] = q(x)
		}
		return strings.Join(out, ", ")
	}
	temporal, err := c.temporal(ctx, id)
	if err != nil {
		return "", err
	}
	// options of the indexes made by constraints, and the disabled ones
	ixOpts := map[string]string{}
	var disabled []string
	ixs, err := sqlbase.Recs(ctx, c.db, `SELECT name, ignore_dup_key AS ign, is_disabled AS dis FROM sys.indexes
WHERE object_id = @p1 AND type > 0 AND is_hypothetical = 0 ORDER BY index_id DESC`, id)
	if err != nil {
		return "", mapError(err)
	}
	for _, r := range ixs {
		if r.Bool("ign") {
			ixOpts[r["name"]] = " WITH (IGNORE_DUP_KEY = ON)"
		}
		if r.Bool("dis") {
			disabled = append(disabled, r["name"])
		}
	}
	var defs []string
	for _, col := range t.Columns {
		if col.Generated != "" {
			s := "    " + q(col.Name) + " AS " + col.Generated
			if persisted[col.Name] {
				s += " PERSISTED"
				if !col.Nullable {
					s += " NOT NULL"
				}
			}
			defs = append(defs, s)
			continue
		}
		s := "    " + q(col.Name) + " " + col.Type + colExtra[col.Name] + temporal.columns[col.Name]
		if !col.Nullable {
			s += " NOT NULL"
		} else {
			s += " NULL"
		}
		if col.HasDefault {
			if n := defNames[col.Name]; n != "" {
				s += " CONSTRAINT " + q(n)
			}
			s += " DEFAULT " + col.Default
		}
		defs = append(defs, s)
	}
	list := func(cols []string) string {
		out := make([]string, len(cols))
		for i, x := range cols {
			out[i] = q(x)
		}
		return strings.Join(out, ", ")
	}
	for _, ix := range t.Indexes {
		switch {
		case ix.Primary:
			defs = append(defs, fmt.Sprintf("    CONSTRAINT %s PRIMARY KEY %s (%s)%s", q(ix.Name), strings.ToUpper(ix.Method), keys(ix), ixOpts[ix.Name]))
		case isConstraint(t, ix.Name):
			defs = append(defs, fmt.Sprintf("    CONSTRAINT %s UNIQUE %s (%s)%s", q(ix.Name), strings.ToUpper(ix.Method), keys(ix), ixOpts[ix.Name]))
		}
	}
	after, err := c.indexDDL(ctx, id, ref, ixKeys, ixIncl, ixOpts)
	if err != nil {
		return "", err
	}
	for _, ch := range t.Constraints {
		if ch.Type == "CHECK" {
			defs = append(defs, fmt.Sprintf("    CONSTRAINT %s CHECK %s", q(ch.Name), ch.Definition))
		}
	}
	for _, fk := range t.ForeignKeys {
		s := fmt.Sprintf("    CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s (%s)", q(fk.Name), list(fk.Columns), c.d.Qualified(fk.RefTable), list(fk.RefColumns))
		if fk.OnUpdate != "" && fk.OnUpdate != "NO ACTION" {
			s += " ON UPDATE " + fk.OnUpdate
		}
		if fk.OnDelete != "" && fk.OnDelete != "NO ACTION" {
			s += " ON DELETE " + fk.OnDelete
		}
		defs = append(defs, s)
	}
	if temporal.period != "" {
		defs = append(defs, "    "+temporal.period)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s (\n%s\n)%s;\n", c.d.Qualified(ref), strings.Join(defs, ",\n"), temporal.with)
	for _, s := range after {
		b.WriteString("\n" + s + "\n")
	}
	off, err := sqlbase.Strings(ctx, c.db, `
SELECT name FROM sys.foreign_keys WHERE parent_object_id = @p1 AND is_disabled = 1
UNION ALL SELECT name FROM sys.check_constraints WHERE parent_object_id = @p1 AND is_disabled = 1 ORDER BY name`, id)
	if err != nil {
		return "", mapError(err)
	}
	for _, n := range off {
		fmt.Fprintf(&b, "\nALTER TABLE %s NOCHECK CONSTRAINT %s;\n", c.d.Qualified(ref), q(n))
	}
	for _, n := range disabled {
		fmt.Fprintf(&b, "\nALTER INDEX %s ON %s DISABLE;\n", q(n), c.d.Qualified(ref))
	}
	if err := c.triggersDDL(ctx, &b, id, ref); err != nil {
		return "", err
	}
	return b.String(), nil
}

// temporalDDL is what makes a table temporal.
type temporalDDL struct {
	columns map[string]string // GENERATED ALWAYS AS ROW START…
	period  string
	with    string // system versioning, with its history table
}

func (c *catalog) temporal(ctx context.Context, id string) (t temporalDDL, err error) {
	// the columns of the catalog came with SQL Server 2016, retention with 2017
	if v, err := sqlbase.One(ctx, c.db, "SELECT COALESCE(COL_LENGTH('sys.tables', 'temporal_type'), 0)"); err != nil || v == "0" {
		return t, mapError(err)
	}
	cols, err := sqlbase.Recs(ctx, c.db, `
SELECT c.name, c.generated_always_type AS gen, c.is_hidden AS hidden FROM sys.periods p
JOIN sys.columns c ON c.object_id = p.object_id AND c.column_id IN (p.start_column_id, p.end_column_id)
WHERE p.object_id = @p1 ORDER BY c.generated_always_type`, id)
	if err != nil || len(cols) != 2 {
		return t, mapError(err)
	}
	t.columns = map[string]string{}
	for i, r := range cols {
		s := " GENERATED ALWAYS AS ROW " + []string{"START", "END"}[i]
		if r.Bool("hidden") {
			s += " HIDDEN"
		}
		t.columns[r["name"]] = s
	}
	t.period = fmt.Sprintf("PERIOD FOR SYSTEM_TIME (%s, %s)", c.d.Quote(cols[0]["name"]), c.d.Quote(cols[1]["name"]))
	retention := "'' AS n, '' AS unit"
	if v, err := sqlbase.One(ctx, c.db, "SELECT COALESCE(COL_LENGTH('sys.tables', 'history_retention_period'), 0)"); err != nil {
		return t, mapError(err)
	} else if v != "0" {
		retention = "COALESCE(CAST(t.history_retention_period AS varchar(20)), '') AS n, COALESCE(t.history_retention_period_unit_desc, '') AS unit"
	}
	hist, err := sqlbase.Recs(ctx, c.db, `
SELECT SCHEMA_NAME(h.schema_id) AS hschema, h.name AS hname, `+retention+`
FROM sys.tables t JOIN sys.tables h ON h.object_id = t.history_table_id WHERE t.object_id = @p1 AND t.temporal_type = 2`, id)
	if err != nil {
		return t, mapError(err)
	}
	for _, r := range hist {
		t.with = "\nWITH (SYSTEM_VERSIONING = ON (HISTORY_TABLE = " + c.d.Qualified(db.ObjectRef{Schema: r["hschema"], Name: r["hname"]})
		if r["n"] != "" && r["n"] != "-1" && r["unit"] != "" {
			t.with += ", HISTORY_RETENTION_PERIOD = " + r["n"] + " " + r["unit"]
		}
		t.with += "))"
	}
	return t, nil
}

// triggersDDL appends the triggers of a table or view, each in its batch.
func (c *catalog) triggersDDL(ctx context.Context, b *strings.Builder, id string, ref db.ObjectRef) error {
	recs, err := sqlbase.Recs(ctx, c.db, `
SELECT name, OBJECT_DEFINITION(object_id) AS def, is_disabled FROM sys.triggers WHERE parent_id = @p1 ORDER BY name`, id)
	if err != nil {
		return mapError(err)
	}
	for _, r := range recs {
		if r["def"] == "" {
			fmt.Fprintf(b, "-- trigger %s: its definition is not visible\n", c.d.Quote(r["name"]))
			continue
		}
		b.WriteString("GO\n" + strings.TrimSpace(r["def"]) + "\nGO\n")
		if r.Bool("is_disabled") {
			fmt.Fprintf(b, "DISABLE TRIGGER %s ON %s;\n", c.d.Qualified(db.ObjectRef{Schema: ref.Schema, Name: r["name"]}), c.d.Qualified(ref))
		}
	}
	return nil
}

// indexDDL scripts the indexes that are not PRIMARY KEY / UNIQUE constraints,
// by kind: rowstore, columnstore, XML (primary before secondary) and spatial.
func (c *catalog) indexDDL(ctx context.Context, id string, ref db.ObjectRef, ixKeys, ixIncl map[string][]string, ixOpts map[string]string) ([]string, error) {
	q := c.d.Quote
	recs, err := sqlbase.Recs(ctx, c.db, `
SELECT i.name, i.type, i.type_desc, i.is_unique, COALESCE(i.filter_definition, '') AS filter,
       COALESCE(xi.secondary_type_desc, '') AS xml_secondary, COALESCE(px.name, '') AS xml_primary,
       COALESCE(si.tessellation_scheme, '') AS scheme,
       COALESCE(CAST(st.bounding_box_xmin AS nvarchar(60)), '') AS xmin, COALESCE(CAST(st.bounding_box_ymin AS nvarchar(60)), '') AS ymin,
       COALESCE(CAST(st.bounding_box_xmax AS nvarchar(60)), '') AS xmax, COALESCE(CAST(st.bounding_box_ymax AS nvarchar(60)), '') AS ymax,
       COALESCE(st.level_1_grid_desc, '') AS g1, COALESCE(st.level_2_grid_desc, '') AS g2,
       COALESCE(st.level_3_grid_desc, '') AS g3, COALESCE(st.level_4_grid_desc, '') AS g4,
       COALESCE(CAST(st.cells_per_object AS nvarchar(20)), '') AS cells
FROM sys.indexes i
LEFT JOIN sys.xml_indexes xi ON xi.object_id = i.object_id AND xi.index_id = i.index_id
LEFT JOIN sys.indexes px ON px.object_id = i.object_id AND px.index_id = xi.using_xml_index_id
LEFT JOIN sys.spatial_indexes si ON si.object_id = i.object_id AND si.index_id = i.index_id
LEFT JOIN sys.spatial_index_tessellations st ON st.object_id = i.object_id AND st.index_id = i.index_id
WHERE i.object_id = @p1 AND i.type > 0 AND i.is_primary_key = 0 AND i.is_unique_constraint = 0
ORDER BY CASE WHEN xi.using_xml_index_id IS NOT NULL THEN 1 ELSE 0 END, i.name`, id)
	if err != nil {
		return nil, mapError(err)
	}
	tbl := c.d.Qualified(ref)
	cols := func(name string) string {
		k := ixKeys[name]
		if len(k) == 0 {
			k = ixIncl[name]
		}
		return strings.Join(k, ", ")
	}
	var out []string
	for _, r := range recs {
		name := r["name"]
		var s string
		switch r["type"] {
		case "1", "2": // rowstore
			u := ""
			if r.Bool("is_unique") {
				u = "UNIQUE "
			}
			s = fmt.Sprintf("CREATE %s%s INDEX %s ON %s (%s)", u, r["type_desc"], q(name), tbl, cols(name))
			if r["type"] == "2" {
				if inc := ixIncl[name]; len(inc) > 0 {
					s += " INCLUDE (" + strings.Join(inc, ", ") + ")"
				}
			}
			if r["filter"] != "" {
				s += " WHERE " + r["filter"]
			}
			s += ixOpts[name]
		case "5": // clustered columnstore: no column list
			s = fmt.Sprintf("CREATE CLUSTERED COLUMNSTORE INDEX %s ON %s", q(name), tbl)
		case "6":
			s = fmt.Sprintf("CREATE NONCLUSTERED COLUMNSTORE INDEX %s ON %s (%s)", q(name), tbl, cols(name))
			if r["filter"] != "" {
				s += " WHERE " + r["filter"]
			}
		case "3":
			if r["xml_primary"] == "" {
				s = fmt.Sprintf("CREATE PRIMARY XML INDEX %s ON %s (%s)", q(name), tbl, cols(name))
			} else if r["xml_secondary"] != "" {
				s = fmt.Sprintf("CREATE XML INDEX %s ON %s (%s) USING XML INDEX %s FOR %s", q(name), tbl, cols(name),
					q(r["xml_primary"]), r["xml_secondary"])
			}
		case "4":
			if r["scheme"] == "" {
				break
			}
			s = fmt.Sprintf("CREATE SPATIAL INDEX %s ON %s (%s) USING %s", q(name), tbl, cols(name), r["scheme"])
			var with []string
			if strings.HasPrefix(r["scheme"], "GEOMETRY") && r["xmin"] != "" {
				with = append(with, fmt.Sprintf("BOUNDING_BOX = (%s, %s, %s, %s)", r["xmin"], r["ymin"], r["xmax"], r["ymax"]))
			}
			if !strings.HasSuffix(r["scheme"], "_AUTO_GRID") && r["g1"] != "" {
				with = append(with, fmt.Sprintf("GRIDS = (LEVEL_1 = %s, LEVEL_2 = %s, LEVEL_3 = %s, LEVEL_4 = %s)", r["g1"], r["g2"], r["g3"], r["g4"]))
			}
			if r["cells"] != "" {
				with = append(with, "CELLS_PER_OBJECT = "+r["cells"])
			}
			if len(with) > 0 {
				s += " WITH (" + strings.Join(with, ", ") + ")"
			}
		}
		if r["type"] == "9" { // JSON (SQL Server 2025)
			s, err = c.jsonIndexDDL(ctx, id, name, tbl, cols(name))
			if err != nil {
				return nil, err
			}
		}
		if s == "" {
			out = append(out, fmt.Sprintf("-- %s index %s not scripted", strings.ToLower(r["type_desc"]), q(name)))
			continue
		}
		out = append(out, s+";")
	}
	return out, nil
}

func isConstraint(t *db.TableInfo, name string) bool {
	for _, c := range t.Constraints {
		if c.Type == "UNIQUE" && c.Name == name {
			return true
		}
	}
	return false
}

func (c *catalog) Completion(ctx context.Context, schema db.ObjectRef) (map[string][]string, error) {
	recs, err := sqlbase.Recs(ctx, c.db, `
SELECT o.name AS t, c.name AS c FROM sys.objects o JOIN sys.columns c ON c.object_id = o.object_id
WHERE o.schema_id = SCHEMA_ID(@p1) AND o.type IN ('U','V') ORDER BY o.name, c.column_id`, schema.Schema)
	if err != nil {
		return nil, mapError(err)
	}
	return sqlbase.GroupCompletion(recs, "t", "c"), nil
}

// jsonIndexDDL scripts a JSON index with its paths.
func (c *catalog) jsonIndexDDL(ctx context.Context, id, name, tbl, col string) (string, error) {
	recs, err := sqlbase.Recs(ctx, c.db, `
SELECT COALESCE(p.path, '') AS path, ji.optimize_for_array_search AS arr,
       (SELECT TOP 1 c.name FROM sys.index_columns ic JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
        WHERE ic.object_id = ji.object_id AND ic.index_id = ji.index_id) AS col
FROM sys.json_indexes ji
LEFT JOIN sys.json_index_paths p ON p.object_id = ji.object_id AND p.index_id = ji.index_id
WHERE ji.object_id = @p1 AND ji.name = @p2
ORDER BY p.path`, id, name)
	if err != nil {
		return "", mapError(err)
	}
	if len(recs) == 0 {
		return "", nil
	}
	if col == "" {
		col = c.d.Quote(recs[0]["col"])
	}
	var paths []string
	for _, r := range recs {
		if r["path"] != "" {
			paths = append(paths, c.d.QuoteString(r["path"]))
		}
	}
	s := fmt.Sprintf("CREATE JSON INDEX %s ON %s (%s)", c.d.Quote(name), tbl, col)
	if len(paths) > 0 {
		s += " FOR (" + strings.Join(paths, ", ") + ")"
	}
	if recs[0].Bool("arr") {
		s += " WITH (OPTIMIZE_FOR_ARRAY_SEARCH = ON)"
	}
	return s, nil
}
