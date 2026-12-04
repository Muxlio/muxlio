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

type runSubmission struct {
	WorkspaceID        string          `json:"workspaceId,omitempty"`
	EnvironmentProfile string          `json:"environmentProfile,omitempty"`
	Plan               json.RawMessage `json:"plan,omitempty"`
	PlanDigest         string          `json:"planDigest,omitempty"`
	WorkflowID         string          `json:"workflowId,omitempty"`
	Input              json.RawMessage `json:"input"`
}

func resolveClientServer(serverArg, dataDir, tokenFlag, tokenFile string) (string, string, error) {
	serverURL, profileToken, err := resolveServer(serverArg, dataDir)
	if err != nil {
		return "", "", err
	}
	token := loadToken(tokenFlag, tokenFile)
	if token == "" {
		token = profileToken
	}
	return serverURL, token, nil
}

func readRunInput(path string) (json.RawMessage, error) {
	if path == "" {
		return json.RawMessage(`{}`), nil
	}
	return os.ReadFile(path)
}

func cmdRemote(command string, args []string, dataDir string) int {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	server := fs.String("server", os.Getenv("MUXLIO_SERVER"), "coordinator URL or profile name")
	workspaceID := fs.String("workspace-id", "", "operator-authorized workspace ID")
	envProfile := fs.String("environment-profile", "", "operator-authorized environment profile")
	planDigest := fs.String("plan-digest", "", "registered immutable workflow digest")
	workflowID := fs.String("workflow-id", "", "registered named workflow ID")
	tokenFlag := fs.String("token", "", "bearer authentication token")
	tokenFile := fs.String("token-file", "", "file containing bearer authentication token")
	var subsystems *bool
	if command == "status" {
		subsystems = fs.Bool("subsystems", false, "show coordinator admission and background subsystem diagnostics")
	}
	if err := fs.Parse(reorderArgs(args)); err != nil {
		return 2
	}
	serverURL, profileToken, err := resolveServer(*server, dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	token := loadToken(*tokenFlag, *tokenFile)
	if token == "" {
		token = profileToken
	}
	path, method := "/v1/runs", http.MethodGet
	var body io.Reader
	if command == "executor-availability" || command == "executor-recheck" {
		path = "/v1/executors/availability"
		if command == "executor-recheck" {
			if fs.NArg() != 2 {
				fmt.Fprintln(os.Stderr, "usage: muxlio executors recheck <worker-id> <executor> [--server URL]")
				return 2
			}
			raw, _ := json.Marshal(map[string]string{"workerId": fs.Arg(0), "executor": fs.Arg(1)})
			path += "/recheck"
			method, body = http.MethodPost, bytes.NewReader(raw)
		} else if fs.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "usage: muxlio executors availability [--server URL]")
			return 2
		}
	} else if command == "submit" {
		if *planDigest != "" || *workflowID != "" {
			if *planDigest != "" && *workflowID != "" {
				fmt.Fprintln(os.Stderr, "error: select at most one of --plan-digest or --workflow-id")
				return 2
			}
			if fs.NArg() > 1 {
				fmt.Fprintln(os.Stderr, "usage: muxlio submit [--server URL] (--plan-digest DIGEST | --workflow-id ID) [input.json]")
				return 2
			}
			inputPath := ""
			if fs.NArg() == 1 {
				inputPath = fs.Arg(0)
			}
			input, e := readRunInput(inputPath)
			if e != nil {
				fmt.Fprintln(os.Stderr, e)
				return 1
			}
			raw, e := json.Marshal(runSubmission{
				WorkspaceID:        *workspaceID,
				EnvironmentProfile: *envProfile,
				PlanDigest:         *planDigest,
				WorkflowID:         *workflowID,
				Input:              input,
			})
			if e != nil {
				fmt.Fprintln(os.Stderr, e)
				return 1
			}
			method = http.MethodPost
			body = bytes.NewReader(raw)
		} else {
			if fs.NArg() != 2 {
				fmt.Fprintln(os.Stderr, "usage: muxlio submit [--server URL] plan.json input.json")
				return 2
			}
			p, e := os.ReadFile(fs.Arg(0))
			if e != nil {
				fmt.Fprintln(os.Stderr, e)
				return 1
			}
			input, e := os.ReadFile(fs.Arg(1))
			if e != nil {
				fmt.Fprintln(os.Stderr, e)
				return 1
			}
			raw, e := json.Marshal(runSubmission{WorkspaceID: *workspaceID, EnvironmentProfile: *envProfile, Plan: p, Input: input})
			if e != nil {
				fmt.Fprintln(os.Stderr, e)
				return 1
			}
			method = http.MethodPost
			body = bytes.NewReader(raw)
		}
	} else if command == "pause" || command == "resume" || command == "cancel" {
		if fs.NArg() != 1 {
			fmt.Fprintf(os.Stderr, "usage: muxlio %s [--server URL] run-id\n", command)
			return 2
		}
		path += "/" + url.PathEscape(fs.Arg(0)) + "/" + command
		method = http.MethodPost
		body = bytes.NewReader([]byte("{}"))
	} else if subsystems != nil && *subsystems {
		if fs.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "usage: muxlio status --subsystems [--server URL]")
			return 2
		}
		path = "/v1/operations?kind=subsystems"
	} else if fs.NArg() > 0 {
		path += "/" + url.PathEscape(fs.Arg(0))
	}
	req, err := http.NewRequest(method, strings.TrimRight(serverURL, "/")+path, body)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	setAuthHeader(req, token)
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "HTTP %d: %s\n", resp.StatusCode, raw)
		return 1
	}
	fmt.Println(strings.TrimSpace(string(raw)))
	return 0
}
