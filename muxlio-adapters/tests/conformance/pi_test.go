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
		Script:              piRPCScript(stream),
	}
}

func piRPCScript(stream string) func(stream, stderr string, code int, scratch string) string {
	return func(events, stderr string, code int, scratch string) string {
		lines := strings.Split(events, "\n")
		var body strings.Builder
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			body.WriteString("printf '%s\\n' '")
			body.WriteString(strings.ReplaceAll(line, "'", `'\''`))
			body.WriteString("'\n")
		}
		return fmt.Sprintf(`IFS= read -r _
printf '%%s\n' '{"type":"response","id":"muxlio-state","command":"get_state","success":true,"data":{"model":{"provider":"fixture","id":"fixture-model","name":"Fixture Label"}}}'
IFS= read -r _
printf '%%s\n' '{"type":"response","id":"muxlio-baseline-stats","command":"get_session_stats","success":false}'
IFS= read -r _
printf '%%s\n' '{"type":"response","id":"muxlio-prompt","command":"prompt","success":true,"data":{"disposition":"started"}}'
%sprintf '%%s\n' '%s' >&2
printf 'report' > '%s'
printf '{"ok":true}' > '%s'
exit %d`,
			body.String(),
			strings.ReplaceAll(stderr, "'", `'\''`),
			filepath.Join(scratch, "report.txt"),
			filepath.Join(scratch, "value"),
			code)
	}
}
