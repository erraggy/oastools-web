package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"sort"
	"strings"

	"go.yaml.in/yaml/v4"
)

// reorderKeys returns serialized, which is in format, with the keys of each
// object moved into the order they have in reference, which is YAML, and
// nothing else changed. A key reference
// lacks follows those it has, in the order it came. The second result is false
// when either text cannot be read. It is also false if the rewritten text does
// not read back as exactly the values serialized holds: no input is known to
// cause that, and the check is what lets a caller rely on it.
func reorderKeys(serialized, reference, format string) (string, bool) {
	if format == "json" {
		return reorderJSONKeys(serialized, reference)
	}
	return reorderYAMLKeys(serialized, reference)
}

func reorderYAMLKeys(serialized, reference string) (string, bool) {
	var doc, ref yaml.Node
	if yaml.Unmarshal([]byte(serialized), &doc) != nil || yaml.Unmarshal([]byte(reference), &ref) != nil {
		return "", false
	}
	reorderYAMLNode(&doc, &ref)
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return "", false
	}
	var before, after any
	if yaml.Unmarshal([]byte(serialized), &before) != nil || yaml.Unmarshal(out, &after) != nil {
		return "", false
	}
	if !reflect.DeepEqual(before, after) {
		return "", false
	}
	return string(out), true
}

// reorderYAMLNode sorts the keys of each mapping under n by their place in the
// matching mapping under ref, which may be nil.
func reorderYAMLNode(n, ref *yaml.Node) {
	if n.Kind == yaml.DocumentNode {
		if ref != nil && ref.Kind == yaml.DocumentNode && len(ref.Content) == 1 {
			ref = ref.Content[0]
		}
		for _, child := range n.Content {
			reorderYAMLNode(child, ref)
		}
		return
	}
	switch n.Kind {
	case yaml.MappingNode:
		place := map[string]int{}
		under := map[string]*yaml.Node{}
		if ref != nil && ref.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(ref.Content); i += 2 {
				place[ref.Content[i].Value] = i
				under[ref.Content[i].Value] = ref.Content[i+1]
			}
		}
		type pair struct{ key, value *yaml.Node }
		pairs := make([]pair, 0, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			pairs = append(pairs, pair{n.Content[i], n.Content[i+1]})
		}
		sort.SliceStable(pairs, func(a, b int) bool {
			pa, oka := place[pairs[a].key.Value]
			pb, okb := place[pairs[b].key.Value]
			if oka != okb {
				return oka
			}
			return oka && pa < pb
		})
		for i, p := range pairs {
			n.Content[2*i], n.Content[2*i+1] = p.key, p.value
			reorderYAMLNode(p.value, under[p.key.Value])
		}
	case yaml.SequenceNode:
		for i, child := range n.Content {
			var childRef *yaml.Node
			if ref != nil && ref.Kind == yaml.SequenceNode && i < len(ref.Content) {
				childRef = ref.Content[i]
			}
			reorderYAMLNode(child, childRef)
		}
	}
}

// jsonObject is a JSON object with its members in the order written.
type jsonObject []jsonMember

type jsonMember struct {
	key   string
	value any
}

func reorderJSONKeys(serialized, reference string) (string, bool) {
	doc, err := decodeOrderedJSON(serialized)
	if err != nil {
		return "", false
	}
	var ref yaml.Node
	if yaml.Unmarshal([]byte(reference), &ref) != nil || len(ref.Content) != 1 {
		return "", false
	}
	reorderJSONValue(doc, ref.Content[0])
	var buf bytes.Buffer
	if writeOrderedJSON(&buf, doc, 0) != nil {
		return "", false
	}
	before, err := decodeJSONExact(serialized)
	if err != nil {
		return "", false
	}
	after, err := decodeJSONExact(buf.String())
	if err != nil || !reflect.DeepEqual(before, after) {
		return "", false
	}
	return buf.String(), true
}

// decodeJSONExact reads JSON with each number kept as its digits.
func decodeJSONExact(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("text after the JSON value")
	}
	return v, nil
}

// decodeOrderedJSON reads JSON into jsonObject, []any, json.Number, string,
// bool and nil, keeping the order of each object's members.
func decodeOrderedJSON(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	v, err := decodeOrderedValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("text after the JSON value")
	}
	return v, nil
}

func decodeOrderedValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	if delim == '[' {
		list := []any{}
		for dec.More() {
			v, err := decodeOrderedValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		_, err := dec.Token()
		return list, err
	}
	object := jsonObject{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := keyTok.(string)
		v, err := decodeOrderedValue(dec)
		if err != nil {
			return nil, err
		}
		object = append(object, jsonMember{key, v})
	}
	_, err = dec.Token()
	return object, err
}

func reorderJSONValue(v any, ref *yaml.Node) {
	switch v := v.(type) {
	case jsonObject:
		place := map[string]int{}
		under := map[string]*yaml.Node{}
		if ref != nil && ref.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(ref.Content); i += 2 {
				place[ref.Content[i].Value] = i
				under[ref.Content[i].Value] = ref.Content[i+1]
			}
		}
		sort.SliceStable(v, func(a, b int) bool {
			pa, oka := place[v[a].key]
			pb, okb := place[v[b].key]
			if oka != okb {
				return oka
			}
			return oka && pa < pb
		})
		for _, m := range v {
			reorderJSONValue(m.value, under[m.key])
		}
	case []any:
		for i, item := range v {
			var itemRef *yaml.Node
			if ref != nil && ref.Kind == yaml.SequenceNode && i < len(ref.Content) {
				itemRef = ref.Content[i]
			}
			reorderJSONValue(item, itemRef)
		}
	}
}

// writeOrderedJSON writes v as json.MarshalIndent would with a two space
// indent, a number as its digits.
func writeOrderedJSON(buf *bytes.Buffer, v any, depth int) error {
	indent := func(d int) { buf.WriteString("\n" + strings.Repeat("  ", d)) }
	switch v := v.(type) {
	case jsonObject:
		if len(v) == 0 {
			buf.WriteString("{}")
			return nil
		}
		buf.WriteByte('{')
		for i, m := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			indent(depth + 1)
			key, err := json.Marshal(m.key)
			if err != nil {
				return err
			}
			buf.Write(key)
			buf.WriteString(": ")
			if err := writeOrderedJSON(buf, m.value, depth+1); err != nil {
				return err
			}
		}
		indent(depth)
		buf.WriteByte('}')
	case []any:
		if len(v) == 0 {
			buf.WriteString("[]")
			return nil
		}
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			indent(depth + 1)
			if err := writeOrderedJSON(buf, item, depth+1); err != nil {
				return err
			}
		}
		indent(depth)
		buf.WriteByte(']')
	case json.Number:
		buf.WriteString(v.String())
	default:
		scalar, err := json.Marshal(v)
		if err != nil {
			return err
		}
		buf.Write(scalar)
	}
	return nil
}
