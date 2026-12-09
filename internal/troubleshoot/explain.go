package troubleshoot

import (
	"regexp"
	"strings"
)

// Hint: what the command was about (from its arguments), to name the object of a finding.
type Hint struct {
	Kind      string // resource of the command, lower case as typed: pods, po, node, deploy/x…
	Namespace string
	Name      string
	Node      string // the output comes from this node (Node debug)
}

var kindAliases = map[string]string{
	"po": "pod", "pods": "pod", "pod": "pod", "no": "node", "nodes": "node", "node": "node",
	"pvc": "persistentvolumeclaim", "persistentvolumeclaims": "persistentvolumeclaim", "persistentvolumeclaim": "persistentvolumeclaim",
	"svc": "service", "services": "service", "service": "service", "machines": "machine", "machine": "machine",
}

func normKind(k string) string {
	k = strings.ToLower(strings.SplitN(k, ".", 2)[0])
	if v, ok := kindAliases[k]; ok {
		return v
	}
	return strings.TrimSuffix(k, "s")
}

var logPod = regexp.MustCompile(`pod="([a-z0-9-]+)/([a-z0-9.-]+)"`)

var deployPod = regexp.MustCompile(`^(.+)-[a-z0-9]{8,10}-[a-z0-9]{5}$`)

var wordSplit = regexp.MustCompile(`[^A-Za-z0-9]+`)

// Explain reads the output of a kubectl command and returns the known problems it shows, each with the objects
// (from the NAME / NAMESPACE / NODE columns of a table, or the object of the command) and how to fix it.
func Explain(stdout, stderr string, h Hint) []Finding {
	kind := normKind(h.Kind)
	name := h.Name
	if i := strings.IndexByte(h.Kind, '/'); i > 0 { // "deploy/x"
		kind, name = normKind(h.Kind[:i]), h.Kind[i+1:]
	}
	var sigs []signal
	scan := func(text string, table bool) {
		lines := strings.Split(text, "\n")
		if len(lines) > 3000 {
			lines = lines[:3000]
		}
		var cols map[string][2]int
		if table && (strings.HasPrefix(lines[0], "NAME") || strings.HasPrefix(lines[0], "LAST SEEN")) {
			cols = columns(lines[0])
		}
		for i, l := range lines {
			if strings.TrimSpace(l) == "" || (cols != nil && i == 0) {
				continue
			}
			r := lineRule(l, kind)
			if r == nil {
				continue
			}
			obj := Affected{Kind: kind, Namespace: h.Namespace, Name: name, Node: h.Node, Evidence: strings.TrimSpace(l)}
			if m := logPod.FindStringSubmatch(l); m != nil { // kubelet logs: pod="ns/name"
				obj.Kind, obj.Namespace, obj.Name = "pod", m[1], m[2]
			}
			if cols != nil {
				if v := cell(l, cols, "NAME"); v != "" {
					obj.Name = v
				}
				if v := cell(l, cols, "NAMESPACE"); v != "" {
					obj.Namespace = v
				}
				if v := cell(l, cols, "NODE"); v != "" && v != "<none>" {
					obj.Node = v
				}
				if v := cell(l, cols, "OBJECT"); v != "" { // kubectl events: pod/x
					if k, n, ok := strings.Cut(v, "/"); ok {
						obj.Kind, obj.Name = normKind(k), n
					}
				}
			}
			if obj.Kind == "node" && obj.Node == "" {
				obj.Node = obj.Name
			}
			sg := signal{Affected: obj, reason: "shell:" + r.ID}
			if m := deployPod.FindStringSubmatch(obj.Name); obj.Kind == "pod" && m != nil {
				sg.workload = "deploy/" + m[1] // <deployment>-<replicaset hash>-<pod suffix>
			}
			sigs = append(sigs, sg)
		}
	}
	scan(stdout, true)
	scan(stderr, false)
	// group by rule, with the same rendering as Analyze
	var out []Finding
	byRule := map[string]int{}
	for _, sg := range sigs {
		id := strings.TrimPrefix(sg.reason, "shell:")
		r := ruleByID(id)
		i, ok := byRule[id]
		if !ok {
			if len(out) == 6 {
				continue
			}
			out = append(out, Finding{Rule: r.ID, Title: r.Title, Severity: r.Severity, Category: r.Category, Cause: r.Cause,
				Fix: fill(r.Fix, sg), Commands: fill(r.Commands, sg), Affected: []Affected{}})
			i = len(out) - 1
			byRule[id] = i
		}
		out[i].Total++
		if len(out[i].Affected) < 10 {
			if len(sg.Evidence) > 300 {
				sg.Evidence = sg.Evidence[:300] + "…"
			}
			out[i].Affected = append(out[i].Affected, sg.Affected)
		}
	}
	return out
}

// lineRule: the first rule whose Shell pattern or Words match a line of output.
func lineRule(line, kind string) *Rule {
	var words map[string]bool
	for _, r := range Rules {
		if r.Shell != nil && r.Shell.MatchString(line) {
			return r
		}
		if len(r.Words) > 0 && (len(r.Kinds) == 0 || containsNorm(r.Kinds, kind)) {
			if words == nil {
				words = map[string]bool{}
				for _, w := range wordSplit.Split(line, -1) {
					words[w] = true
				}
			}
			for _, w := range r.Words {
				if words[w] {
					return r
				}
			}
		}
	}
	return nil
}

func containsNorm(kinds []string, k string) bool {
	for _, x := range kinds {
		if normKind(x) == k {
			return true
		}
	}
	return false
}

func ruleByID(id string) *Rule {
	for _, r := range Rules {
		if r.ID == id {
			return r
		}
	}
	return nil
}

// columns: the start and end of each column of a kubectl table, from its header.
func columns(header string) map[string][2]int {
	out := map[string][2]int{}
	type col struct {
		name  string
		start int
	}
	var cs []col
	for i := 0; i < len(header); {
		for i < len(header) && header[i] == ' ' {
			i++
		}
		if i >= len(header) {
			break
		}
		start := i
		// a column name may hold single spaces ("LAST SEEN", "CP DESIRED"); two spaces end it
		for i < len(header) && !(header[i] == ' ' && (i+1 >= len(header) || header[i+1] == ' ')) {
			i++
		}
		cs = append(cs, col{header[start:i], start})
	}
	for j, c := range cs {
		end := -1
		if j+1 < len(cs) {
			end = cs[j+1].start
		}
		out[c.name] = [2]int{c.start, end}
	}
	return out
}

func cell(line string, cols map[string][2]int, name string) string {
	c, ok := cols[name]
	if !ok || c[0] >= len(line) {
		return ""
	}
	end := c[1]
	if end < 0 || end > len(line) {
		end = len(line)
	}
	return strings.TrimSpace(line[c[0]:end])
}
