package decision

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-adapters/contract"
)

const questions = `{
	"check":{"type":"noul","instructions":"Check the text","criteria":{"true":"Found","false":"Missing"}},
	"pick-ID":{"type":"choice","instructions":"Pick \"a label\"","criteria":{" A! ":"First","<b>":"Second"}},
	"rank":{"type":"score","instructions":"Rank","criteria":["low","middle","high"]},
	"skip":{"type":"noul","instructions":"Evaluate"}
}`

const response = `{
	"model":"observed","provider":"upstream","id":"request-1","usage":{"input_tokens":23},
	"answers":{
		"check":{"type":"noul","noul":0,"confidence":1},
		"pick-ID":{"type":"choice","choice":" A! ","probabilities":{" A! ":1,"<b>":0},"confidence":0},
		"rank":{"type":"score","score":1.375,"legend":{"0":"low","1":"middle","2":"high"},"probabilities":{"0":0.125,"1":0.375,"2":0.5}},
		"skip":{"type":"refusal"}
	}
}`

func configured(protocol Protocol) map[string]Provider {
	return map[string]Provider{"fixture": {Protocol: protocol, DefaultModel: "installed"}}
}

func envelope(state, questions string, params ...string) string {
	extra := ""
	if len(params) > 0 {
		extra = "," + strings.Join(params, ",")
	}
	return `{"task":"private task","workspace":"/private/workspace","workDir":"/private/workdir",
		"secrets":{"token":"private secret"},"inputs":{"state":` + state + `,"other":"private input"},
		"params":{"provider":"fixture","questions":` + questions + extra + `},
		"outputs":{"decision":{"mime":"application/json","schema":{"type":"object"}}}}`
}

