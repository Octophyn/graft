package avro

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// node is a parsed Avro schema: what the validator and the Go mapping need.
type node struct {
	kind     string // null boolean int long float double bytes string record enum array map union fixed
	name     string // full name of a named type (record, enum, fixed)
	logical  string // logicalType, if any
	fields   []field
	symbols  []string
	items    *node // array
	values   *node // map
	branches []*node
	size     int // fixed
	min      int // smallest encoding in bytes (computed after parsing)
}

type field struct {
	name string
	typ  *node
}

var primitives = map[string]bool{"null": true, "boolean": true, "int": true, "long": true, "float": true,
	"double": true, "bytes": true, "string": true}

// parseSchema reads the JSON of an Avro schema. canonical is the compact JSON,
// used to register it and to compare schemas.
func parseSchema(schema string) (n *node, canonical string, err error) {
	var raw any
	if err := json.Unmarshal([]byte(schema), &raw); err != nil {
		return nil, "", fmt.Errorf("the schema is not JSON: %w", err)
	}
	p := &schemaParser{named: map[string]*node{}}
	n, err = p.parse(raw, "")
	if err != nil {
		return nil, "", err
	}
	computeMin(n, map[*node]bool{})
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(schema)); err != nil {
		return nil, "", err
	}
	return n, buf.String(), nil
}

type schemaParser struct{ named map[string]*node }

func (p *schemaParser) parse(raw any, ns string) (*node, error) {
	switch v := raw.(type) {
	case string:
		if primitives[v] {
			return &node{kind: v}, nil
		}
		if n, ok := p.named[fullName(v, ns)]; ok {
			return n, nil
		}
		if n, ok := p.named[v]; ok {
			return n, nil
		}
		return nil, fmt.Errorf("unknown type %q", v)
	case []any:
		u := &node{kind: "union"}
		for _, b := range v {
			bn, err := p.parse(b, ns)
			if err != nil {
				return nil, err
			}
			u.branches = append(u.branches, bn)
		}
		if len(u.branches) == 0 {
			return nil, errors.New("an empty union")
		}
		return u, nil
	case map[string]any:
		t, _ := v["type"].(string)
		if t == "" {
			if inner, ok := v["type"]; ok { // {"type": {...}} or {"type": [...]}
				return p.parse(inner, ns)
			}
			return nil, errors.New("a schema object without a type")
		}
		logical, _ := v["logicalType"].(string)
		switch t {
		case "record", "error", "enum", "fixed":
			name, _ := v["name"].(string)
			if name == "" {
				return nil, fmt.Errorf("a %s without a name", t)
			}
			if space, ok := v["namespace"].(string); ok && space != "" && !strings.Contains(name, ".") {
				ns = space
			}
			full := fullName(name, ns)
			if i := strings.LastIndex(full, "."); i >= 0 {
				ns = full[:i]
			}
			n := &node{kind: t, name: full, logical: logical}
			if t == "error" {
				n.kind = "record"
			}
			p.named[full] = n // registered before its fields: a record may refer to itself
			switch t {
			case "enum":
				syms, _ := v["symbols"].([]any)
				for _, s := range syms {
					str, _ := s.(string)
					n.symbols = append(n.symbols, str)
				}
				if len(n.symbols) == 0 {
					return nil, fmt.Errorf("enum %s has no symbols", full)
				}
			case "fixed":
				size, ok := v["size"].(float64)
				if !ok || size < 0 || size > 1<<20 {
					return nil, fmt.Errorf("fixed %s needs a size between 0 and 1 MiB", full)
				}
				n.size = int(size)
			default:
				fs, _ := v["fields"].([]any)
				for _, f := range fs {
					fm, ok := f.(map[string]any)
					if !ok {
						return nil, fmt.Errorf("record %s: a field is not an object", full)
					}
					fname, _ := fm["name"].(string)
					ft, err := p.parse(fm["type"], ns)
					if err != nil {
						return nil, fmt.Errorf("record %s, field %s: %w", full, fname, err)
					}
					n.fields = append(n.fields, field{name: fname, typ: ft})
				}
			}
			return n, nil
		case "array":
			items, err := p.parse(v["items"], ns)
			if err != nil {
				return nil, fmt.Errorf("array items: %w", err)
			}
			return &node{kind: "array", items: items, logical: logical}, nil
		case "map":
			values, err := p.parse(v["values"], ns)
			if err != nil {
				return nil, fmt.Errorf("map values: %w", err)
			}
			return &node{kind: "map", values: values, logical: logical}, nil
		default:
			if primitives[t] {
				return &node{kind: t, logical: logical}, nil
			}
			return p.parse(t, ns) // a reference written as {"type": "Name"}
		}
	}
	return nil, fmt.Errorf("unexpected schema element %v", raw)
}

func fullName(name, ns string) string {
	if strings.Contains(name, ".") || ns == "" {
		return name
	}
	return ns + "." + name
}

// computeMin sets each node's smallest encoding in bytes.
func computeMin(n *node, visiting map[*node]bool) int {
	if visiting[n] {
		return 0 // a recursive reference: counted where it is entered
	}
	visiting[n] = true
	defer delete(visiting, n)
	switch n.kind {
	case "null":
		n.min = 0
	case "boolean", "int", "long", "enum", "bytes", "string", "array", "map", "union":
		n.min = 1
	case "float":
		n.min = 4
	case "double":
		n.min = 8
	case "fixed":
		n.min = n.size
	case "record":
		total := 0
		for _, f := range n.fields {
			total += computeMin(f.typ, visiting)
		}
		n.min = total
	}
	for _, c := range []*node{n.items, n.values} {
		if c != nil {
			computeMin(c, visiting)
		}
	}
	for _, b := range n.branches {
		computeMin(b, visiting)
	}
	return n.min
}

