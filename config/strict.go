package config

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// stageCommonKeys are handled by Stage itself and allowed on every stage.
var stageCommonKeys = []string{"type", "bypass", "mix"}

// checkKnownFields reports mapping keys in n that have no corresponding yaml field in t,
// recursing into nested structs and slices. yaml.v3's Node.Decode silently ignores
// unknown keys, which would turn a typo such as "treshold_db" into a silent default.
func checkKnownFields(n *yaml.Node, t reflect.Type, extra ...string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if n.Kind == yaml.AliasNode {
		n = n.Alias
	}

	// A node kind that does not match t is reported by Decode itself.
	switch t.Kind() {
	case reflect.Struct:
		if n.Kind == yaml.MappingNode {
			return checkMapping(n, t, extra)
		}
	case reflect.Slice, reflect.Array:
		if n.Kind == yaml.SequenceNode {
			return checkEach(n.Content, t.Elem())
		}
	}
	return nil
}

func checkEach(nodes []*yaml.Node, t reflect.Type, extra ...string) error {
	for _, n := range nodes {
		if err := checkKnownFields(n, t, extra...); err != nil {
			return err
		}
	}
	return nil
}

// checkMapping checks the keys of mapping n against the fields of struct type t and extra.
func checkMapping(n *yaml.Node, t reflect.Type, extra []string) error {
	fields := yamlFields(t)
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, val := n.Content[i], n.Content[i+1]
		var err error
		if ft, ok := fields[key.Value]; key.Value == "<<" {
			err = checkMerge(val, t, extra)
		} else if ok {
			err = checkKnownFields(val, ft)
		} else if !contains(extra, key.Value) {
			err = unknownKeyError(key, append(sortedKeys(fields), extra...))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checkMerge checks the value of a merge key, one mapping or a list of them, each as part of t.
func checkMerge(val *yaml.Node, t reflect.Type, extra []string) error {
	if val.Kind == yaml.SequenceNode {
		return checkEach(val.Content, t, extra...)
	}
	return checkKnownFields(val, t, extra...)
}

func unknownKeyError(key *yaml.Node, known []string) error {
	msg := fmt.Sprintf("line %d: unknown key %q", key.Line, key.Value)
	if s := suggest(key.Value, known); s != "" {
		msg += fmt.Sprintf(" (did you mean %q?)", s)
	}
	return fmt.Errorf("%s; valid keys: %s", msg, strings.Join(known, ", "))
}

// yamlFields returns the yaml key -> field type mapping that yaml.v3 would use for t.
func yamlFields(t reflect.Type) map[string]reflect.Type {
	fields := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("yaml")
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		if strings.Contains(opts, "inline") {
			for k, v := range yamlFields(f.Type) {
				fields[k] = v
			}
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		fields[name] = f.Type
	}
	return fields
}

func sortedKeys(m map[string]reflect.Type) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// suggest returns the candidate closest to s by edit distance, if it is close enough to be a likely typo.
func suggest(s string, candidates []string) string {
	best, bestDist := "", len(s)/2+1
	for _, c := range candidates {
		if d := editDistance(s, c); d < bestDist {
			best, bestDist = c, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
