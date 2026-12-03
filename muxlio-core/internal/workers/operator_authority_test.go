package workers

import (
	"encoding/json"
	"testing"

	"github.com/muxlio/muxlio-core/internal/state"
)

func TestConstrainExecuteRequestPreservesAdapterParams(t *testing.T) {
	req := ExecuteRequest{
		Executor: "test/echo",
		Params:   json.RawMessage(`{"executionPolicy":{},"number":9007199254740993,"isolation":{"mode":"required"}}`),
	}
	constrained, err := ConstrainExecuteRequestByAuthority(req, &state.ExecutionAuthority{
		AllowedCapabilities: []string{req.Executor},
		MaxNetwork:          "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	var params struct {
		Policy ExecutionPolicy `json:"executionPolicy"`
		Number json.RawMessage `json:"number"`
	}
	if err := json.Unmarshal(constrained.Params, &params); err != nil {
		t.Fatal(err)
	}
	if params.Policy.Network != "none" || string(params.Number) != "9007199254740993" {
		t.Fatalf("constrained parameters = %s", constrained.Params)
	}
}
