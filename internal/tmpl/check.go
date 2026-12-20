package tmpl

import (
	"errors"
	"maps"
	"reflect"
	"text/template"
	"text/template/parse"

	"crontab-reminder/internal/model"
)

// Only track types whose fields or literal keys we can check without execution.
type referenceKind uint8

const (
	unknown referenceKind = iota
	root
	steps
	result
	job
	resultValue
)

type templateCall struct {
	name string
	dot  referenceKind
}

// Parentheses produce a PipeNode even for a literal index key.
func literalKey(node parse.Node) (*parse.StringNode, bool) {
	switch n := node.(type) {
	case *parse.StringNode:
		return n, true
	case *parse.PipeNode:
		if len(n.Cmds) == 1 {
			return literalKey(n.Cmds[0])
		}
	case *parse.CommandNode:
		if len(n.Args) == 1 {
			return literalKey(n.Args[0])
		}
	}
	return nil, false
}

// CheckReferences walks both sides of conditional branches. A dynamic index
// into .steps has an unknown key, but its value is still a StepResult.
func CheckReferences(source string, prior map[string]bool) error {
	t, err := template.New("").Parse(source)
	if err != nil {
		return errors.New("invalid template syntax")
	}
	var checkErr error
	fields := func(kind referenceKind, path []string) referenceKind {
		for _, name := range path {
			if checkErr != nil {
				return unknown
			}
			switch kind {
			case root:
				switch name {
				case "steps":
					kind = steps
				case "job":
					kind = job
				case "now":
					return unknown
				default:
					checkErr = errors.New("unknown template variable")
				}
			case steps:
				if !prior[name] {
					checkErr = errors.New("reference must name an earlier step in execution order")
				}
				kind = result
			case result:
				if _, ok := reflect.TypeOf(model.StepResult{}).FieldByName(name); !ok {
					checkErr = errors.New("unknown step result field")
				}
				kind = resultValue
			case resultValue:
				checkErr = errors.New("unknown step result field")
			case job:
				if _, ok := reflect.TypeOf(model.Job{}).FieldByName(name); !ok {
					checkErr = errors.New("unknown job field")
				}
				return unknown
			default:
				return unknown
			}
		}
		return kind
	}
	index := func(kind referenceKind, arg parse.Node) referenceKind {
		if key, ok := literalKey(arg); ok && (kind == steps || kind == root) {
			return fields(kind, []string{key.Text})
		}
		if kind == steps {
			return result
		}
		return unknown
	}
	// Each named template starts a new variable scope, with $ bound to its
	// argument. Check recursive calls only once for each possible dot type.
	seen := map[templateCall]bool{}
	type scope map[string]referenceKind
	var walk func(parse.Node, referenceKind, scope) referenceKind
	walk = func(node parse.Node, dot referenceKind, vars scope) referenceKind {
		if node == nil || checkErr != nil {
			return unknown
		}
		switch n := node.(type) {
		case *parse.ListNode:
			if n != nil {
				for _, child := range n.Nodes {
					walk(child, dot, vars)
				}
			}
		case *parse.ActionNode:
			walk(n.Pipe, dot, vars)
		case *parse.TemplateNode:
			part := t.Lookup(n.Name)
			if part == nil {
				checkErr = errors.New("undefined template reference")
				return unknown
			}
			arg := walk(n.Pipe, dot, vars)
			key := templateCall{n.Name, arg}
			if !seen[key] {
				seen[key] = true
				walk(part.Root, arg, scope{"$": arg})
			}
		case *parse.IfNode:
			inner := maps.Clone(vars)
			walk(n.Pipe, dot, inner)
			walk(n.List, dot, maps.Clone(inner))
			walk(n.ElseList, dot, inner)
		case *parse.WithNode:
			inner := maps.Clone(vars)
			value := walk(n.Pipe, dot, inner)
			walk(n.List, value, maps.Clone(inner))
			walk(n.ElseList, dot, inner)
		case *parse.RangeNode:
			inner := maps.Clone(vars)
			collection := walk(n.Pipe, dot, inner)
			item := unknown
			if collection == steps {
				item = result
			}
			loop := maps.Clone(inner)
			for i, v := range n.Pipe.Decl {
				loop[v.Ident[0]] = unknown
				if i == len(n.Pipe.Decl)-1 {
					loop[v.Ident[0]] = item
				}
			}
			walk(n.List, item, loop)
			walk(n.ElseList, dot, inner)
		case *parse.PipeNode:
			if n == nil {
				return unknown
			}
			var value referenceKind
			for i, cmd := range n.Cmds {
				args := cmd.Args
				fn, ok := args[0].(*parse.IdentifierNode)
				if ok && fn.Ident == "index" && len(args) > 1 {
					value = walk(args[1], dot, vars)
					for _, arg := range args[2:] {
						walk(arg, dot, vars)
						value = index(value, arg)
					}
					// A pipeline supplies its previous result as the last argument.
					if i > 0 {
						value = index(value, n.Cmds[i-1])
					}
					continue
				}
				value = walk(args[0], dot, vars)
				for _, arg := range args[1:] {
					walk(arg, dot, vars)
					value = unknown
				}
			}
			for _, v := range n.Decl {
				vars[v.Ident[0]] = value
			}
			return value
		case *parse.ChainNode:
			return fields(walk(n.Node, dot, vars), n.Field)
		case *parse.DotNode:
			return dot
		case *parse.VariableNode:
			return fields(vars[n.Ident[0]], n.Ident[1:])
		case *parse.FieldNode:
			return fields(dot, n.Ident)
		}
		return unknown
	}
	walk(t.Root, root, scope{"$": root})
	return checkErr
}
