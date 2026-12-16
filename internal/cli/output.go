package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"

	"go.yaml.in/yaml/v3"
)

// outputFlag registers --output and its short form -o.
func outputFlag(fs *flag.FlagSet, def string) *string {
	p := fs.String("output", def, "text, json, or yaml")
	fs.StringVar(p, "o", def, "short for --output")
	return p
}

// checkOutput reports whether s is a known format, printing why not.
func checkOutput(s string, stderr io.Writer) bool {
	switch s {
	case "", "text", "json", "yaml", "yml":
		return true
	}
	fmt.Fprintf(stderr, "--output must be text, json, or yaml (got %q)\n", s)
	return false
}

// structured reports whether format asks for machine-readable output.
func structured(format string) bool {
	return format == "json" || format == "yaml" || format == "yml"
}

// printData writes v as indented JSON or as YAML. YAML keeps the key order
// of the JSON form, so both show fields in the same order.
func printData(w io.Writer, format string, v any) {
	if format != "yaml" && format != "yml" {
		printJSON(w, v)
		return
	}
	raw, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintln(w, err)
		return
	}
	out, err := jsonToYAML(raw)
	if err != nil {
		fmt.Fprintln(w, err)
		return
	}
	_, _ = w.Write(out)
}

// jsonToYAML converts one JSON document to YAML, keeping key order.
func jsonToYAML(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	node, err := jsonNode(dec)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(node); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

func jsonNode(dec *json.Decoder) (*yaml.Node, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		if t == '{' {
			n = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		for dec.More() {
			if n.Kind == yaml.MappingNode {
				k, err := dec.Token()
				if err != nil {
					return nil, err
				}
				n.Content = append(n.Content, scalar("!!str", fmt.Sprint(k)))
			}
			v, err := jsonNode(dec)
			if err != nil {
				return nil, err
			}
			n.Content = append(n.Content, v)
		}
		if _, err := dec.Token(); err != nil { // closing delimiter
			return nil, err
		}
		if len(n.Content) == 0 {
			n.Style = yaml.FlowStyle // [] and {}
		}
		return n, nil
	case string:
		n := scalar("!!str", t)
		if strings.Contains(t, "\n") {
			n.Style = yaml.LiteralStyle
		}
		return n, nil
	case json.Number:
		if _, err := t.Int64(); err == nil {
			return scalar("!!int", t.String()), nil
		}
		return scalar("!!float", t.String()), nil
	case bool:
		return scalar("!!bool", fmt.Sprint(t)), nil
	default:
		return scalar("!!null", "null"), nil
	}
}

func scalar(tag, v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: v}
}

// parseWithName parses fs from args that may hold one positional NAME
// before, between, or after the flags.
func parseWithName(fs *flag.FlagSet, args []string) (string, error) {
	var name string
	for {
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			if name != "" {
				return "", fmt.Errorf("unexpected argument %q", args[0])
			}
			name, args = args[0], args[1:]
			continue
		}
		if err := fs.Parse(args); err != nil {
			return "", err
		}
		if fs.NArg() == 0 {
			return name, nil
		}
		args = fs.Args()
	}
}

// zeroTime is how an unset time.Time looks in JSON.
const zeroTime = "0001-01-01T00:00:00Z"

// pruneJSON drops empty values (null, "", {}, [], and the zero time) from a
// JSON document, keeping key order, so a stored spec reads like the
// manifest it came from.
func pruneJSON(raw []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	n, err := jsonNode(dec)
	if err != nil {
		return raw
	}
	if !pruneNode(n) {
		return []byte("{}")
	}
	var buf bytes.Buffer
	writeNodeJSON(&buf, n)
	return buf.Bytes()
}

// pruneNode removes empty children and reports whether n is still worth
// showing.
func pruneNode(n *yaml.Node) bool {
	switch n.Kind {
	case yaml.MappingNode:
		kept := n.Content[:0]
		for i := 0; i+1 < len(n.Content); i += 2 {
			if pruneNode(n.Content[i+1]) {
				kept = append(kept, n.Content[i], n.Content[i+1])
			}
		}
		n.Content = kept
	case yaml.SequenceNode:
		kept := n.Content[:0]
		for _, c := range n.Content {
			if pruneNode(c) {
				kept = append(kept, c)
			}
		}
		n.Content = kept
	default:
		return !(n.Tag == "!!null" || (n.Tag == "!!str" && (n.Value == "" || n.Value == zeroTime)))
	}
	return len(n.Content) > 0
}

func writeNodeJSON(buf *bytes.Buffer, n *yaml.Node) {
	switch n.Kind {
	case yaml.MappingNode:
		buf.WriteByte('{')
		for i := 0; i+1 < len(n.Content); i += 2 {
			if i > 0 {
				buf.WriteByte(',')
			}
			k, _ := json.Marshal(n.Content[i].Value)
			buf.Write(k)
			buf.WriteByte(':')
			writeNodeJSON(buf, n.Content[i+1])
		}
		buf.WriteByte('}')
	case yaml.SequenceNode:
		buf.WriteByte('[')
		for i, c := range n.Content {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeNodeJSON(buf, c)
		}
		buf.WriteByte(']')
	default:
		if n.Tag == "!!str" {
			s, _ := json.Marshal(n.Value)
			buf.Write(s)
		} else {
			buf.WriteString(n.Value)
		}
	}
}

// pruneMap drops empty values from a decoded JSON object, recursively.
func pruneMap(m map[string]any) {
	for k, v := range m {
		if empty(v) {
			delete(m, k)
		}
	}
}

func empty(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == "" || x == zeroTime
	case map[string]any:
		pruneMap(x)
		return len(x) == 0
	case []any:
		return len(x) == 0
	}
	return false
}