func mustRequest(t *testing.T, raw string, protocol Protocol) *Request {
	t.Helper()
	req, err := ReadRequest(strings.NewReader(raw), configured(protocol))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestRequestResultRoundtrip(t *testing.T) {
	input := envelope(`{"z":[9007199254740993,{"text":"<script>\n${HOME}"}],"a":true}`, questions,
		`"secretRefs":{"token":"vault"},"executionPolicy":{},"isolation":{},"requireSupervisorIsolation":true`)
	req := mustRequest(t, input, OpenRouter)
	wire, err := req.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(wire, &payload); err != nil {
		t.Fatal(err)
	}
	if want := `{"a":true,"z":[9007199254740993,{"text":"\u003cscript\u003e\n${HOME}"}]}`; payload.State != want {
		t.Fatalf("state = %q, want %q", payload.State, want)
	}
	if strings.Contains(string(wire), "private") || strings.Contains(string(wire), "secretRefs") {
		t.Fatalf("unexpected provider content: %s", wire)
	}
	fields, _ := decodeObject(wire)
	if len(fields) != 3 || !hasOnly(fields, "state", "model", "questions") {
		t.Fatalf("unexpected provider fields: %s", wire)
	}
	result := req.ReadResult(strings.NewReader(response))
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := contract.ParseResult(encoded)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"version":"1","provider":"fixture","requestedModel":"installed","reportedModel":"observed","upstreamProvider":"upstream","requestId":"request-1","answers":{
		"check":{"type":"noul","noul":0,"confidence":1},
		"pick-ID":{"type":"choice","choice":" A! ","probabilities":{" A! ":1,"<b>":0},"confidence":0},
		"rank":{"type":"score","score":1.375,"legend":{"0":"low","1":"middle","2":"high"},"probabilities":{"0":0.125,"1":0.375,"2":0.5}},
		"skip":{"type":"refusal"}
	}}`
	var expected any
	if err := contract.DecodeJSON([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	gotJSON, _ := json.Marshal(decoded.Outputs["decision"])
	wantJSON, _ := json.Marshal(expected)
	if len(decoded.Outputs) != 1 || string(gotJSON) != string(wantJSON) {
		t.Fatalf("result = %s, want %s", gotJSON, wantJSON)
	}
}

func TestInvalidRequests(t *testing.T) {
	valid := envelope(`"text"`, questions)
	for name, input := range map[string]string{
		"unknown provider":        strings.Replace(valid, `"fixture"`, `"unknown"`, 1),
		"unknown params":          envelope(`"text"`, questions, `"payload":{}`),
		"assets":                  envelope(`"text"`, questions, `"assets":{}`),
		"unauthorized override":   envelope(`"text"`, questions, `"model":"other"`),
		"session":                 strings.Replace(valid, "{", `{"session":{"mode":"create"},`, 1),
		"session input":           strings.Replace(valid, "{", `{"sessionInputs":[{}],`, 1),
		"remote operation":        strings.Replace(valid, "{", `{"action":"poll",`, 1),
		"remote task":             strings.Replace(valid, "{", `{"remoteTask":{"id":"remote"},`, 1),
		"file output":             strings.Replace(valid, `"mime":`, `"path":"file","mime":`, 1),
		"extra output":            strings.Replace(valid, `"outputs":{`, `"outputs":{"extra":{},`, 1),
		"missing output":          strings.Replace(valid, `"decision":`, `"other":`, 1),
		"non-JSON output":         strings.Replace(valid, "application/json", "text/plain", 1),
		"null state":              envelope(`null`, questions),
		"blank state":             envelope(`" \n"`, questions),
		"boolean state":           envelope(`false`, questions),
		"missing state":           strings.Replace(valid, `"state":`, `"different":`, 1),
		"duplicate questions":     strings.Replace(valid, `"skip":{`, `"skip":{},"sk\u0069p":{`, 1),
		"duplicate nested state":  envelope(`[{"x":3,"\u0078":4}]`, questions),
		"duplicate criteria":      strings.Replace(valid, `"true":`, `"true":"duplicate","true":`, 1),
		"unknown question field":  strings.Replace(valid, `"instructions":`, `"tool":{},"instructions":`, 1),
		"prototype name":          strings.Replace(valid, `"check":`, `"__proto__":`, 1),
		"unsafe question name":    strings.Replace(valid, `"check":`, `"check/name":`, 1),
		"long question name":      strings.Replace(valid, "check", strings.Repeat("x", 65), 1),
		"noul partial criteria":   strings.Replace(valid, `,"false":"Missing"`, "", 1),
		"choice too short":        strings.Replace(valid, `,"<b>":"Second"`, "", 1),
		"score duplicate levels":  strings.Replace(valid, `"middle"`, `"high"`, 1),
		"score blank level":       strings.Replace(valid, `"middle"`, `" "`, 1),
		"blank instructions":      strings.Replace(valid, "Evaluate", " ", 1),
		"non-string instructions": strings.Replace(valid, `"Evaluate"`, `["Evaluate"]`, 1),
		"unknown type":            strings.Replace(valid, `"type":"noul"`, `"type":"other"`, 1),
		"case alias":              strings.Replace(valid, `"params":`, `"Params":`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadRequest(strings.NewReader(input), configured(OpenRouter)); err == nil {
				t.Fatal("accepted invalid request")
			}
		})
	}
}

func TestConfiguredLimitsAndModel(t *testing.T) {
	input := envelope(`["text"]`, questions, `"model":"override"`)
	input = strings.Replace(input, "{", `{"authorization":{"mode":"restricted","network":"none","isolation":"native","allowedModels":["fixture/override"]},`, 1)
	req := mustRequest(t, input, TypeSafe)
	if req.wire.Model != "override" || req.wire.State != `["text"]` {
		t.Fatalf("unexpected wire request: %+v", req.wire)
	}
	for _, cfg := range []Provider{
		{Protocol: TypeSafe, MaxQuestions: 3},
		{Protocol: TypeSafe, MaxChoices: 1},
		{Protocol: TypeSafe, MaxScoreLevels: 2},
		{Protocol: TypeSafe, MaxBodyBytes: 42},
		{Protocol: TypeSafe, MaxBodyBytes: -1},
		{Protocol: "unsupported"},
	} {
		if _, err := ReadRequest(strings.NewReader(input), map[string]Provider{"fixture": cfg}); err == nil {
			t.Fatalf("accepted request with config %+v", cfg)
		}
	}
	large := envelope(`"`+strings.Repeat("x", 64<<10)+`"`, questions)
	if _, err := ReadRequest(strings.NewReader(large), configured(Ollama)); err == nil {
		t.Fatal("accepted oversized Ollama request")
	}
}

func TestRawJSONValidation(t *testing.T) {
	for name, input := range map[string]string{
		"trailing JSON":  `{} []`,
		"nonfinite":      `[NaN]`,
		"overflow":       `[1e999]`,
		"invalid UTF-8":  "\"\xff\"",
		"lone surrogate": `"\uD800"`,
		"lone low":       `"\uDC00"`,
		"duplicate pair": `{"\uD83D\uDE00":0,"😀":1}`,
		"nested array":   `[{"a":{"b":1,"b":2}}]`,
		"depth limit":    strings.Repeat("[", MaxJSONDepth+1) + strings.Repeat("]", MaxJSONDepth+1),
		"byte limit":     strings.Repeat(" ", MaxJSONBytes) + "{}",
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateJSON([]byte(input)); err == nil {
				t.Fatal("accepted invalid JSON")
			}
		})
	}
	for _, input := range []string{
		`{"value":"\\ud800","child":{"value":"\uD83D\uDE00"}}`,
		strings.Repeat("[", MaxJSONDepth) + strings.Repeat("]", MaxJSONDepth),
	} {
		if err := ValidateJSON([]byte(input)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChoiceAndScoreDistributions(t *testing.T) {
	req := mustRequest(t, envelope(`"text"`, questions), OpenRouter)
	replacements := map[string][2]string{
		"missing answer":         {`"skip":{"type":"refusal"}`, `"extra":{"type":"refusal"}`},
		"missing type":           {`"type":"refusal"`, `"noul":0`},
		"wrong type":             {`"type":"refusal"`, `"type":"choice","choice":"<b>"`},
		"malformed refusal":      {`"type":"refusal"`, `"type":"refusal","confidence":0`},
		"refusal with null":      {`"type":"refusal"`, `"type":"refusal","score":null`},
		"duplicate answer name":  {`"skip":{`, `"skip":{},"sk\u0069p":{`},
		"duplicate answer field": {`"noul":0`, `"noul":0,"noul":1`},
		"duplicate probability":  {`"<b>":0`, `"<b>":0,"<b>":0`},
		"partial distribution":   {`" A! ":1,"<b>":0`, `" A! ":1`},
		"incorrect option":       {`"<b>":0`, `"extra":0`},
		"unknown choice":         {`"choice":" A! "`, `"choice":"A!"`},
		"non-maximum choice":     {`"choice":" A! "`, `"choice":"<b>"`},
		"strict near-tie":        {`" A! ":1,"<b>":0`, `" A! ":0.49999999999999999999,"<b>":0.50000000000000000001`},
		"probability above one":  {`" A! ":1`, `" A! ":1.00000000000000000001`},
		"negative probability":   {`"<b>":0`, `"<b>":-1e-500`},
		"string probability":     {`"<b>":0`, `"<b>":"0"`},
		"null probability":       {`"<b>":0`, `"<b>":null`},
		"incorrect total":        {`" A! ":1`, `" A! ":0.99`},
		"explicit null map":      {`{" A! ":1,"<b>":0}`, `null`},
		"empty map":              {`{" A! ":1,"<b>":0}`, `{}`},
		"invalid confidence":     {`"confidence":0`, `"confidence":2`},
		"missing noul":           {`"noul":0,`, ``},
		"score disagreement":     {`"score":1.375`, `"score":1.5`},
		"noncanonical index":     {`"0":0.125`, `"00":0.125`},
		"legend disagreement":    {`"0":"low"`, `"0":"high"`},
		"partial legend":         {`"0":"low",`, ``},
		"explicit null legend":   {`{"0":"low","1":"middle","2":"high"}`, `null`},
		"provider error":         {`"model":"observed"`, `"error":"provider rejected", "model":"observed"`},
	}
	for name, pair := range replacements {
		t.Run(name, func(t *testing.T) {
			input := strings.Replace(response, pair[0], pair[1], 1)
			if input == response {
				t.Fatal("test did not modify the response")
			}
			result := req.ReadResult(strings.NewReader(input))
			if result.Error == "" || result.Outputs != nil {
				t.Fatalf("accepted malformed answer: %+v", result)
			}
		})
	}
	for _, input := range []string{response + " {}", strings.Repeat(" ", MaxJSONBytes) + response} {
		if result := req.ReadResult(strings.NewReader(input)); result.Error == "" {
			t.Fatal("accepted malformed provider JSON")
		}
	}

	tie := strings.Replace(response, `" A! ":1,"<b>":0`, `" A! ":0.5,"<b>":0.5`, 1)
	tie = strings.Replace(tie, `"noul":0`, `"noul":1`, 1)
	tie = strings.Replace(tie, `"score":1.375`, `"score":1.3751`, 1)
	tie = strings.Replace(tie, `"0":0.125`, `"0":0.1249`, 1)
	if result := req.ReadResult(strings.NewReader(tie)); result.Error != "" {
		t.Fatalf("tie or documented rounding rejected: %s", result.Error)
	}
}

func TestOptionalDistributionsAndScoreRange(t *testing.T) {
	req := mustRequest(t, envelope(`"text"`, questions), OpenRouter)
	omitted := strings.Replace(response, `,"probabilities":{" A! ":1,"<b>":0}`, "", 1)
	omitted = strings.Replace(omitted, `,"legend":{"0":"low","1":"middle","2":"high"},"probabilities":{"0":0.125,"1":0.375,"2":0.5}`, "", 1)
	for _, score := range []string{"0", "2", "1.375000000000000000001"} {
		input := strings.Replace(omitted, "1.375", score, 1)
		result := req.ReadResult(strings.NewReader(input))
		if result.Error != "" {
			t.Fatal(result.Error)
		}
		out := result.Outputs[OutputPort].(Output)
		rank := out.Answers["rank"]
		if rank.Probabilities != nil || out.Answers["pick-ID"].Probabilities != nil ||
			rank.Score.String() != score || rank.Legend["1"] != "middle" {
			t.Fatalf("unexpected normalized answers: %+v", out.Answers)
		}
	}
	for _, score := range []string{"-0.01", "2.000000000000000000001", "3", "null"} {
		input := strings.Replace(omitted, "1.375", score, 1)
		if result := req.ReadResult(strings.NewReader(input)); result.Error == "" {
			t.Fatalf("accepted invalid score %s without distribution", score)
		}
	}
	ollama := mustRequest(t, envelope(`"text"`, questions), Ollama)
	if result := ollama.ReadResult(strings.NewReader(omitted)); result.Error == "" {
		t.Fatal("accepted omitted Ollama distribution")
	}
}

func TestProviderMetadata(t *testing.T) {
	for _, protocol := range []Protocol{Ollama, TypeSafe, OpenRouter} {
		t.Run(string(protocol), func(t *testing.T) {
			req := mustRequest(t, envelope(`"text"`, questions), protocol)
			input := response
			if protocol == Ollama {
				input = strings.Replace(input, "observed", "installed", 1)
			}
			result := req.ReadResult(strings.NewReader(input))
			if result.Error != "" {
				t.Fatal(result.Error)
			}
			out := result.Outputs[OutputPort].(Output)
			if out.RequestedModel != "installed" ||
				(out.ReportedModel == "observed") != (protocol != Ollama) ||
				(out.RequestID == "request-1") != (protocol == OpenRouter) ||
				(out.UpstreamProvider == "upstream") != (protocol == OpenRouter) {
				t.Fatalf("unexpected metadata: %+v", out)
			}
		})
	}
}
