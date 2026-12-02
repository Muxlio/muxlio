package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// cmdAutomations implements CLI administration for triggers, schedules, and subscriptions (F13).
func cmdAutomations(kind string, args []string, dataDir string, jsonOut bool) int {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, "usage: muxlio %s <list|get|create|update|enable|disable|pause|resume|archive|test|run-now|rotate-secret> [options]\n", kind)
		return 2
	}
	subcmd := args[0]
	fs := flag.NewFlagSet(kind+" "+subcmd, flag.ContinueOnError)
	server := fs.String("server", os.Getenv("MUXLIO_SERVER"), "coordinator URL or profile name")
	tokenFlag := fs.String("token", "", "bearer authentication token")
	tokenFile := fs.String("token-file", "", "file containing bearer authentication token")
	expectedRev := fs.Int64("expected-revision", 0, "expected resource revision for CAS update")
	secretFile := fs.String("secret-file", "", "file containing secret for create/rotate-secret")
	graceSecs := fs.Int("grace-seconds", 0, "optional grace window in seconds for trigger secret rotation")
	missedPolicy := fs.String("missed-fire-policy", "", "missed fire policy on schedule update/resume (skip|catch_up)")
	cancelPending := fs.Bool("cancel-pending", false, "cancel pending subscription deliveries on update/disable/archive/rotate")
	bypassOverlap := fs.Bool("bypass-overlap", false, "bypass schedule overlap check on run-now (admin only)")
	jsonFlag := fs.Bool("json", jsonOut, "emit JSON output")
	if err := fs.Parse(reorderArgs(args[1:])); err != nil {
		return 2
	}
	_ = jsonFlag

	serverURL, token, err := resolveClientServer(*server, dataDir, *tokenFlag, *tokenFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}

	readSecretFile := func() (string, error) {
		if *secretFile == "" {
			return "", nil
		}
		b, rErr := os.ReadFile(*secretFile)
		if rErr != nil {
			return "", rErr
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}

	method := http.MethodGet
	path := "/v1/" + kind
	var bodyBytes []byte

	switch subcmd {
	case "list":
		// GET /v1/<kind>
	case "get":
		if fs.NArg() != 1 {
			fmt.Fprintf(os.Stderr, "usage: muxlio %s get <id>\n", kind)
			return 2
		}
		path = "/v1/" + kind + "/" + url.PathEscape(fs.Arg(0))
	case "create":
		if fs.NArg() != 1 {
			fmt.Fprintf(os.Stderr, "usage: muxlio %s create <definition.json> [--secret-file FILE]\n", kind)
			return 2
		}
		raw, rErr := os.ReadFile(fs.Arg(0))
		if rErr != nil {
			fmt.Fprintln(os.Stderr, rErr)
			return 1
		}
		if *secretFile != "" {
			sec, sErr := readSecretFile()
			if sErr != nil {
				fmt.Fprintln(os.Stderr, sErr)
				return 1
			}
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			doc["secret"] = sec
			raw, _ = json.Marshal(doc)
		}
		method = http.MethodPost
		bodyBytes = raw
	case "update":
		if fs.NArg() != 2 {
			fmt.Fprintf(os.Stderr, "usage: muxlio %s update <id> <definition.json> [--expected-revision N]\n", kind)
			return 2
		}
		raw, rErr := os.ReadFile(fs.Arg(1))
		if rErr != nil {
			fmt.Fprintln(os.Stderr, rErr)
			return 1
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if *expectedRev > 0 {
			doc["expectedRevision"] = *expectedRev
		}
		if *missedPolicy != "" && kind == "schedules" {
			doc["missedFirePolicy"] = *missedPolicy
		}
		if *cancelPending && kind == "subscriptions" {
			doc["cancelPending"] = true
		}
		bodyBytes, _ = json.Marshal(doc)
		method = http.MethodPatch
		path = "/v1/" + kind + "/" + url.PathEscape(fs.Arg(0))
	case "enable", "disable", "pause", "resume", "archive":
		if fs.NArg() != 1 {
			fmt.Fprintf(os.Stderr, "usage: muxlio %s %s <id> [--expected-revision N]\n", kind, subcmd)
			return 2
		}
		action := subcmd
		if kind == "schedules" && subcmd == "disable" {
			action = "pause"
		} else if kind == "schedules" && subcmd == "enable" {
			action = "resume"
		}
		payload := map[string]any{}
		if *expectedRev > 0 {
			payload["expectedRevision"] = *expectedRev
		}
		if *missedPolicy != "" && kind == "schedules" {
			payload["missedFirePolicy"] = *missedPolicy
		}
		if *cancelPending && kind == "subscriptions" {
			payload["cancelPending"] = true
		}
		bodyBytes, _ = json.Marshal(payload)
		method = http.MethodPost
		path = "/v1/" + kind + "/" + url.PathEscape(fs.Arg(0)) + "/" + action
	case "rotate-secret":
		if fs.NArg() != 1 || *secretFile == "" {
			fmt.Fprintf(os.Stderr, "usage: muxlio %s rotate-secret <id> --secret-file FILE [--expected-revision N]\n", kind)
			return 2
		}
		sec, sErr := readSecretFile()
		if sErr != nil {
			fmt.Fprintln(os.Stderr, sErr)
			return 1
		}
		payload := map[string]any{"secret": sec}
		if *expectedRev > 0 {
			payload["expectedRevision"] = *expectedRev
		}
		if *graceSecs > 0 && kind == "triggers" {
			payload["graceSeconds"] = *graceSecs
		}
		if *cancelPending && kind == "subscriptions" {
			payload["cancelPending"] = true
		}
		bodyBytes, _ = json.Marshal(payload)
		method = http.MethodPost
		path = "/v1/" + kind + "/" + url.PathEscape(fs.Arg(0)) + "/rotate-secret"
	case "test":
		if fs.NArg() < 1 || fs.NArg() > 2 {
			fmt.Fprintf(os.Stderr, "usage: muxlio %s test <id> [payload.json]\n", kind)
			return 2
		}
		payload := map[string]any{}
		if fs.NArg() == 2 {
			raw, rErr := os.ReadFile(fs.Arg(1))
			if rErr != nil {
				fmt.Fprintln(os.Stderr, rErr)
				return 1
			}
			var val any
			if err := json.Unmarshal(raw, &val); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			payload["payload"] = val
		}
		bodyBytes, _ = json.Marshal(payload)
		method = http.MethodPost
		path = "/v1/" + kind + "/" + url.PathEscape(fs.Arg(0)) + "/test"
	case "run-now":
		if fs.NArg() < 1 || fs.NArg() > 2 {
			fmt.Fprintf(os.Stderr, "usage: muxlio %s run-now <id> [input.json]\n", kind)
			return 2
		}
		payload := map[string]any{}
		if fs.NArg() == 2 {
			raw, rErr := os.ReadFile(fs.Arg(1))
			if rErr != nil {
				fmt.Fprintln(os.Stderr, rErr)
				return 1
			}
			payload["input"] = json.RawMessage(raw)
		}
		if *bypassOverlap && kind == "schedules" {
			payload["bypassOverlap"] = true
		}
		bodyBytes, _ = json.Marshal(payload)
		method = http.MethodPost
		path = "/v1/" + kind + "/" + url.PathEscape(fs.Arg(0)) + "/run-now"
	default:
		fmt.Fprintf(os.Stderr, "error: unknown %s subcommand %q\n", kind, subcmd)
		return 2
	}

	var reader io.Reader
	if len(bodyBytes) > 0 {
		reader = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequest(method, strings.TrimRight(serverURL, "/")+path, reader)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(bodyBytes) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		fmt.Fprintln(os.Stderr, strings.TrimSpace(string(respBytes)))
		return 1
	}
	if len(respBytes) > 0 {
		fmt.Println(strings.TrimSpace(string(respBytes)))
	}
	return 0
}
