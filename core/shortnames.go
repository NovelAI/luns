package core

import (
	"fmt"
	"sort"
	"strings"
)

// deriveShort derives a context's short name. A name without "-" or "_"
// becomes its first two letters and its last letter (staging becomes stg). A
// name with several parts becomes the first letter of each of its first three
// parts (us-east becomes ue). Names of three letters or fewer stay as they
// are. Short names are lower case.
func deriveShort(name string) string {
	parts := strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' })
	if len(parts) >= 2 {
		var b strings.Builder
		for _, p := range parts[:min(3, len(parts))] {
			b.WriteRune([]rune(p)[0])
		}
		return strings.ToLower(b.String())
	}
	if len(parts) == 1 {
		name = parts[0]
	}
	r := []rune(name)
	if len(r) <= 3 {
		return strings.ToLower(name)
	}
	return strings.ToLower(string(r[:2]) + string(r[len(r)-1]))
}

// shortNames assigns a unique short name to each context. An alias from the
// config wins. Derived names that collide with each other or with an alias
// get a digit appended, starting at 1, in context name order, so the result
// does not depend on map order.
func shortNames(names []string, aliases map[string]string) map[string]string {
	names = append([]string(nil), names...)
	sort.Strings(names)
	out := make(map[string]string, len(names))
	taken := map[string]bool{}
	for _, n := range names {
		if a := aliases[n]; a != "" {
			out[n] = a
			taken[a] = true
		}
	}
	groups := map[string][]string{}
	var bases []string
	for _, n := range names {
		if _, ok := out[n]; ok {
			continue
		}
		b := deriveShort(n)
		if groups[b] == nil {
			bases = append(bases, b)
		}
		groups[b] = append(groups[b], n)
	}
	sort.Strings(bases)
	for _, b := range bases {
		members := groups[b]
		if len(members) == 1 && !taken[b] {
			out[members[0]] = b
			taken[b] = true
		}
	}
	for _, b := range bases {
		members := groups[b]
		if _, done := out[members[0]]; done && len(members) == 1 {
			continue
		}
		d := 1
		for _, n := range members {
			for taken[fmt.Sprintf("%s%d", b, d)] {
				d++
			}
			s := fmt.Sprintf("%s%d", b, d)
			out[n] = s
			taken[s] = true
		}
	}
	return out
}

// shortNames returns the short name of every kubeconfig context, or the
// full names when the config sets fullContextNames.
func (c *Core) shortNames() map[string]string {
	names, cfg := c.kube.contextNames(), c.cfg.get()
	if cfg.FullContextNames {
		out := make(map[string]string, len(names))
		for _, n := range names {
			out[n] = n
		}
		return out
	}
	return shortNames(names, cfg.Aliases)
}
