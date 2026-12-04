package trigger

import (
	"encoding/json"
	"testing"
)

func TestEvaluateFilterEqNumericAliases(t *testing.T) {
	tr := Trigger{Filter: &WebhookFilter{All: []FilterPredicate{{
		Pointer: "/n",
		Op:      "eq",
		Value:   json.RawMessage(`1`),
	}}}}
	ok, err := tr.EvaluateFilter([]byte(`{"n":1.0}`))
	if err != nil || !ok {
		t.Fatalf("eq int/float aliases: ok=%v err=%v", ok, err)
	}
}

func TestEvaluateFilterEqRejectsNumberStringMismatch(t *testing.T) {
	tr := Trigger{Filter: &WebhookFilter{All: []FilterPredicate{{
		Pointer: "/n",
		Op:      "eq",
		Value:   json.RawMessage(`"1"`),
	}}}}
	ok, err := tr.EvaluateFilter([]byte(`{"n":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("number must not equal JSON string")
	}
}

func TestEvaluateFilterInNumericAliases(t *testing.T) {
	tr := Trigger{Filter: &WebhookFilter{All: []FilterPredicate{{
		Pointer: "/id",
		Op:      "in",
		Value:   json.RawMessage(`[9007199254740993,2]`),
	}}}}
	ok, err := tr.EvaluateFilter([]byte(`{"id":9007199254740993}`))
	if err != nil || !ok {
		t.Fatalf("in large integer: ok=%v err=%v", ok, err)
	}
}