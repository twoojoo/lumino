package redis

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/twoojoo/lumino/internal/db"
)

// Server activity, reports and memory analysis.

var (
	_ db.ServerMonitor   = (*conn)(nil)
	_ db.OperationKiller = (*conn)(nil)
	_ db.ServerReports   = (*conn)(nil)
	_ db.SpaceAnalyzer   = (*conn)(nil)
)

func num(s string) float64 { f, _ := strconv.ParseFloat(s, 64); return f }

// ServerStats sums the masters of a cluster.
func (c *conn) ServerStats(ctx context.Context) (*db.ServerStats, error) {
	nodes, err := c.masters(ctx, c.client(c.database))
	if err != nil {
		return nil, c.mapError(err)
	}
	st := &db.ServerStats{Version: c.ServerVersion(), Counters: map[string]float64{}}
	var clients, blocked, used, peak, limit, keys, slaves float64
	var frag string
	for i, n := range nodes {
		s, err := n.Info(ctx).Result()
		if err != nil {
			return nil, c.mapError(err)
		}
		m := infoMap(s)
		if i == 0 {
			st.Host = n.Options().Addr
			st.Uptime = int64(num(m["uptime_in_seconds"]))
			st.Role = m["role"]
			frag = m["mem_fragmentation_ratio"]
		}
		clients += num(m["connected_clients"])
		blocked += num(m["blocked_clients"])
		used += num(m["used_memory"])
		peak += num(m["used_memory_peak"])
		limit += num(m["maxmemory"])
		slaves += num(m["connected_slaves"])
		for k, v := range m {
			if _, err := dbIndex(k); err == nil && strings.HasPrefix(k, "db") {
				var x float64
				fmt.Sscanf(v, "keys=%g", &x)
				keys += x
			}
		}
		for name, field := range map[string]string{"Commands": "total_commands_processed", "Hits": "keyspace_hits", "Misses": "keyspace_misses",
			"Expired keys": "expired_keys", "Evicted keys": "evicted_keys", "net.bytesIn": "total_net_input_bytes",
			"net.bytesOut": "total_net_output_bytes"} {
			st.Counters[name] += num(m[field])
		}
	}
	if len(nodes) > 1 {
		st.Role = fmt.Sprintf("cluster, %d masters", len(nodes))
	}
	mem := db.HumanBytes(int64(used))
	if limit > 0 {
		mem += " of " + db.HumanBytes(int64(limit))
	}
	st.Gauges = [][2]string{{"Memory", mem}, {"Peak memory", db.HumanBytes(int64(peak))}, {"Keys", strconv.FormatInt(int64(keys), 10)},
		{"Clients", strconv.FormatInt(int64(clients), 10)}, {"Blocked clients", strconv.FormatInt(int64(blocked), 10)},
		{"Replicas", strconv.FormatInt(int64(slaves), 10)}}
	if frag != "" {
		st.Gauges = append(st.Gauges, [2]string{"Fragmentation", frag})
	}
	if t := st.Counters["Hits"] + st.Counters["Misses"]; t > 0 {
		st.Gauges = append(st.Gauges, [2]string{"Hit ratio", fmt.Sprintf("%.1f%%", 100*st.Counters["Hits"]/t)})
	}
	return st, nil
}

