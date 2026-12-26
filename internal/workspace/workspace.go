// Package workspace defines the record table: schema, seed data and value rules.
package workspace

import (
	"fmt"
	"math"
	"slices"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/structpb"

	pb "tandem/gen"
)

type Field struct {
	Name        string
	Type        string // "string" or "number"
	Description string
}

// Fields is the schema. It is all the model ever sees of the workspace.
var Fields = []Field{
	{"name", "string", "product name"},
	{"category", "string", "one of: hardware, software, accessory"},
	{"price", "number", "unit price in USD"},
	{"qty", "number", "units in stock"},
	{"reorder_level", "number", "restock when qty falls below this"},
	{"total", "number", "inventory value; may be out of date"},
	{"status", "string", "free-form label, for example ok, reorder, flagship"},
}

const MaxString = 200

// Row holds one record's values. Every value is a string or a float64.
type Row map[string]any

type State map[string]Row

// IDs returns the record IDs in their fixed order.
func (s State) IDs() []string {
	ids := make([]string, 0, len(s))
	for id := range s {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (s State) Clone() State {
	out := make(State, len(s))
	for id, row := range s {
		r := make(Row, len(row))
		for k, v := range row {
			r[k] = v
		}
		out[id] = r
	}
	return out
}

// Check reports whether v is a legal value for the field.
func Check(field string, v any) error {
	i := slices.IndexFunc(Fields, func(f Field) bool { return f.Name == field })
	if i < 0 {
		return fmt.Errorf("unknown field %q", field)
	}
	switch x := v.(type) {
	case string:
		if Fields[i].Type == "string" && utf8.ValidString(x) && len(x) <= MaxString {
			return nil
		}
	case float64:
		if Fields[i].Type == "number" && !math.IsNaN(x) && !math.IsInf(x, 0) {
			return nil
		}
	}
	return fmt.Errorf("field %q needs a %s (strings up to %d bytes)", field, Fields[i].Type, MaxString)
}

// Apply writes log changes into s.
func (s State) Apply(changes []*pb.Change) {
	for _, c := range changes {
		if s[c.RecordId] == nil {
			s[c.RecordId] = Row{}
		}
		s[c.RecordId][c.Field] = c.New.AsInterface()
	}
}

// NewChange builds a log change. old is nil only for seed data.
func NewChange(id, field string, old, new any) *pb.Change {
	// NewValue fails only for types that Check rejects.
	o, _ := structpb.NewValue(old)
	n, _ := structpb.NewValue(new)
	return &pb.Change{RecordId: id, Field: field, Old: o, New: n}
}

// Records converts s to the wire form, in ID order.
func (s State) Records() []*pb.Record {
	out := make([]*pb.Record, 0, len(s))
	for _, id := range s.IDs() {
		r := &pb.Record{Id: id, Values: map[string]*structpb.Value{}}
		for k, v := range s[id] {
			r.Values[k], _ = structpb.NewValue(v)
		}
		out = append(out, r)
	}
	return out
}

// Seed returns the changes that create the sample inventory.
func Seed() []*pb.Change {
	names := []string{"Bolt", "Router", "Switch", "Sensor", "Editor", "Backup", "Monitor", "Firewall",
		"Cable", "Adapter", "Dock", "Stand", "Camera", "Scanner", "Printer", "Charger",
		"Compiler", "Antivirus", "Keyboard", "Mouse", "Headset", "Webcam", "Battery", "Case"}
	categories := []string{"hardware", "software", "accessory"}
	var out []*pb.Change
	for i, name := range names {
		price := float64(5+(i*37)%190) + 0.5
		qty := float64((i * 13) % 41)
		values := Row{
			"name": name, "category": categories[i%3], "price": price, "qty": qty,
			"reorder_level": float64(8 + (i*7)%13), "total": 0.0, "status": "ok",
		}
		for _, f := range Fields {
			out = append(out, NewChange(fmt.Sprintf("p%02d", i+1), f.Name, nil, values[f.Name]))
		}
	}
	return out
}
