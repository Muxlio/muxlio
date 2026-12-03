package conformance_test

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/muxlio/muxlio-adapters/conformancetest"
)

func piFixture() conformancetest.Fixture {
	stream := strings.Join([]string{
		`{"type":"agent_start"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"conformance"}}`,
		`{"type":"message_end","message":{"role":"assistant","provider":"fixture","model":"fixture-model","responseId":"response-1","content":[],"stopReason":"stop","usage":{"input":120,"output":30,"cacheRead":40,"cacheWrite":0}}}`,
		`{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"conformance"}]}],"willRetry":false}`,
		`{"type":"agent_settled"}`,
	}, "\n")
	return conformancetest.Fixture{
		Authorization:       trustedFixturePolicy(),
		RunnerVersion:       "1.0.0",
		Executor:            "agent/pi",
		Binary:              "agent-pi",
		CLIName:             "pi",
		ExpectedTokens:      &[3]string{"160", "30", "40"},
		StrictRunnerVersion: true,
		SuccessStream:       stream,
		MalformedStreams:    []string{`{"type":"agent_end","willRetry":false}`},
		Script:              piRPCScript,
	}
}

func piRPCScript(events, stderr string, code int, scratch string) string {
	var body strings.Builder
	for _, line := range strings.Split(events, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			fmt.Fprintf(&body, "printf '%%s\\n' '%s'\n", strings.ReplaceAll(line, "'", `'\''`))
		}
	}
	if stderr != "" {
		fmt.Fprintf(&body, "printf '%%s\\n' '%s' >&2\n", strings.ReplaceAll(stderr, "'", `'\''`))
	}
	return fmt.Sprintf(`IFS= read -r _
printf '%%s\n' '{"type":"response","id":"muxlio-state","command":"get_state","success":true,"data":{"model":{"provider":"fixture","id":"fixture-model","name":"Fixture Label"}}}'
IFS= read -r _
printf '%%s\n' '{"type":"response","id":"muxlio-baseline-stats","command":"get_session_stats","success":false}'
IFS= read -r _
printf '%%s\n' '{"type":"response","id":"muxlio-prompt","command":"prompt","success":true,"data":{"disposition":"started"}}'
%sprintf 'report' > '%s'
printf '{"ok":true}' > '%s'
exit %d`,
		body.String(),
		filepath.Join(scratch, "report.txt"),
		filepath.Join(scratch, "value"),
		code)
}
