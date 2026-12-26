package main

import (
	"fmt"
	"math"
	"math/rand/v2"

	"google.golang.org/protobuf/types/known/structpb"

	pb "tandem/gen"
	"tandem/internal/workspace"
)

// task is a bulk change that needs computation. oracle is what it should
// produce from any table; program is the scripted proposer's answer.
type task struct {
	name, request, program string
	reads                  []string // fields a human edit can use to disturb it
	oracle                 func(workspace.State) workspace.State
}

func num(r workspace.Row, f string) float64 { return r[f].(float64) }

func round2(x float64) float64 { return math.Round(x*100) / 100 }

// each builds an oracle that changes rows one at a time, in ID order.
func each(change func(s workspace.State, r workspace.Row, id string)) func(workspace.State) workspace.State {
	return func(in workspace.State) workspace.State {
		out := in.Clone()
		for _, id := range in.IDs() {
			change(in, out[id], id)
		}
		return out
	}
}

var tasks = []task{
	{
		name:    "totals",
		request: "Set total to qty times price for every record, rounded to 2 decimal places.",
		program: `function transform(rs) { for (const r of rs) r.total = Math.round(r.qty * r.price * 100) / 100; return rs }`,
		reads:   []string{"qty", "price", "total"},
		oracle: each(func(_ workspace.State, r workspace.Row, _ string) {
			r["total"] = round2(num(r, "qty") * num(r, "price"))
		}),
	},
	{
		name:    "raise hardware",
		request: "Raise the price of every hardware record by 10%, rounded to 2 decimal places.",
		program: `function transform(rs) { for (const r of rs) if (r.category === "hardware") r.price = Math.round(r.price * 110) / 100; return rs }`,
		reads:   []string{"category", "price"},
		oracle: each(func(_ workspace.State, r workspace.Row, _ string) {
			if r["category"] == "hardware" {
				r["price"] = math.Round(num(r, "price")*110) / 100
			}
		}),
	},
	{
		name:    "reorder",
		request: `Set status to "reorder" where qty is below reorder_level, and to "ok" everywhere else.`,
		program: `function transform(rs) { for (const r of rs) r.status = r.qty < r.reorder_level ? "reorder" : "ok"; return rs }`,
		reads:   []string{"qty", "reorder_level", "status"},
		oracle: each(func(_ workspace.State, r workspace.Row, _ string) {
			r["status"] = "ok"
			if num(r, "qty") < num(r, "reorder_level") {
				r["status"] = "reorder"
			}
		}),
	},
	{
		name:    "flagship",
		request: `In each category, set the status of the most expensive record to "flagship" (on a tie, the lowest id) and of all others to "ok".`,
		program: `function transform(rs) {
			const top = {}
			for (const r of rs) if (!top[r.category] || r.price > top[r.category].price) top[r.category] = r
			for (const r of rs) r.status = top[r.category] === r ? "flagship" : "ok"
			return rs
		}`,
		reads: []string{"category", "price", "status"},
		oracle: each(func(s workspace.State, r workspace.Row, id string) {
			r["status"] = "flagship"
			for other, o := range s {
				p, q := num(o, "price"), num(s[id], "price")
				if o["category"] == s[id]["category"] && (p > q || p == q && other < id) {
					r["status"] = "ok"
				}
			}
		}),
	},
	{
		name:    "reorder levels",
		request: "Set every record's reorder_level to half the average qty of its category, rounded down.",
		program: `function transform(rs) {
			const sum = {}, count = {}
			for (const r of rs) { sum[r.category] = (sum[r.category] || 0) + r.qty; count[r.category] = (count[r.category] || 0) + 1 }
			for (const r of rs) r.reorder_level = Math.floor(sum[r.category] / count[r.category] / 2)
			return rs
		}`,
		reads: []string{"category", "qty", "reorder_level"},
		oracle: each(func(s workspace.State, r workspace.Row, id string) {
			sum, count := 0.0, 0.0
			for _, o := range s {
				if o["category"] == s[id]["category"] {
					sum, count = sum+num(o, "qty"), count+1
				}
			}
			r["reorder_level"] = math.Floor(sum / count / 2)
		}),
	},
}

// closeEnough allows float noise from a different but equivalent rounding.
func closeEnough(a, b workspace.State) bool {
	for _, c := range workspace.Diff(a, b) {
		x, y := c.Old.AsInterface(), c.New.AsInterface()
		xf, ok1 := x.(float64)
		yf, ok2 := y.(float64)
		if !ok1 || !ok2 || math.Abs(xf-yf) > 1e-6 {
			return false
		}
	}
	return true
}

// needsReview: the edits changed what the bulk change should do, old values included.
func needsReview(t task, before, after workspace.State) bool {
	return workspace.DiffHash(workspace.Diff(before, t.oracle(before))) !=
		workspace.DiffHash(workspace.Diff(after, t.oracle(after)))
}

// humanEdits mostly touches fields the task depends on, sometimes an unrelated one.
func humanEdits(rng *rand.Rand, t task, n int) []*pb.EditRequest {
	var out []*pb.EditRequest
	for i := range n {
		field := "name"
		if rng.IntN(5) > 0 {
			field = t.reads[rng.IntN(len(t.reads))]
		}
		var value any
		switch field {
		case "name":
			value = fmt.Sprint("Renamed ", rng.IntN(100))
		case "category":
			value = []string{"hardware", "software", "accessory"}[rng.IntN(3)]
		case "status":
			value = []string{"ok", "reorder", "flagship", "hold"}[rng.IntN(4)]
		case "price":
			value = float64(1+rng.IntN(250)) + 0.25
		default:
			value = float64(rng.IntN(60))
		}
		v, _ := structpb.NewValue(value)
		out = append(out, &pb.EditRequest{User: "colleague", TxId: fmt.Sprint(i),
			RecordId: fmt.Sprintf("p%02d", 1+rng.IntN(24)), Field: field, Value: v})
	}
	return out
}