// Bounds of the validator, so a message costs work in proportion to its size.
const (
	// MaxMessageBytes is the largest Avro body decoded (larger ones are refused).
	MaxMessageBytes = 16 << 20
	maxDepth        = 64
	maxZeroSizeLen  = 1 << 16 // items of an array whose items take no bytes (null, empty records)
)

var errMalformed = errors.New("avro: malformed message")

// validate walks b as data of schema n without building anything, and
// rejects what a decoder could be made to over-allocate or loop on: lengths
// and counts larger than the bytes left, overflowing integers, union indexes
// out of range, too deep nesting. After it, decoding costs memory and time in
// proportion to len(b).
func validate(n *node, b []byte) error {
	if len(b) > MaxMessageBytes {
		return fmt.Errorf("avro: a %d-byte message is larger than %d", len(b), MaxMessageBytes)
	}
	v := &validator{b: b}
	if err := v.walk(n, 0); err != nil {
		return err
	}
	if v.pos != len(b) {
		return fmt.Errorf("%w: %d bytes left over", errMalformed, len(b)-v.pos)
	}
	return nil
}

type validator struct {
	b   []byte
	pos int
}

func (v *validator) remaining() int { return len(v.b) - v.pos }

// long reads a zig-zag varint of at most 10 bytes.
func (v *validator) long() (int64, error) {
	var u uint64
	for shift := uint(0); shift < 70; shift += 7 {
		if v.pos >= len(v.b) {
			return 0, fmt.Errorf("%w: truncated", errMalformed)
		}
		c := v.b[v.pos]
		v.pos++
		if shift == 63 && c > 1 {
			return 0, fmt.Errorf("%w: integer overflow", errMalformed)
		}
		u |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return int64(u>>1) ^ -int64(u&1), nil
		}
	}
	return 0, fmt.Errorf("%w: integer overflow", errMalformed)
}

func (v *validator) skip(n int64) error {
	if n < 0 || n > int64(v.remaining()) {
		return fmt.Errorf("%w: a length of %d with %d bytes left", errMalformed, n, v.remaining())
	}
	v.pos += int(n)
	return nil
}

func (v *validator) walk(n *node, depth int) error {
	if depth > maxDepth {
		return fmt.Errorf("%w: nested deeper than %d", errMalformed, maxDepth)
	}
	switch n.kind {
	case "null":
		return nil
	case "boolean":
		return v.skip(1)
	case "int", "long":
		x, err := v.long()
		if err == nil && n.kind == "int" && (x > 1<<31-1 || x < -(1<<31)) {
			return fmt.Errorf("%w: int out of range", errMalformed)
		}
		return err
	case "float":
		return v.skip(4)
	case "double":
		return v.skip(8)
	case "bytes", "string":
		l, err := v.long()
		if err != nil {
			return err
		}
		return v.skip(l)
	case "fixed":
		return v.skip(int64(n.size))
	case "enum":
		i, err := v.long()
		if err == nil && (i < 0 || i >= int64(len(n.symbols))) {
			return fmt.Errorf("%w: enum index %d out of range", errMalformed, i)
		}
		return err
	case "union":
		i, err := v.long()
		if err != nil {
			return err
		}
		if i < 0 || i >= int64(len(n.branches)) {
			return fmt.Errorf("%w: union index %d out of range", errMalformed, i)
		}
		return v.walk(n.branches[i], depth+1)
	case "record":
		for _, f := range n.fields {
			if err := v.walk(f.typ, depth+1); err != nil {
				return err
			}
		}
		return nil
	case "array", "map":
		item := n.items
		if n.kind == "map" {
			item = n.values
		}
		total := int64(0)
		for {
			count, err := v.long()
			if err != nil {
				return err
			}
			if count == 0 {
				return nil
			}
			if count < 0 { // a block with its size in bytes
				if count == -1<<63 {
					return fmt.Errorf("%w: integer overflow", errMalformed)
				}
				count = -count
				size, err := v.long()
				if err != nil {
					return err
				}
				if size < 0 || size > int64(v.remaining()) {
					return fmt.Errorf("%w: a block of %d bytes with %d left", errMalformed, size, v.remaining())
				}
			}
			per := int64(item.min)
			if n.kind == "map" {
				per++ // every entry has a key of at least one byte
			}
			total += count
			if per == 0 && total > maxZeroSizeLen {
				return fmt.Errorf("%w: more than %d items that take no bytes", errMalformed, maxZeroSizeLen)
			}
			if per > 0 && count > int64(v.remaining())/per {
				return fmt.Errorf("%w: %d items cannot fit in %d bytes", errMalformed, count, v.remaining())
			}
			for range count {
				if n.kind == "map" {
					l, err := v.long()
					if err != nil {
						return err
					}
					if err := v.skip(l); err != nil {
						return err
					}
				}
				if err := v.walk(item, depth+1); err != nil {
					return err
				}
			}
		}
	}
	return fmt.Errorf("avro: unsupported type %q", n.kind)
}
