package apicmd

import (
	"context"
	"encoding/json"
	"slices"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// HostedCatalog compiles the same command descriptors as hotbed mcp for the
// controller. Local filesystem hooks have no checkout there, so their inputs
// are the RPC fields themselves. Never forward the CLI-only flags.
func (s *Schema) HostedCatalog() ([]byte, error) {
	var catalog []any
	for _, t := range s.Tools() {
		c := t.Command
		fields := t.InputSchema["properties"].(map[string]any)
		required, _ := t.InputSchema["required"].([]string)
		known := map[protoreflect.FieldNumber]bool{}
		bindings := map[string]any{}
		fixed := map[string]any{}
		for i, f := range c.Fixed {
			v, err := c.fixed[i].eval(context.Background(), nil)
			if err != nil {
				return nil, err
			}
			fixed[f.Field.JSONName()] = v
		}
		for _, p := range c.Params {
			known[p.Path[0].Number()] = true
			if p.Local {
				delete(fields, p.Var())
				required = slices.DeleteFunc(required, func(name string) bool { return name == p.Var() })
				continue
			}
			f := p.Field()
			name := p.Var()
			e := c.defaults[p]
			if p.Hidden {
				if e.usesSession {
					name = "session"
				} else if p.Hook == "" || p.Hook == "AskedFrom" {
					continue
				}
			}
			var path []string
			for _, part := range p.Path {
				path = append(path, part.JSONName())
			}
			binding := map[string]any{"path": path}
			if e.literal {
				v, err := e.eval(context.Background(), nil)
				if err != nil {
					return nil, err
				}
				binding["fallback"] = v
			}
			if p.Unless != nil {
				binding["unless"] = p.Unless.Var()
			}
			if p.Switch != "" {
				binding["on"] = c.switches[p]
			}
			if f.Enum() != nil {
				words := map[string]protoreflect.EnumNumber{}
				for _, w := range p.Words() {
					words[w.Word] = w.Number
				}
				binding["words"] = words
				if p.Every != "" {
					binding["every"] = p.Every
				}
			}
			desc := fields[name]
			// The hosted API takes the field's own value, not text for a hook
			// to read as one: text that stays text keeps its description.
			if p.Hidden || p.Text() && f.Kind() != protoreflect.StringKind {
				desc = fieldSchema(f, 0)
			}
			if name == "session" && e.usesSession {
				desc = map[string]any{"type": "string", "description": "Hotbed session id from session_start."}
			}
			if p.Hidden && p.Default == "session" {
				required = append(required, name)
			}
			fields[name] = desc
			bindings[name] = binding
		}
		// A CLI before-hook can upload data from disk. On the hosted API
		// the caller supplies that data in the corresponding protobuf field.
		if len(c.Before) > 0 {
			m := c.Method.Input()
			for i := 0; i < m.Fields().Len(); i++ {
				f := m.Fields().Get(i)
				if _, ok := fixed[f.JSONName()]; ok {
					continue
				}
				if known[f.Number()] {
					continue
				}
				name := string(f.Name())
				fields[name] = fieldSchema(f, 0)
				bindings[name] = map[string]any{"path": []string{f.JSONName()}}
			}
		}
		if len(required) > 0 {
			t.InputSchema["required"] = required
		} else {
			delete(t.InputSchema, "required")
		}
		catalog = append(catalog, map[string]any{
			"command":   c.Name(),
			"procedure": "/" + string(c.Method.Parent().FullName()) + "/" + string(c.Method.Name()),
			"bindings":  bindings,
			"fixed":     fixed,
			"tool": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"annotations": map[string]bool{"readOnlyHint": t.ReadOnly, "destructiveHint": t.Destructive},
				"inputSchema": t.InputSchema,
			},
		})
	}
	return json.Marshal(catalog)
}
