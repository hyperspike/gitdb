package linearizability

import (
	"testing"

	"github.com/anishathalye/porcupine"
)

func op(client int, call, ret int64, in Input, out Output) porcupine.Operation {
	return porcupine.Operation{ClientId: client, Call: call, Return: ret, Input: in, Output: out}
}

func push(cmds ...Command) Input { return Input{Repo: "r", Commands: cmds} }

var read = Input{Repo: "r"}

func TestModel(t *testing.T) {
	m := Model.ToModel()
	a, b := Command{Ref: "main", New: "a"}, Command{Ref: "main", Old: "a", New: "b"}
	for _, c := range []struct {
		name string
		ok   bool
		h    []porcupine.Operation
	}{
		{"sequential", true, []porcupine.Operation{
			op(0, 0, 1, push(a), Output{Outcome: Applied}),
			op(0, 2, 3, push(b), Output{Outcome: Applied}),
			op(1, 4, 5, read, Output{Refs: Refs{"main": "b"}}),
		}},
		{"stale read after a write returned", false, []porcupine.Operation{
			op(0, 0, 1, push(a), Output{Outcome: Applied}),
			op(1, 2, 3, read, Output{Refs: Refs{}}),
		}},
		{"concurrent read may see either", true, []porcupine.Operation{
			op(0, 0, 10, push(a), Output{Outcome: Applied}),
			op(1, 1, 2, read, Output{Refs: Refs{}}),
			op(2, 3, 4, read, Output{Refs: Refs{"main": "a"}}),
		}},
		{"two CAS from the same old both win", false, []porcupine.Operation{
			op(0, 0, 1, push(a), Output{Outcome: Applied}),
			op(1, 2, 5, push(b), Output{Outcome: Applied}),
			op(2, 2, 5, push(Command{Ref: "main", Old: "a", New: "c"}), Output{Outcome: Applied}),
		}},
		{"rejected with a holding lease", false, []porcupine.Operation{
			op(0, 0, 1, push(a), Output{Outcome: Applied}),
			op(1, 2, 3, push(b), Output{Outcome: Rejected}),
		}},
		{"unknown may have applied", true, []porcupine.Operation{
			op(0, 0, 1, push(a), Output{Outcome: Unknown}),
			op(1, 2, 3, read, Output{Refs: Refs{"main": "a"}}),
		}},
		{"unknown may not have applied", true, []porcupine.Operation{
			op(0, 0, 1, push(a), Output{Outcome: Unknown}),
			op(1, 2, 3, read, Output{Refs: Refs{}}),
		}},
		{"atomic is all or nothing", false, []porcupine.Operation{
			op(0, 0, 1, push(a, Command{Ref: "dev", New: "d"}), Output{Outcome: Applied}),
			op(1, 2, 3, read, Output{Refs: Refs{"main": "a"}}),
		}},
	} {
		if got := porcupine.CheckOperations(m, c.h); got != c.ok {
			t.Errorf("%s: linearizable = %v, want %v", c.name, got, c.ok)
		}
	}
}
