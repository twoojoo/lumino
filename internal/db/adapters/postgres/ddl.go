package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/sqlbase"
)

// sequence reads the options of a sequence.
func (c *Catalog) sequence(ctx context.Context, ref db.ObjectRef) (sqlbase.Rec, error) {
	recs, err := sqlbase.Recs(ctx, c.DB, `
SELECT data_type, start_value, min_value, max_value, increment_by, cycle, cache_size
FROM pg_catalog.pg_sequences WHERE schemaname = $1 AND sequencename = $2`, ref.Schema, ref.Name)
	if err != nil {
		return nil, MapError(err)
	}
	if len(recs) == 0 {
		return nil, fmt.Errorf("%s not found", ref)
	}
	return recs[0], nil
}

// identityOptions renders the sequence options of an identity column that
// differ from the defaults.
func identityOptions(r sqlbase.Rec) string {
	maxv := map[string]string{"smallint": "32767", "integer": "2147483647", "bigint": "9223372036854775807"}[r["data_type"]]
	minv := map[string]string{"smallint": "-32768", "integer": "-2147483648", "bigint": "-9223372036854775808"}[r["data_type"]]
	inc := r["increment_by"]
	defMin, defMax, defStart := "1", maxv, "1"
	if strings.HasPrefix(inc, "-") {
		defMin, defMax, defStart = minv, "-1", "-1"
	}
	var o []string
	if r["start_value"] != defStart {
		o = append(o, "START WITH "+r["start_value"])
	}
	if inc != "1" {
		o = append(o, "INCREMENT BY "+inc)
	}
	if r["min_value"] != defMin {
		o = append(o, "MINVALUE "+r["min_value"])
	}
	if defMax != "" && r["max_value"] != defMax {
		o = append(o, "MAXVALUE "+r["max_value"])
	}
	if r["cache_size"] != "1" && r["cache_size"] != "" {
		o = append(o, "CACHE "+r["cache_size"])
	}
	if r.Bool("cycle") {
		o = append(o, "CYCLE")
	}
	if len(o) == 0 {
		return ""
	}
	return " (" + strings.Join(o, " ") + ")"
}

// fdwOptions renders "key=value" option arrays (aggregated with \x1f) as an
// OPTIONS clause.
func (c *Catalog) fdwOptions(list string) string {
	if list == "" {
		return ""
	}
	var o []string
	for _, kv := range strings.Split(list, "\x1f") {
		k, v, _ := strings.Cut(kv, "=")
		o = append(o, c.D.Quote(k)+" "+c.D.QuoteString(v))
	}
	return " OPTIONS (" + strings.Join(o, ", ") + ")"
}

type ownedSeq struct {
	col, deptype string
	ref          db.ObjectRef
}