// Operations lists the clients: the ones that did something in the last
// seconds, or all of them.
func (c *conn) Operations(ctx context.Context, all bool) ([]db.Operation, error) {
	nodes, err := c.masters(ctx, c.client(c.database))
	if err != nil {
		return nil, c.mapError(err)
	}
	var out []db.Operation
	for _, n := range nodes {
		s, err := n.ClientList(ctx).Result()
		if err != nil {
			return nil, c.mapError(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
			m := map[string]string{}
			for _, f := range strings.Fields(line) {
				k, v, _ := strings.Cut(f, "=")
				m[k] = v
			}
			idle := int64(num(m["idle"]))
			blocked := strings.Contains(m["flags"], "b")
			if !all && idle > 5 && !blocked {
				continue
			}
			desc := m["name"]
			if u := m["user"]; u != "" && u != "default" {
				desc = strings.TrimSpace(desc + " user " + u)
			}
			if lib := m["lib-name"]; lib != "" {
				desc = strings.TrimSpace(desc + " " + lib + " " + m["lib-ver"])
			}
			if blocked {
				desc = strings.TrimSpace(desc + " (blocked)")
			}
			id := m["id"]
			if c.mode == "cluster" {
				id = m["addr"]
			}
			out = append(out, db.Operation{ID: id, Op: strings.ReplaceAll(m["cmd"], "|", " "), NS: "db" + m["db"], Client: m["addr"], Desc: desc,
				Seconds: idle, Command: fmt.Sprintf("connected %s, flags %s, subscriptions %s+%s", db.FormatTTL(time.Duration(num(m["age"]))*time.Second), m["flags"], m["sub"], m["psub"])})
		}
	}
	return out, nil
}

// KillStatement: the ids of clients are of one node, so the clients of a
// cluster are named by their address.
func (*conn) KillStatement(id string) string {
	if strings.Contains(id, ":") {
		return command("CLIENT", "KILL", "ADDR", id)
	}
	return command("CLIENT", "KILL", "ID", id)
}

func (c *conn) ReportNames() []string {
	out := []string{"Slow commands", "Commands", "Configuration", "Latency"}
	if c.mode == "cluster" {
		out = append(out, "Nodes")
	} else {
		out = append(out, "Replication")
	}
	if c.has("module") {
		out = append(out, "Modules")
	}
	if c.has("ft._list") {
		out = append(out, "Search indexes")
	}
	return append(out, "Users")
}

func (c *conn) Report(ctx context.Context, name string) (*db.Report, error) {
	r := &db.Report{Name: name}
	nodes, err := c.masters(ctx, c.client(c.database))
	if err != nil {
		return nil, c.mapError(err)
	}
	multi := len(nodes) > 1
	// each runs a command on the masters, adding a node column when there
	// are several
	each := func(args ...string) error {
		idx := map[string]int{}
		if multi {
			idx["node"] = 0
			r.Columns = []db.Column{textCol("node")}
		}
		for _, n := range nodes {
			v, err := n.Do(ctx, anys(args)...).Result()
			if err != nil {
				return c.mapError(err)
			}
			res := shape(cmdName(args), args, v, db.StmtRead)
			for _, col := range res.cols {
				if _, ok := idx[col.Name]; !ok {
					idx[col.Name] = len(r.Columns)
					r.Columns = append(r.Columns, col)
				}
			}
			for _, row := range res.rows {
				out := make(db.Row, len(r.Columns))
				if multi {
					out[0] = n.Options().Addr
				}
				for i, col := range res.cols {
					out[idx[col.Name]] = row[i]
				}
				r.Rows = append(r.Rows, out)
			}
		}
		for i := range r.Rows {
			for len(r.Rows[i]) < len(r.Columns) {
				r.Rows[i] = append(r.Rows[i], nil)
			}
		}
		return nil
	}
	info := func(section string, fn func(node string, m map[string]string)) error {
		for _, n := range nodes {
			s, err := n.Info(ctx, section).Result()
			if err != nil {
				return c.mapError(err)
			}
			fn(n.Options().Addr, infoMap(s))
		}
		return nil
	}
	switch name {
	case "Slow commands":
		r.Note = "Commands slower than slowlog-log-slower-than (microseconds), newest first."
		return r, each("SLOWLOG", "GET", "200")
	case "Configuration":
		r.Note = "Change a parameter with CONFIG SET in a console."
		err := each("CONFIG", "GET", "*")
		// passwords are not for the screen
		for _, row := range r.Rows {
			for i, v := range row {
				if p := strings.ToLower(str(v)); i+1 < len(row) && (strings.HasSuffix(p, "auth") || strings.HasSuffix(p, "pass") || strings.HasSuffix(p, "password")) && str(row[i+1]) != "" {
					row[i+1] = "••••••"
				}
			}
		}
		return r, err
	case "Latency":
		r.Note = "Latency spikes recorded by the server (latency-monitor-threshold > 0 turns the monitor on)."
		return r, each("LATENCY", "LATEST")
	case "Modules":
		return r, each("MODULE", "LIST")
	case "Users":
		r.Note = "Access control list of the server."
		if err := each("ACL", "LIST"); err != nil {
			return nil, err
		}
		for _, row := range r.Rows {
			i := len(row) - 1
			f := strings.Fields(str(row[i]))
			for j, w := range f {
				if strings.HasPrefix(w, "#") {
					f[j] = "#…"
				}
			}
			row[i] = strings.Join(f, " ")
		}
		return r, nil
	case "Search indexes":
		return r, each("FT._LIST")
	case "Commands":
		r.Note = "Calls since the server started (or CONFIG RESETSTAT), by total time."
		r.Columns = []db.Column{textCol("command"), intCol("calls"), intCol("total µs"), col("µs per call", "DOUBLE", db.KindFloat),
			intCol("rejected"), intCol("failed")}
		type stat struct{ calls, usec, rejected, failed float64 }
		all := map[string]*stat{}
		err := info("commandstats", func(_ string, m map[string]string) {
			for k, v := range m {
				k, ok := strings.CutPrefix(k, "cmdstat_")
				if !ok {
					continue
				}
				s := all[k]
				if s == nil {
					s = &stat{}
					all[k] = s
				}
				for _, f := range strings.Split(v, ",") {
					a, b, _ := strings.Cut(f, "=")
					switch a {
					case "calls":
						s.calls += num(b)
					case "usec":
						s.usec += num(b)
					case "rejected_calls":
						s.rejected += num(b)
					case "failed_calls":
						s.failed += num(b)
					}
				}
			}
		})
		if err != nil {
			return nil, err
		}
		for _, k := range sortedKeys(all) {
			s := all[k]
			r.Rows = append(r.Rows, db.Row{strings.ReplaceAll(k, "|", " "), int64(s.calls), int64(s.usec), s.usec / max(s.calls, 1), int64(s.rejected), int64(s.failed)})
		}
		sort.SliceStable(r.Rows, func(i, j int) bool { return r.Rows[i][2].(int64) > r.Rows[j][2].(int64) })
		return r, nil
	case "Replication":
		r.Columns = []db.Column{textCol("name"), textCol("value")}
		err := info("replication", func(_ string, m map[string]string) {
			for _, k := range sortedKeys(m) {
				r.Rows = append(r.Rows, db.Row{k, m[k]})
			}
		})
		if c.mode == "sentinel" {
			r.Note = "Master " + c.master + ", found through " + strings.Join(c.nodes, ", ")
		}
		return r, err
	case "Nodes":
		s, err := nodes[0].ClusterNodes(ctx).Result()
		if err != nil {
			return nil, c.mapError(err)
		}
		r.Columns = []db.Column{textCol("address"), textCol("role"), textCol("state"), textCol("slots"), textCol("replica of"), intCol("keys"),
			textCol("memory"), textCol("id")}
		type nd struct{ keys, mem any }
		stats := map[string]nd{}
		for _, n := range nodes {
			x := nd{}
			if k, err := n.DBSize(ctx).Result(); err == nil {
				x.keys = k
			}
			if s, err := n.Info(ctx, "memory").Result(); err == nil {
				x.mem = db.HumanBytes(int64(num(infoMap(s)["used_memory"])))
			}
			stats[n.Options().Addr] = x
		}
		addrOf := map[string]string{}
		var lines [][]string
		for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
			f := strings.Fields(l)
			if len(f) < 8 {
				continue
			}
			f[1], _, _ = strings.Cut(f[1], "@")
			addrOf[f[0]] = f[1]
			lines = append(lines, f)
		}
		sort.Slice(lines, func(i, j int) bool { return lines[i][1] < lines[j][1] })
		for _, f := range lines {
			role, state := "replica", f[7]
			if strings.Contains(f[2], "master") {
				role = "master"
			}
			if strings.Contains(f[2], "fail") {
				state = "failing"
			}
			x := stats[f[1]]
			r.Rows = append(r.Rows, db.Row{f[1], role, state, strings.Join(f[8:], " "), addrOf[f[3]], x.keys, x.mem, f[0]})
		}
		return r, nil
	}
	return nil, db.ErrNotSupported
}

