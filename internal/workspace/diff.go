package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	pb "tandem/gen"
)

// Input is what a program receives: the records as JSON, in ID order.
func (s State) Input() (string, error) {
	records := []Row{}
	for _, id := range s.IDs() {
		r := Row{"id": id}
		for k, v := range s[id] {
			r[k] = v
		}
		records = append(records, r)
	}
	b, err := json.Marshal(records)
	return string(b), err
}

// Decode strictly reads a program's output. It must hold the same records as
// current, each with exactly the schema's fields; programs change values only.
func Decode(output string, current State) (State, error) {
	var records []map[string]any
	if err := json.Unmarshal([]byte(output), &records); err != nil {
		return nil, errors.New("the result is not an array of records")
	}
	if len(records) != len(current) {
		return nil, fmt.Errorf("the result has %d records, not %d: records cannot be added or removed", len(records), len(current))
	}
	out := State{}
	for _, r := range records {
		id, _ := r["id"].(string)
		if current[id] == nil || out[id] != nil {
			return nil, errors.New("the result has an unknown or repeated record id")
		}
		if len(r) != len(Fields)+1 {
			return nil, fmt.Errorf("record %s does not have exactly the schema's fields", id)
		}
		delete(r, "id")
		for field, v := range r {
			// Not err.Error(): a field name here is program output.
			if Check(field, v) != nil {
				return nil, fmt.Errorf("record %s has a missing, unknown or mistyped field", id)
			}
		}
		out[id] = r
	}
	return out, nil
}

// Diff lists every value that differs, ordered by record then schema field.
// It compares typed values, not serialized bytes.
func Diff(old, new State) []*pb.Change {
	var out []*pb.Change
	for _, id := range old.IDs() {
		for _, f := range Fields {
			if old[id][f.Name] != new[id][f.Name] {
				out = append(out, NewChange(id, f.Name, old[id][f.Name], new[id][f.Name]))
			}
		}
	}
	return out
}

// DiffHash identifies what an approver saw, old values included.
func DiffHash(changes []*pb.Change) string {
	rows := make([][4]any, len(changes))
	for i, c := range changes {
		rows[i] = [4]any{c.RecordId, c.Field, c.Old.AsInterface(), c.New.AsInterface()}
	}
	b, _ := json.Marshal(rows) // strings and finite numbers always marshal
	return Hash(string(b))
}

func Hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
