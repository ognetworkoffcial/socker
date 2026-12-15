// Package cli implements the socker command line — docker-parity UX.
package cli

import (
	"fmt"
	"strings"
)

// flagKind describes how a flag consumes arguments.
type flagKind int

const (
	kindBool flagKind = iota
	kindValue
	kindSlice
)

type flagDef struct {
	kind flagKind
}

type spec map[string]flagDef

// args holds parsed flags + positionals.
type args struct {
	values map[string]string
	lists  map[string][]string
	bools  map[string]bool
	rest   []string // positional args (after image etc.)
}

func (a *args) Str(name, def string) string {
	if v, ok := a.values[name]; ok {
		return v
	}
	return def
}

func (a *args) Has(name string) bool {
	if _, ok := a.bools[name]; ok {
		return true
	}
	if _, ok := a.values[name]; ok {
		return true
	}
	if l, ok := a.lists[name]; ok && len(l) > 0 {
		return true
	}
	return false
}

func (a *args) List(name string) []string { return a.lists[name] }

func (a *args) Bool(name string) bool { return a.bools[name] }

// boolShorts per command control cluster expansion (-it -> -i -t).
var boolShorts = map[string]map[rune]bool{
	"run":        {'i': true, 't': true, 'd': true, 'P': true, 'q': true},
	"create":     {'d': true, 'P': true, 'q': true},
	"exec":       {'i': true, 't': true, 'd': true},
	"ps":         {'a': true, 'q': true, 'l': true, 's': true},
	"images":     {'a': true, 'q': true},
	"rm":         {'f': true, 'v': true},
	"rmi":        {'f': true},
	"stop":       {},
	"kill":       {},
	"restart":    {},
	"logs":       {'f': true, 't': true},
	"attach":     {'i': true},
	"stats":      {'a': true},
	"top":        {},
	"pull":       {'q': true},
	"push":       {'q': true},
	"search":     {'q': true},
	"login":      {},
	"logout":     {},
	"tag":        {},
	"save":       {'q': true},
	"load":       {'q': true},
	"import":     {},
	"export":     {'q': true},
	"commit":     {'q': true, 'p': true},
	"build":      {'q': true},
	"prune":      {'f': true},
	"cp":         {'a': true, 'L': true},
	"wait":       {},
	"events":     {},
	"pause":      {},
	"unpause":    {},
	"rename":     {},
	"update":     {},
	"inspect":    {},
	"port":       {},
	"history":    {'q': true},
	"diff":       {},
	"doctor":     {},
	"version":    {},
	"info":       {},
	"df":         {},
	"supervisor": {},
	"relay":      {},
}

// parse walks argv against the spec. Values: --name=v, --name v, -n v.
// Clusters of boolean shorts (-itq) are expanded. "--" ends flag parsing.
func parse(argv []string, sp spec, cmd string) (*args, error) {
	a := &args{
		values: map[string]string{},
		lists:  map[string][]string{},
		bools:  map[string]bool{},
	}
	bools := boolShorts[cmd]
	i := 0
	for i < len(argv) {
		tok := argv[i]
		switch {
		case tok == "--":
			a.rest = append(a.rest, argv[i+1:]...)
			return a, nil
		case strings.HasPrefix(tok, "--"):
			name := tok[2:]
			var val string
			hasVal := false
			if eq := strings.Index(name, "="); eq >= 0 {
				val, name, hasVal = name[eq+1:], name[:eq], true
			}
			def, known := sp[name]
			if !known {
				return nil, fmt.Errorf("socker: unknown flag: --%s", name)
			}
			switch def.kind {
			case kindBool:
				if hasVal {
					a.bools[name] = val == "true" || val == "1" || val == ""
				} else {
					a.bools[name] = true
				}
				i++
			case kindValue:
				if !hasVal {
					if i+1 >= len(argv) {
						return nil, fmt.Errorf("socker: flag --%s needs a value", name)
					}
					val = argv[i+1]
					i += 2
				} else {
					i++
				}
				a.values[name] = val
			case kindSlice:
				if !hasVal {
					if i+1 >= len(argv) {
						return nil, fmt.Errorf("socker: flag --%s needs a value", name)
					}
					val = argv[i+1]
					i += 2
				} else {
					i++
				}
				a.lists[name] = append(a.lists[name], val)
			}
		case strings.HasPrefix(tok, "-") && len(tok) > 1 && tok != "-":
			// short cluster
			shorts := tok[1:]
			// try as single short with value first (-p 80:80)
			if len(shorts) > 1 {
				// expand boolean clusters
				allBool := true
				for _, r := range shorts {
					if !bools[r] {
						allBool = false
						break
					}
				}
				if allBool {
					for _, r := range shorts {
						name := string(r)
						if _, known := sp[name]; known {
							a.bools[name] = true
						} else {
							return nil, fmt.Errorf("socker: unknown flag: -%s", name)
						}
					}
					i++
					continue
				}
			}
			name := shorts
			if _, known := sp[name]; !known {
				return nil, fmt.Errorf("socker: unknown flag: -%s", name)
			}
			def := sp[name]
			if def.kind == kindBool {
				a.bools[name] = true
				i++
				continue
			}
			if i+1 >= len(argv) {
				return nil, fmt.Errorf("socker: flag -%s needs a value", name)
			}
			val := argv[i+1]
			i += 2
			if def.kind == kindSlice {
				a.lists[name] = append(a.lists[name], val)
			} else {
				a.values[name] = val
			}
		default:
			// docker semantics: for run/create/exec/top the first positional
			// (image or container ref) ends flag parsing - everything after
			// it is the literal command argv. Other commands allow flags
			// between positionals (cobra-style interspersed).
			if stopAtArg[cmd] {
				a.rest = append(a.rest, argv[i:]...)
				return a, nil
			}
			a.rest = append(a.rest, tok)
			i++
		}
	}
	return a, nil
}

// stopAtArg lists commands whose trailing args are literal.
var stopAtArg = map[string]bool{
	"run":    true,
	"create": true,
	"exec":   true,
	"top":    true,
}