// AnalyzeSpace samples the keys of a database and sums their memory by
// prefix.
func (c *conn) AnalyzeSpace(ctx context.Context, schema string, maxKeys int, progress func(int64)) (*db.SpaceReport, error) {
	rep := &db.SpaceReport{Total: -1}
	cl, err := c.clientFor(schema)
	if err != nil {
		return nil, err
	}
	if ms, err := c.masters(ctx, cl); err == nil {
		rep.Total = 0
		for _, m := range ms {
			n, _ := m.DBSize(ctx).Result()
			rep.Total += n
		}
	}
	groups := map[string]*db.SpaceGroup{}
	types := map[string]map[string]bool{}
	seen := map[string]bool{}
	const top = 100
	cursor := ""
	for {
		p, err := c.ScanKeys(ctx, schema, db.KeyQuery{}, cursor, 1000)
		if err != nil {
			return nil, err
		}
		for _, k := range p.Keys {
			if seen[k.Key] {
				continue
			}
			seen[k.Key] = true
			rep.Sampled++
			size := max(k.Size, 0)
			rep.Bytes += size
			name := groupOf(k.Key)
			g := groups[name]
			if g == nil {
				g = &db.SpaceGroup{Prefix: name}
				groups[name], types[name] = g, map[string]bool{}
			}
			g.Keys++
			g.Bytes += size
			types[name][k.Type] = true
			if k.TTL == db.NoTTL {
				g.NoTTL++
			}
			if size > g.BigSize || g.Biggest == "" {
				g.Biggest, g.BigSize = k.Key, size
			}
			rep.Biggest = append(rep.Biggest, k)
		}
		if len(rep.Biggest) > 10*top {
			rep.Biggest = biggest(rep.Biggest, top)
		}
		if progress != nil {
			progress(rep.Sampled)
		}
		if cursor = p.Cursor; cursor == "" || rep.Sampled >= int64(maxKeys) {
			break
		}
	}
	rep.Biggest = biggest(rep.Biggest, top)
	for _, n := range sortedKeys(groups) {
		groups[n].Types = strings.Join(sortedKeys(types[n]), ", ")
		rep.Groups = append(rep.Groups, *groups[n])
	}
	sort.SliceStable(rep.Groups, func(i, j int) bool { return rep.Groups[i].Bytes > rep.Groups[j].Bytes })
	return rep, nil
}

func biggest(l []db.KeyInfo, n int) []db.KeyInfo {
	sort.SliceStable(l, func(i, j int) bool { return l[i].Size > l[j].Size })
	return l[:min(n, len(l))]
}
