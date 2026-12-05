package identity

import (
	"errors"
	"testing"
)

func TestCompactIdentities(t *testing.T) {
	run := New()
	activation := Activation(run, []string{"loop:item:1"}, "step")
	attempt := Attempt(activation, 1)
	for _, id := range []string{run, activation, attempt, Timer(activation)} {
		if !IsCompact(id) || id[0] == '-' {
			t.Fatalf("expected compact ID, got %q", id)
		}
	}
	if Activation(run, []string{"loop:item:1"}, "step") != activation || Attempt(activation, 1) != attempt {
		t.Fatal("replay changed an identity")
	}
	if Attempt(activation, 2) == attempt || Derive("poll", attempt) == Derive("step", attempt) || Derive("x", "ab", "c") == Derive("x", "a", "bc") {
		t.Fatal("distinct identities produced the same ID")
	}
	oldActivation := Activation("run_0123456789abcdef", []string{"child:body"}, "step")
	if oldActivation != "run_0123456789abcdef:child%3Abody:step" || Attempt(oldActivation, 1) != oldActivation+"-attempt-1" || Timer(oldActivation) != oldActivation+":timer" {
		t.Fatal("legacy run no longer resolves its original identities")
	}
}

func TestAllocateRetriesOnlyConflicts(t *testing.T) {
	var first string
	second, err := Allocate(func(id string) error {
		if first == "" {
			first = id
			return ErrConflict
		}
		return nil
	})
	if err != nil || !IsCompact(second) || first == second {
		t.Fatalf("allocate after collision: id=%q err=%v", second, err)
	}
	failure := errors.New("storage unavailable")
	if id, err := Allocate(func(string) error { return failure }); id != "" || !errors.Is(err, failure) {
		t.Fatalf("allocate after storage failure: id=%q err=%v", id, err)
	}
}