func (c *Catalog) tableDDL(ctx context.Context, ref db.ObjectRef) (string, error) {
	oid, err := c.oid(ctx, ref)
	if err != nil {
		return "", err
	}
	t, err := c.Table(ctx, ref)
	if err != nil {
		return "", err
	}
	rels, err := sqlbase.Recs(ctx, c.DB, `
SELECT c.relkind AS kind, c.relispartition AS ispart, c.relpersistence AS persistence,
       COALESCE(array_to_string(c.reloptions, E'\x1f'), '') AS opts,
       COALESCE((SELECT string_agg(pn.nspname || E'\x1e' || pc.relname, E'\x1f' ORDER BY i.inhseqno) FROM pg_catalog.pg_inherits i
                 JOIN pg_catalog.pg_class pc ON pc.oid = i.inhparent JOIN pg_catalog.pg_namespace pn ON pn.oid = pc.relnamespace
                 WHERE i.inhrelid = c.oid AND NOT c.relispartition), '') AS inherits,
       CASE WHEN c.relkind = 'p' THEN pg_catalog.pg_get_partkeydef(c.oid) ELSE '' END AS partkey,
       CASE WHEN c.relispartition THEN pg_catalog.pg_get_expr(c.relpartbound, c.oid) ELSE '' END AS bound,
       COALESCE((SELECT pn.nspname || E'\x1f' || pc.relname FROM pg_catalog.pg_inherits i
                 JOIN pg_catalog.pg_class pc ON pc.oid = i.inhparent JOIN pg_catalog.pg_namespace pn ON pn.oid = pc.relnamespace
                 WHERE i.inhrelid = c.oid AND c.relispartition), '') AS parent,
       COALESCE((SELECT s.srvname FROM pg_catalog.pg_foreign_table ft JOIN pg_catalog.pg_foreign_server s ON s.oid = ft.ftserver
                 WHERE ft.ftrelid = c.oid), '') AS server,
       COALESCE((SELECT array_to_string(ft.ftoptions, E'\x1f') FROM pg_catalog.pg_foreign_table ft WHERE ft.ftrelid = c.oid), '') AS ftopts
FROM pg_catalog.pg_class c WHERE c.oid = $1`, oid)
	if err != nil {
		return "", MapError(err)
	}
	if len(rels) != 1 {
		return "", fmt.Errorf("%s not found", ref)
	}
	rel := rels[0]
	foreign := rel["kind"] == "f"

	// sequences owned by columns: serial ('a') and identity ('i')
	seqRecs, err := sqlbase.Recs(ctx, c.DB, `
SELECT a.attname AS col, d.deptype AS dt, sn.nspname AS sschema, s.relname AS sname
FROM pg_catalog.pg_depend d
JOIN pg_catalog.pg_class s ON s.oid = d.objid AND s.relkind = 'S'
JOIN pg_catalog.pg_namespace sn ON sn.oid = s.relnamespace
JOIN pg_catalog.pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.refclassid = 'pg_catalog.pg_class'::regclass
  AND d.refobjid = $1 AND d.deptype IN ('a','i')
ORDER BY a.attnum`, oid)
	if err != nil {
		return "", MapError(err)
	}
	var owned []ownedSeq
	identSeq := map[string]db.ObjectRef{}
	for _, r := range seqRecs {
		s := ownedSeq{col: r["col"], deptype: r["dt"], ref: db.ObjectRef{Schema: r["sschema"], Name: r["sname"], Type: db.ObjSequence}}
		if s.deptype == "i" {
			identSeq[s.col] = s.ref
		} else {
			owned = append(owned, s)
		}
	}
	extra, err := sqlbase.Recs(ctx, c.DB, `
SELECT a.attname AS name, a.attidentity AS ident, a.attislocal AS islocal,
       COALESCE(array_to_string(a.attfdwoptions, E'\x1f'), '') AS fdwopts,
       CASE WHEN a.attcollation <> 0 AND a.attcollation <> ty.typcollation
            THEN (SELECT CASE WHEN cn.nspname = 'pg_catalog' THEN '' ELSE quote_ident(cn.nspname) || '.' END || quote_ident(co.collname)
                  FROM pg_catalog.pg_collation co JOIN pg_catalog.pg_namespace cn ON cn.oid = co.collnamespace
                  WHERE co.oid = a.attcollation) ELSE '' END AS coll
FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_type ty ON ty.oid = a.atttypid
WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped`, oid)
	if err != nil {
		return "", MapError(err)
	}
	identKind, fdwOpts, collation, inherited := map[string]string{}, map[string]string{}, map[string]string{}, map[string]bool{}
	for _, r := range extra {
		identKind[r["name"]], fdwOpts[r["name"]], collation[r["name"]] = r["ident"], r["fdwopts"], r["coll"]
		inherited[r["name"]] = !r.Bool("islocal")
	}

	var b strings.Builder
	for _, s := range owned {
		sd, err := c.DDL(ctx, s.ref)
		if err != nil {
			return "", err
		}
		b.WriteString(sd + "\n")
	}

	if rel.Bool("ispart") && rel["parent"] != "" {
		ps, pn, _ := strings.Cut(rel["parent"], "\x1f")
		body, err := c.partitionBody(ctx, oid)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "CREATE TABLE %s PARTITION OF %s%s\n    %s", c.D.Qualified(ref),
			c.D.Qualified(db.ObjectRef{Schema: ps, Name: pn, Type: db.ObjTable}), body, rel["bound"])
		if rel["partkey"] != "" {
			b.WriteString("\n    PARTITION BY " + rel["partkey"])
		}
		b.WriteString(c.relOptions(rel["opts"]) + ";\n")
	} else {
		var defs []string
		for _, col := range t.Columns {
			if inherited[col.Name] && rel["inherits"] != "" {
				continue // comes from the INHERITS parents
			}
			s := "    " + c.D.Quote(col.Name) + " " + col.Type
			if foreign {
				s += c.fdwOptions(fdwOpts[col.Name])
			}
			if collation[col.Name] != "" {
				s += " COLLATE " + collation[col.Name]
			}
			switch ik := identKind[col.Name]; {
			case col.Generated != "":
				s += " GENERATED ALWAYS AS (" + col.Generated + ")"
				if col.Virtual {
					s += " VIRTUAL"
				} else {
					s += " STORED"
				}
			case ik == "a" || ik == "d":
				kw := "BY DEFAULT"
				if ik == "a" {
					kw = "ALWAYS"
				}
				s += " GENERATED " + kw + " AS IDENTITY"
				if sref, ok := identSeq[col.Name]; ok {
					if r, err := c.sequence(ctx, sref); err == nil {
						s += identityOptions(r)
					}
				}
			case col.AutoIncr && !strings.HasPrefix(col.Default, "nextval("):
				s += " GENERATED BY DEFAULT AS IDENTITY"
			case col.HasDefault:
				s += " DEFAULT " + col.Default
			}
			if !col.Nullable {
				s += " NOT NULL"
			}
			defs = append(defs, s)
		}
		cons, err := sqlbase.Recs(ctx, c.DB, `
SELECT con.conname AS name, pg_catalog.pg_get_constraintdef(con.oid, true) AS def
FROM pg_catalog.pg_constraint con WHERE con.conrelid = $1 AND con.contype IN ('p','u','c','f','x') AND con.conislocal
ORDER BY CASE con.contype WHEN 'p' THEN 0 WHEN 'u' THEN 1 WHEN 'c' THEN 2 WHEN 'x' THEN 3 ELSE 4 END, con.conname`, oid)
		if err != nil {
			return "", MapError(err)
		}
		for _, r := range cons {
			defs = append(defs, "    CONSTRAINT "+c.D.Quote(r["name"])+" "+r["def"])
		}
		kw := "CREATE TABLE"
		switch {
		case foreign:
			kw = "CREATE FOREIGN TABLE"
		case rel["persistence"] == "u":
			kw = "CREATE UNLOGGED TABLE"
		}
		fmt.Fprintf(&b, "%s %s (\n%s\n)", kw, c.D.Qualified(ref), strings.Join(defs, ",\n"))
		if rel["inherits"] != "" {
			var ps []string
			for _, p := range splitUnit(rel["inherits"]) {
				pschema, pname, _ := strings.Cut(p, "\x1e")
				ps = append(ps, c.D.Qualified(db.ObjectRef{Schema: pschema, Name: pname, Type: db.ObjTable}))
			}
			b.WriteString("\nINHERITS (" + strings.Join(ps, ", ") + ")")
		}
		if rel["partkey"] != "" {
			b.WriteString("\nPARTITION BY " + rel["partkey"])
		}
		if foreign {
			b.WriteString("\nSERVER " + c.D.Quote(rel["server"]) + c.fdwOptions(rel["ftopts"]))
		}
		b.WriteString(c.relOptions(rel["opts"]) + ";\n")
	}

	if err := c.ownIndexes(ctx, &b, oid); err != nil {
		return "", err
	}
	if err := c.triggersDDL(ctx, &b, oid, ref); err != nil {
		return "", err
	}
	if err := c.rowSecurityDDL(ctx, &b, oid, ref); err != nil {
		return "", err
	}
	if err := c.columnsDDL(ctx, &b, oid, ref); err != nil {
		return "", err
	}
	if err := c.rulesDDL(ctx, &b, oid, ref); err != nil {
		return "", err
	}
	for _, s := range owned {
		fmt.Fprintf(&b, "\nALTER SEQUENCE %s OWNED BY %s.%s;\n", c.D.Qualified(s.ref), c.D.Qualified(ref), c.D.Quote(s.col))
	}
	if t.Comment != "" {
		fmt.Fprintf(&b, "\nCOMMENT ON %s %s IS %s;\n", map[bool]string{true: "FOREIGN TABLE", false: "TABLE"}[foreign], c.D.Qualified(ref), c.D.QuoteString(t.Comment))
	}
	for _, col := range t.Columns {
		if col.Comment != "" {
			fmt.Fprintf(&b, "COMMENT ON COLUMN %s.%s IS %s;\n", c.D.Qualified(ref), c.D.Quote(col.Name), c.D.QuoteString(col.Comment))
		}
	}
	if err := c.grantsDDL(ctx, &b, oid, ref); err != nil {
		return "", err
	}
	if rel["kind"] == "p" {
		if err := c.partitionsDDL(ctx, &b, oid, 0); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

// ownIndexes appends the indexes of a table, without the ones made by its
// constraints or by the table it is a partition of.
func (c *Catalog) ownIndexes(ctx context.Context, b *strings.Builder, oid string) error {
	idx, err := sqlbase.Recs(ctx, c.DB, `
SELECT pg_catalog.pg_get_indexdef(i.indexrelid) AS def FROM pg_catalog.pg_index i
WHERE i.indrelid = $1 AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint con WHERE con.conindid = i.indexrelid AND con.conrelid = i.indrelid)
  AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_inherits ih WHERE ih.inhrelid = i.indexrelid)
ORDER BY 1`, oid)
	if err != nil {
		return MapError(err)
	}
	for _, r := range idx {
		// indexes of partitioned tables: create them on the partitions too
		b.WriteString("\n" + strings.Replace(r["def"], " ON ONLY ", " ON ", 1) + ";\n")
	}
	return nil
}

// triggersDDL appends the triggers of a table or view, with their state.
// The ones cloned from a partitioned parent come with it (tgparentid,
// PostgreSQL 13+, is read through JSON to do without it on older servers).
func (c *Catalog) triggersDDL(ctx context.Context, b *strings.Builder, oid string, ref db.ObjectRef) error {
	trg, err := sqlbase.Recs(ctx, c.DB, `
SELECT t.tgname AS name, pg_catalog.pg_get_triggerdef(t.oid, true) AS def, t.tgenabled AS enabled
FROM pg_catalog.pg_trigger t
WHERE t.tgrelid = $1 AND NOT t.tgisinternal AND COALESCE(to_jsonb(t)->>'tgparentid', '0') = '0' ORDER BY t.tgname`, oid)
	if err != nil {
		return MapError(err)
	}
	for _, r := range trg {
		b.WriteString("\n" + r["def"] + ";\n")
		if st := map[string]string{"D": "DISABLE", "R": "ENABLE REPLICA", "A": "ENABLE ALWAYS"}[r["enabled"]]; st != "" {
			fmt.Fprintf(b, "ALTER TABLE %s %s TRIGGER %s;\n", c.D.Qualified(ref), st, c.D.Quote(r["name"]))
		}
	}
	return nil
}

// rowSecurityDDL appends the row-level security of a table: without it a
// recreated table would show every row to everybody.
func (c *Catalog) rowSecurityDDL(ctx context.Context, b *strings.Builder, oid string, ref db.ObjectRef) error {
	recs, err := sqlbase.Recs(ctx, c.DB, `
SELECT c.relrowsecurity AS enabled, c.relforcerowsecurity AS forced, COALESCE(p.polname, '') AS name, p.polcmd AS cmd,
       p.polpermissive AS permissive, COALESCE(pg_catalog.pg_get_expr(p.polqual, p.polrelid), '') AS qual,
       COALESCE(pg_catalog.pg_get_expr(p.polwithcheck, p.polrelid), '') AS chk,
       COALESCE((SELECT string_agg(quote_ident(r.rolname), ', ' ORDER BY r.rolname) FROM pg_catalog.pg_roles r
                 WHERE r.oid = ANY (p.polroles)), '') AS roles
FROM pg_catalog.pg_class c LEFT JOIN pg_catalog.pg_policy p ON p.polrelid = c.oid
WHERE c.oid = $1 ORDER BY p.polname`, oid)
	if err != nil {
		return MapError(err)
	}
	name := c.D.Qualified(ref)
	for i, r := range recs {
		if i == 0 && r.Bool("enabled") {
			fmt.Fprintf(b, "\nALTER TABLE %s ENABLE ROW LEVEL SECURITY;\n", name)
		}
		if i == 0 && r.Bool("forced") {
			fmt.Fprintf(b, "\nALTER TABLE %s FORCE ROW LEVEL SECURITY;\n", name)
		}
		if r["name"] == "" {
			continue
		}
		fmt.Fprintf(b, "\nCREATE POLICY %s ON %s", c.D.Quote(r["name"]), name)
		if !r.Bool("permissive") {
			b.WriteString(" AS RESTRICTIVE")
		}
		if cmd := map[string]string{"r": "SELECT", "a": "INSERT", "w": "UPDATE", "d": "DELETE"}[r["cmd"]]; cmd != "" {
			b.WriteString(" FOR " + cmd)
		}
		if r["roles"] != "" {
			b.WriteString(" TO " + r["roles"])
		}
		if r["qual"] != "" {
			b.WriteString(" USING (" + r["qual"] + ")")
		}
		if r["chk"] != "" {
			b.WriteString(" WITH CHECK (" + r["chk"] + ")")
		}
		b.WriteString(";\n")
	}
	return nil
}

// partitionBody renders what a partition defines by itself: column defaults
// and NOT NULL other than its parent's, and its own constraints.
func (c *Catalog) partitionBody(ctx context.Context, oid string) (string, error) {
	cols, err := sqlbase.Recs(ctx, c.DB, `
SELECT x.name, x.def, x.def IS DISTINCT FROM x.pdef AS newdef, x.newnotnull FROM (
  SELECT a.attnum, a.attname AS name, pg_catalog.pg_get_expr(d.adbin, d.adrelid) AS def,
         pg_catalog.pg_get_expr(pd.adbin, pd.adrelid) AS pdef, a.attnotnull AND NOT pa.attnotnull AS newnotnull
  FROM pg_catalog.pg_attribute a
  JOIN pg_catalog.pg_inherits i ON i.inhrelid = a.attrelid
  JOIN pg_catalog.pg_attribute pa ON pa.attrelid = i.inhparent AND pa.attname = a.attname AND NOT pa.attisdropped
  LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
  LEFT JOIN pg_catalog.pg_attrdef pd ON pd.adrelid = pa.attrelid AND pd.adnum = pa.attnum
  WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped AND a.attgenerated = '' AND a.attidentity = '') x
ORDER BY x.attnum`, oid)
	if err != nil {
		return "", MapError(err)
	}
	cons, err := sqlbase.Recs(ctx, c.DB, `
SELECT con.conname AS name, pg_catalog.pg_get_constraintdef(con.oid, true) AS def
FROM pg_catalog.pg_constraint con
WHERE con.conrelid = $1 AND con.conislocal AND (con.contype = 'c' OR con.contype IN ('p','u','f','x') AND con.coninhcount = 0)
ORDER BY con.conname`, oid)
	if err != nil {
		return "", MapError(err)
	}
	var defs []string
	for _, r := range cols {
		s := ""
		if r.Bool("newdef") {
			def := r["def"]
			if def == "" {
				def = "NULL"
			}
			s += " DEFAULT " + def
		}
		if r.Bool("newnotnull") {
			s += " NOT NULL"
		}
		if s != "" {
			defs = append(defs, "    "+c.D.Quote(r["name"])+s)
		}
	}
	for _, r := range cons {
		defs = append(defs, "    CONSTRAINT "+c.D.Quote(r["name"])+" "+r["def"])
	}
	if len(defs) == 0 {
		return "", nil
	}
	return " (\n" + strings.Join(defs, ",\n") + "\n)", nil
}

// partitionsDDL appends the partitions of a partitioned table (recursively).
func (c *Catalog) partitionsDDL(ctx context.Context, b *strings.Builder, parent string, depth int) error {
	if depth > 8 {
		return nil
	}
	recs, err := sqlbase.Recs(ctx, c.DB, `
SELECT c.oid AS oid, n.nspname AS schema, c.relname AS name, pg_catalog.pg_get_expr(c.relpartbound, c.oid) AS bound,
       c.relkind AS kind, CASE WHEN c.relkind = 'p' THEN pg_catalog.pg_get_partkeydef(c.oid) ELSE '' END AS partkey,
       COALESCE(array_to_string(c.reloptions, E'\x1f'), '') AS opts,
       pn.nspname AS pschema, pc.relname AS pname
FROM pg_catalog.pg_inherits i
JOIN pg_catalog.pg_class c ON c.oid = i.inhrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
JOIN pg_catalog.pg_class pc ON pc.oid = i.inhparent JOIN pg_catalog.pg_namespace pn ON pn.oid = pc.relnamespace
WHERE i.inhparent = $1 AND c.relispartition
ORDER BY c.relname`, parent)
	if err != nil {
		return MapError(err)
	}
	for _, r := range recs {
		body, err := c.partitionBody(ctx, r["oid"])
		if err != nil {
			return err
		}
		ref := db.ObjectRef{Schema: r["schema"], Name: r["name"], Type: db.ObjTable}
		fmt.Fprintf(b, "\nCREATE TABLE %s PARTITION OF %s%s\n    %s", c.D.Qualified(ref),
			c.D.Qualified(db.ObjectRef{Schema: r["pschema"], Name: r["pname"], Type: db.ObjTable}), body, r["bound"])
		if r["partkey"] != "" {
			b.WriteString("\n    PARTITION BY " + r["partkey"])
		}
		b.WriteString(c.relOptions(r["opts"]) + ";\n")
		if err := c.ownIndexes(ctx, b, r["oid"]); err != nil {
			return err
		}
		if err := c.triggersDDL(ctx, b, r["oid"], ref); err != nil {
			return err
		}
		if err := c.rowSecurityDDL(ctx, b, r["oid"], ref); err != nil {
			return err
		}
		if err := c.columnsDDL(ctx, b, r["oid"], ref); err != nil {
			return err
		}
		if err := c.rulesDDL(ctx, b, r["oid"], ref); err != nil {
			return err
		}
		if err := c.grantsDDL(ctx, b, r["oid"], ref); err != nil {
			return err
		}
		if r["kind"] == "p" {
			if err := c.partitionsDDL(ctx, b, r["oid"], depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// relOptions renders a reloptions array (aggregated with \x1f) as a WITH
// clause, leaving out the keys of skip.
func (c *Catalog) relOptions(list string, skip ...string) string {
	if list == "" {
		return ""
	}
	var o []string
outer:
	for _, kv := range strings.Split(list, "\x1f") {
		k, v, _ := strings.Cut(kv, "=")
		for _, s := range skip {
			if k == s {
				continue outer
			}
		}
		if !simpleOption(v) {
			v = c.D.QuoteString(v)
		}
		o = append(o, k+"="+v)
	}
	if len(o) == 0 {
		return ""
	}
	return " WITH (" + strings.Join(o, ", ") + ")"
}

func simpleOption(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
			return false
		}
	}
	return true
}

// viewDDL renders views and materialized views with their options, check
// option, indexes and comments.
func (c *Catalog) viewDDL(ctx context.Context, ref db.ObjectRef) (string, error) {
	oid, err := c.oid(ctx, ref)
	if err != nil {
		return "", err
	}
	recs, err := sqlbase.Recs(ctx, c.DB, `
SELECT pg_catalog.pg_get_viewdef(c.oid, true) AS def, c.relkind AS kind, c.relispopulated AS populated,
       COALESCE(array_to_string(c.reloptions, E'\x1f'), '') AS opts,
       COALESCE(obj_description(c.oid, 'pg_class'), '') AS comment
FROM pg_catalog.pg_class c WHERE c.oid = $1`, oid)
	if err != nil {
		return "", MapError(err)
	}
	if len(recs) != 1 {
		return "", fmt.Errorf("%s not found", ref)
	}
	r := recs[0]
	mat := r["kind"] == "m"
	query := strings.TrimRight(strings.TrimSpace(r["def"]), ";")
	var b strings.Builder
	if mat {
		fmt.Fprintf(&b, "CREATE MATERIALIZED VIEW %s%s AS\n%s", c.D.Qualified(ref), c.relOptions(r["opts"]), query)
		if !r.Bool("populated") {
			b.WriteString("\nWITH NO DATA")
		}
		b.WriteString(";\n")
	} else {
		fmt.Fprintf(&b, "CREATE OR REPLACE VIEW %s%s AS\n%s", c.D.Qualified(ref), c.relOptions(r["opts"], "check_option"), query)
		for _, kv := range splitUnit(r["opts"]) {
			if k, v, _ := strings.Cut(kv, "="); k == "check_option" {
				b.WriteString("\nWITH " + strings.ToUpper(v) + " CHECK OPTION")
			}
		}
		b.WriteString(";\n")
	}
	if mat {
		idx, err := sqlbase.Recs(ctx, c.DB, `
SELECT pg_catalog.pg_get_indexdef(i.indexrelid) AS def FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
WHERE i.indrelid = $1 ORDER BY ic.relname`, oid)
		if err != nil {
			return "", MapError(err)
		}
		for _, ix := range idx {
			b.WriteString("\n" + ix["def"] + ";\n")
		}
	} else {
		if err := c.triggersDDL(ctx, &b, oid, ref); err != nil {
			return "", err
		}
		if err := c.rulesDDL(ctx, &b, oid, ref); err != nil {
			return "", err
		}
	}
	if err := c.columnsDDL(ctx, &b, oid, ref); err != nil {
		return "", err
	}
	kw := map[bool]string{true: "MATERIALIZED VIEW", false: "VIEW"}[mat]
	if r["comment"] != "" {
		fmt.Fprintf(&b, "\nCOMMENT ON %s %s IS %s;\n", kw, c.D.Qualified(ref), c.D.QuoteString(r["comment"]))
	}
	cols, err := sqlbase.Recs(ctx, c.DB, `
SELECT a.attname AS name, pg_catalog.col_description(a.attrelid, a.attnum) AS comment
FROM pg_catalog.pg_attribute a
WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped AND pg_catalog.col_description(a.attrelid, a.attnum) IS NOT NULL
ORDER BY a.attnum`, oid)
	if err != nil {
		return "", MapError(err)
	}
	for _, col := range cols {
		fmt.Fprintf(&b, "COMMENT ON COLUMN %s.%s IS %s;\n", c.D.Qualified(ref), c.D.Quote(col["name"]), c.D.QuoteString(col["comment"]))
	}
	if err := c.grantsDDL(ctx, &b, oid, ref); err != nil {
		return "", err
	}
	return b.String(), nil
}

// columnsDDL appends what CREATE TABLE doesn't say of the columns: storage,
// compression, statistics targets and options, and the extended statistics.
func (c *Catalog) columnsDDL(ctx context.Context, b *strings.Builder, oid string, ref db.ObjectRef) error {
	// attcompression (14+) and stxstattarget (13+) are read through JSON to do
	// without them on older servers
	cols, err := sqlbase.Recs(ctx, c.DB, `
SELECT a.attname AS name, CASE WHEN a.attstorage <> ty.typstorage THEN a.attstorage::text ELSE '' END AS storage,
       COALESCE((SELECT to_jsonb(x)->>'attcompression' FROM pg_catalog.pg_attribute x WHERE x.attrelid = a.attrelid AND x.attnum = a.attnum), '') AS compression,
       COALESCE(a.attstattarget, -1) AS target, COALESCE((SELECT string_agg(o, E'\x1f') FROM unnest(a.attoptions) o WHERE o LIKE 'n\_distinct%'), '') AS opts, c.relkind AS kind
FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_type ty ON ty.oid = a.atttypid JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped AND c.relkind <> 'v' ORDER BY a.attnum`, oid)
	if err != nil {
		return MapError(err)
	}
	for _, r := range cols {
		alter := func(what string) {
			kw := "TABLE ONLY"
			if r["kind"] == "m" {
				kw = "MATERIALIZED VIEW"
			}
			fmt.Fprintf(b, "\nALTER %s %s ALTER COLUMN %s SET %s;\n", kw, c.D.Qualified(ref), c.D.Quote(r["name"]), what)
		}
		if s := map[string]string{"p": "PLAIN", "e": "EXTERNAL", "m": "MAIN", "x": "EXTENDED"}[r["storage"]]; s != "" {
			alter("STORAGE " + s)
		}
		if s := map[string]string{"p": "pglz", "l": "lz4"}[r["compression"]]; s != "" {
			alter("COMPRESSION " + s)
		}
		if r.Int("target") >= 0 {
			alter("STATISTICS " + r["target"])
		}
		if o := strings.TrimPrefix(c.relOptions(r["opts"]), " WITH "); o != "" {
			alter(o)
		}
	}
	stats, err := sqlbase.Recs(ctx, c.DB, `
SELECT pg_catalog.pg_get_statisticsobjdef(s.oid) AS def, n.nspname AS schema, s.stxname AS name, COALESCE(to_jsonb(s)->>'stxstattarget', '-1') AS target
FROM pg_catalog.pg_statistic_ext s JOIN pg_catalog.pg_namespace n ON n.oid = s.stxnamespace WHERE s.stxrelid = $1 ORDER BY s.stxname`, oid)
	if err != nil {
		return MapError(err)
	}
	for _, r := range stats {
		b.WriteString("\n" + r["def"] + ";\n")
		if r.Int("target") >= 0 {
			fmt.Fprintf(b, "ALTER STATISTICS %s SET STATISTICS %s;\n", c.D.Qualified(db.ObjectRef{Schema: r["schema"], Name: r["name"]}), r["target"])
		}
	}
	return nil
}

// rulesDDL appends the rules of a table or view, but the one that makes it a
// view, with their state.
func (c *Catalog) rulesDDL(ctx context.Context, b *strings.Builder, oid string, ref db.ObjectRef) error {
	recs, err := sqlbase.Recs(ctx, c.DB, `
SELECT r.rulename AS name, pg_catalog.pg_get_ruledef(r.oid, true) AS def, r.ev_enabled AS enabled
FROM pg_catalog.pg_rewrite r WHERE r.ev_class = $1 AND r.rulename <> '_RETURN' ORDER BY r.rulename`, oid)
	if err != nil {
		return MapError(err)
	}
	for _, r := range recs {
		b.WriteString("\n" + strings.TrimRight(strings.TrimSpace(r["def"]), ";") + ";\n")
		if st := map[string]string{"D": "DISABLE", "R": "ENABLE REPLICA", "A": "ENABLE ALWAYS"}[r["enabled"]]; st != "" {
			fmt.Fprintf(b, "ALTER TABLE %s %s RULE %s;\n", c.D.Qualified(ref), st, c.D.Quote(r["name"]))
		}
	}
	return nil
}

// grantsDDL appends the privileges given on a relation and its columns to
// others than its owner.
func (c *Catalog) grantsDDL(ctx context.Context, b *strings.Builder, oid string, ref db.ObjectRef) error {
	recs, err := sqlbase.Recs(ctx, c.DB, `
SELECT x.col, CASE WHEN x.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(r.rolname) END AS grantee, x.is_grantable AS opt,
       string_agg(x.privilege_type || x.col, ', ' ORDER BY x.privilege_type) AS privs
FROM (SELECT 0 AS n, '' AS col, a.grantee, a.is_grantable, a.privilege_type, c.relowner
      FROM pg_catalog.pg_class c, LATERAL aclexplode(c.relacl) a WHERE c.oid = $1
      UNION ALL
      SELECT att.attnum, ' (' || quote_ident(att.attname) || ')', a.grantee, a.is_grantable, a.privilege_type, c.relowner
      FROM pg_catalog.pg_class c JOIN pg_catalog.pg_attribute att ON att.attrelid = c.oid AND NOT att.attisdropped, LATERAL aclexplode(att.attacl) a
      WHERE c.oid = $1) x
LEFT JOIN pg_catalog.pg_roles r ON r.oid = x.grantee
WHERE x.grantee <> x.relowner AND (x.grantee = 0 OR r.oid IS NOT NULL)
GROUP BY x.n, x.col, 2, x.is_grantable ORDER BY x.n, 2, x.is_grantable`, oid)
	if err != nil {
		return MapError(err)
	}
	kw := ""
	if ref.Type == db.ObjSequence {
		kw = "SEQUENCE "
	}
	for _, r := range recs {
		opt := ""
		if r.Bool("opt") {
			opt = " WITH GRANT OPTION"
		}
		fmt.Fprintf(b, "\nGRANT %s ON %s%s TO %s%s;\n", r["privs"], kw, c.D.Qualified(ref), r["grantee"], opt)
	}
	return nil
}
